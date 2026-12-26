package main

import (
	"encoding/binary"
	"math"
	"math/bits"
	"runtime"
	"slices"

	"golang.org/x/sync/errgroup"
)

// matchRecord 表示新文件的一段：前 addLen 字节与旧文件 oldPos 起的内容相减，其后 extraLen 字节照抄
type matchRecord struct {
	newPos, oldPos, addLen, extraLen int
}

// 新文件每字节与每次换来源在补丁中的估计大小，单位 1/64 字节
const (
	costSwitch  = 448 // 换到旧文件的另一处，多一条控制记录
	costSame    = 1   // 与旧字节相同
	costRepeat  = 24  // 差值与前 4、8 或 12 字节处的差值相同
	costChanged = 90  // 其余差值
	costLiteral = 44  // 照抄
)

const (
	// chunkSize 是新文件并行匹配的分块字节数，4 的倍数，固定值使补丁与核数无关
	chunkSize = 2 << 20
	// maxCandidates 是同时比较的来源数
	maxCandidates = 32
	// matchDepth 是同一哈希下最多比较的位置数
	matchDepth = 64
	// literal 是照抄段的 offset
	literal = math.MinInt
)

// tableStrides 是整体平移的地址表的条目字节数，条目间的差不受平移影响
var tableStrides = [...]int{8, 12, 4}

// matchIndex 按八字节哈希索引 data 中 step 整数倍的位置：head 为各哈希最后一次出现的序号加一，prev 为同一哈希上一次出现的序号加一，0 表示没有
type matchIndex struct {
	data []byte
	step int
	head []int32
	prev []int32
}

func newMatchIndex(data []byte, step int) *matchIndex {
	index := &matchIndex{data: data, step: step, head: make([]int32, 1<<24), prev: make([]int32, len(data)/step+1)}
	for i := 0; i+8 <= len(data); i += step {
		if step > 1 && (binary.LittleEndian.Uint32(data[i:]) == 0 || binary.LittleEndian.Uint32(data[i+4:]) == 0) {
			continue // 等差为 0 的条目到处都有，不能定位
		}
		slot := &index.head[hash8(data[i:])]
		index.prev[i/step] = *slot
		*slot = int32(i/step + 1)
	}
	return index
}

func hash8(b []byte) uint32 {
	return uint32(binary.LittleEndian.Uint64(b) * 0x9E3779B97F4A7C15 >> 40)
}

// longest 返回 target 在 data 中最长匹配的长度与位置，不足八字节时长度为 0
func (x *matchIndex) longest(target []byte) (length, pos int) {
	if len(target) < 8 {
		return 0, 0
	}
	next := x.head[hash8(target)]
	for range matchDepth {
		if next == 0 || length == len(target) {
			break
		}
		at := int(next-1) * x.step
		if length == 0 || at+length < len(x.data) && x.data[at+length] == target[length] {
			if n := commonPrefix(x.data[at:], target); n > length {
				length, pos = n, at
			}
		}
		next = x.prev[next-1]
	}
	if length < 8 {
		return 0, 0
	}
	return length, pos
}

func commonPrefix(a, b []byte) int {
	n := min(len(a), len(b))
	i := 0
	for ; i+8 <= n; i += 8 {
		if x := binary.LittleEndian.Uint64(a[i:]) ^ binary.LittleEndian.Uint64(b[i:]); x != 0 {
			return i + bits.TrailingZeros64(x)/8
		}
	}
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// entryDeltas 把每个对齐的四字节字换成 stride 字节后的字与它的差
func entryDeltas(data []byte, stride int) []byte {
	out := make([]byte, len(data))
	for i := 0; i+stride+4 <= len(data); i += 4 {
		binary.LittleEndian.PutUint32(out[i:], binary.LittleEndian.Uint32(data[i+stride:])-binary.LittleEndian.Uint32(data[i:]))
	}
	return out
}

// newImage 是新文件与它按 tableStrides 换算的条目差
type newImage struct {
	data   []byte
	tables [len(tableStrides)][]byte
}

func newNewImage(data []byte) *newImage {
	image := &newImage{data: data}
	for i, stride := range tableStrides {
		image.tables[i] = entryDeltas(data, stride)
	}
	return image
}

// matcher 在旧文件中为新文件逐段找代价最小的来源
type matcher struct {
	oldData []byte
	image   *newImage
	exact   *matchIndex
	tables  [len(tableStrides)]*matchIndex
}

// segment 是新文件从 start 到下一段之间的来源：旧文件中相距 offset 处，或 literal
type segment struct {
	start, offset int
	prev          *segment
}

// matchRecords 把新文件切成首尾相接的记录，使各记录的估计大小之和最小
func matchRecords(oldData []byte, image *newImage) []matchRecord {
	m := &matcher{oldData: oldData, image: image}
	var group errgroup.Group
	group.Go(func() error {
		m.exact = newMatchIndex(oldData, 1)
		return nil
	})
	for i, stride := range tableStrides {
		group.Go(func() error {
			m.tables[i] = newMatchIndex(entryDeltas(oldData, stride), 4)
			return nil
		})
	}
	_ = group.Wait()
	chunks := make([][]segment, (len(image.data)+chunkSize-1)/chunkSize)
	group.SetLimit(runtime.GOMAXPROCS(0))
	for i := range chunks {
		group.Go(func() error {
			chunks[i] = m.matchChunk(i*chunkSize, min((i+1)*chunkSize, len(image.data)))
			return nil
		})
	}
	_ = group.Wait()
	segments := slices.CompactFunc(slices.Concat(chunks...), func(a, b segment) bool { return a.offset == b.offset })
	m.moveBoundaries(segments)
	return m.records(segments)
}

// candidate 是一种来源，cost 为以它结尾时到当前位置的最小代价减去全部候选中的最小值
type candidate struct {
	segment
	cost   int32
	usedAt int       // 最近一次最优或被找到的位置
	diffs  [3]uint32 // 前三个字的逐字节差值
	saved  *segment  // segment 的副本，作为后续段的 prev
}

func (c *candidate) save() *segment {
	if c.saved == nil {
		c.saved = &segment{c.start, c.offset, c.prev}
	}
	return c.saved
}

// restart 使候选从 at 起接在 best 之后，照抄不另占控制记录
func (c *candidate) restart(at int, best *candidate) {
	c.start, c.prev, c.saved = at, best.save(), nil
	c.cost = best.cost
	if c.offset != literal {
		c.cost += costSwitch
	}
}

// matchChunk 以四字节为一步求新文件 [start, end) 的最小代价路径
func (m *matcher) matchChunk(start, end int) []segment {
	newData := m.image.data
	candidates := make([]candidate, 1, maxCandidates)
	candidates[0].segment = segment{start: start, offset: literal}
	best := &candidates[0]
	add := func(offset, at int) {
		oldest := -1
		for i := range candidates {
			c := &candidates[i]
			if c.offset == offset {
				c.usedAt = at
				return
			}
			if i > 0 && c != best && (oldest < 0 || c.usedAt < candidates[oldest].usedAt) {
				oldest = i
			}
		}
		c := candidate{segment: segment{offset: offset}, usedAt: at}
		c.restart(at, best)
		if len(candidates) < maxCandidates {
			candidates = append(candidates, c)
		} else {
			candidates[oldest] = c
		}
	}
	searchFrom := start
	for at := start; at+4 <= end; at += 4 {
		if best.offset != literal {
			if same := commonPrefix(m.oldData[at+best.offset:], newData[at:end]) &^ 3; same >= 32 {
				at += same
				best.usedAt, best.diffs = at, [3]uint32{}
				for i := range candidates {
					if c := &candidates[i]; c != best {
						c.restart(at, best)
						c.diffs = [3]uint32{}
					}
				}
				if at+4 > end {
					break
				}
			}
		}
		for i := max(at, searchFrom); i < at+4; i++ {
			if length, pos := m.exact.longest(newData[i:end]); length > 0 {
				add(pos-i, at)
				if length > 16 {
					searchFrom = i + length - 8
					break
				}
			}
		}
		for i, table := range m.tables {
			if length, pos := table.longest(m.image.tables[i][at:min(end, at+256)]); length > 0 {
				add(pos-at, at)
			}
		}
		word := binary.LittleEndian.Uint32(newData[at:])
		best = &candidates[0]
		for i := range candidates {
			c := &candidates[i]
			c.cost += m.stepCost(c, word, at)
			if c.cost < best.cost {
				best = c
			}
		}
		best.usedAt = at
		for i := range candidates {
			c := &candidates[i]
			if c != best && (c.cost > best.cost+costSwitch || c.offset == literal) {
				c.restart(at+4, best)
			}
		}
		lowest := best.cost
		for i := range candidates {
			candidates[i].cost -= lowest
		}
	}
	var path []segment
	for s := &best.segment; s != nil; s = s.prev {
		if len(path) == 0 || s.start < path[len(path)-1].start {
			path = append(path, *s)
		}
	}
	slices.Reverse(path)
	return path
}

// stepCost 返回以候选 c 编码 at 处四字节 word 的估计大小
func (m *matcher) stepCost(c *candidate, word uint32, at int) int32 {
	if c.offset == literal {
		return 4 * costLiteral
	}
	pos := at + c.offset
	if pos < 0 || pos+4 > len(m.oldData) {
		return 4 * costSwitch
	}
	diff := subBytes(word, binary.LittleEndian.Uint32(m.oldData[pos:]))
	cost := int32(4 * costSame)
	if diff != 0 {
		same := zeroBytes(diff)
		repeat := (zeroBytes(diff^c.diffs[0]) | zeroBytes(diff^c.diffs[1]) | zeroBytes(diff^c.diffs[2])) &^ same
		s, r := bits.OnesCount32(same), bits.OnesCount32(repeat)
		cost = int32(s*costSame + r*costRepeat + (4-s-r)*costChanged)
	}
	c.diffs = [3]uint32{diff, c.diffs[0], c.diffs[1]}
	return cost
}

// subBytes 返回 a 与 b 逐字节模 256 的差
func subBytes(a, b uint32) uint32 {
	return ((a | 0x80808080) - (b &^ 0x80808080)) ^ ((a ^ ^b) & 0x80808080)
}

// zeroBytes 把 x 中为 0 的字节标成 0x80，其余为 0
func zeroBytes(x uint32) uint32 {
	return ^((x&0x7F7F7F7F + 0x7F7F7F7F) | x | 0x7F7F7F7F)
}

// moveBoundaries 把相邻两段的分界在前后 12 字节内移到估计大小最小处
func (m *matcher) moveBoundaries(segments []segment) {
	cost := func(offset, i int) int {
		switch pos := i + offset; {
		case offset == literal:
			return costLiteral
		case pos < 0 || pos >= len(m.oldData):
			return costSwitch
		case m.oldData[pos] == m.image.data[i]:
			return costSame
		}
		return costChanged
	}
	for k := 1; k < len(segments); k++ {
		left, right := &segments[k-1], &segments[k]
		from, to := max(left.start, right.start-12), min(len(m.image.data), right.start+12)
		if k+1 < len(segments) {
			to = min(to, segments[k+1].start)
		}
		best, sum, lowest := from, 0, 0
		for i := from; i < to; i++ {
			sum += cost(left.offset, i) - cost(right.offset, i)
			if sum < lowest {
				best, lowest = i+1, sum
			}
		}
		right.start = best
	}
}

// records 把各段合成记录：相减的段开始一条，照抄的段并入前一条
func (m *matcher) records(segments []segment) []matchRecord {
	records := []matchRecord{{}}
	for i, s := range segments {
		end := len(m.image.data)
		if i+1 < len(segments) {
			end = segments[i+1].start
		}
		if s.offset == literal {
			records[len(records)-1].extraLen += end - s.start
			continue
		}
		if end > s.start {
			add := min(end-s.start, len(m.oldData)-s.start-s.offset)
			records = append(records, matchRecord{newPos: s.start, oldPos: s.start + s.offset, addLen: add, extraLen: end - s.start - add})
		}
	}
	return records
}
