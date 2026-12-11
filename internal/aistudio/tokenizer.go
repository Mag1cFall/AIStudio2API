package aistudio

import (
	"container/list"
	"encoding/binary"
	"hash/maphash"
	"math"
	"math/bits"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

// tokenizerIdleTimeout 是本地分词词表在无计数请求后的空闲回收时长
var tokenizerIdleTimeout = 5 * time.Minute

// compactBPE 是 Gemma 3 SentencePiece BPE 词表的紧凑计数结构，构建后只读且并发安全
// offs/lens 索引拼接字节串 blob；hashTable 为 2 的幂长度线性探测表，槽值存 pieceID+1（0 表示空槽）
type compactBPE struct {
	blob          string
	offs          []uint32
	lens          []uint16
	scores        []float32
	hashTable     []uint32
	hashMask      uint32
	reserved      map[string]bool
	userDefined   map[string]bool
	userFirstByte [256]bool
	userMinLen    int
	userMaxLen    int
	byteFallback  bool
}

func fnv64a(s string) uint64 {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

func (c *compactBPE) piece(id uint32) string {
	o := c.offs[id]
	return c.blob[o : o+uint32(c.lens[id])]
}

func (c *compactBPE) lookup(s string) (uint32, bool) {
	h := uint32(fnv64a(s)) & c.hashMask
	for {
		slot := c.hashTable[h]
		if slot == 0 {
			return 0, false
		}
		id := slot - 1
		if c.piece(id) == s {
			return id, true
		}
		h = (h + 1) & c.hashMask
	}
}

// tokenizerState 管理分词器按需加载与空闲回收
// mu 保护 bpe、lastUsed 与 timer；loadMu 串行化词表冷加载；加锁顺序须为 loadMu -> mu，持 mu 期间不做加载
var tokenizerState struct {
	mu       sync.Mutex
	loadMu   sync.Mutex
	bpe      *compactBPE
	lastUsed time.Time
	timer    *time.Timer
}

// geminiTokenizer 返回已加载的紧凑 BPE 计数器并在空闲超过 tokenizerIdleTimeout 后释放词表内存
func geminiTokenizer() *compactBPE {
	now := time.Now()
	tokenizerState.mu.Lock()
	if bpe := tokenizerState.bpe; bpe != nil {
		tokenizerState.lastUsed = now
		tokenizerState.mu.Unlock()
		return bpe
	}
	tokenizerState.mu.Unlock()

	tokenizerState.loadMu.Lock()
	defer tokenizerState.loadMu.Unlock()

	tokenizerState.mu.Lock()
	if bpe := tokenizerState.bpe; bpe != nil {
		tokenizerState.lastUsed = time.Now()
		tokenizerState.mu.Unlock()
		return bpe
	}
	tokenizerState.mu.Unlock()

	loaded := loadGeminiTokenizer()

	tokenizerState.mu.Lock()
	tokenizerState.bpe = loaded
	tokenizerState.lastUsed = time.Now()
	if tokenizerState.timer == nil {
		tokenizerState.timer = time.AfterFunc(tokenizerIdleTimeout, evictGeminiTokenizer)
	} else {
		tokenizerState.timer.Reset(tokenizerIdleTimeout)
	}
	tokenizerState.mu.Unlock()
	return loaded
}

func evictGeminiTokenizer() {
	tokenizerState.mu.Lock()
	defer tokenizerState.mu.Unlock()
	if tokenizerState.bpe == nil {
		return
	}
	if remaining := tokenizerIdleTimeout - time.Since(tokenizerState.lastUsed); remaining > 0 {
		tokenizerState.timer.Reset(remaining)
		return
	}
	tokenizerState.bpe = nil
	tokenizerState.timer = nil
}

func readProtoVarint(b []byte, i int) (uint64, int) {
	var v uint64
	var shift uint
	for i < len(b) {
		c := b[i]
		i++
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, i
		}
		shift += 7
	}
	return v, i
}

// loadGeminiTokenizer 直接解码 SentencePiece ModelProto 二进制线格式
// 顶层 field 1 为 SentencePiece（1=piece、2=score float32、3=type，默认 1=NORMAL）
// 顶层 field 2 为 TrainerSpec（35=byte_fallback）；type 1/4/5 写入哈希表，除 2(UNKNOWN) 外其余写入 reserved
func loadGeminiTokenizer() *compactBPE {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		panic(err)
	}
	modelBytes, err := geminiTokenizerModelBytes()
	if err != nil {
		panic(err)
	}
	raw, err := decoder.DecodeAll(modelBytes, nil)
	decoder.Close()
	if err != nil {
		panic(err)
	}
	var blob strings.Builder
	blob.Grow(len(raw) / 2)
	offs := make([]uint32, 0, 262144)
	lens := make([]uint16, 0, 262144)
	scores := make([]float32, 0, 262144)
	types := make([]uint8, 0, 262144)
	byteFallback := false
	for i := 0; i < len(raw); {
		tag, ni := readProtoVarint(raw, i)
		i = ni
		fn, wt := tag>>3, tag&7
		switch wt {
		case 0:
			_, i = readProtoVarint(raw, i)
		case 1:
			i += 8
		case 5:
			i += 4
		case 2:
			ln, ni := readProtoVarint(raw, i)
			i = ni
			sub := raw[i : i+int(ln)]
			i += int(ln)
			if fn == 1 {
				var pieceBytes []byte
				var score float32
				var pieceType uint8 = 1
				for j := 0; j < len(sub); {
					st, nj := readProtoVarint(sub, j)
					j = nj
					sfn, swt := st>>3, st&7
					switch swt {
					case 0:
						v, nj := readProtoVarint(sub, j)
						j = nj
						if sfn == 3 {
							pieceType = uint8(v)
						}
					case 5:
						if sfn == 2 {
							score = math.Float32frombits(binary.LittleEndian.Uint32(sub[j : j+4]))
						}
						j += 4
					case 1:
						j += 8
					case 2:
						sln, nj := readProtoVarint(sub, j)
						j = nj
						if sfn == 1 {
							pieceBytes = sub[j : j+int(sln)]
						}
						j += int(sln)
					}
				}
				offs = append(offs, uint32(blob.Len()))
				lens = append(lens, uint16(len(pieceBytes)))
				blob.Write(pieceBytes)
				scores = append(scores, score)
				types = append(types, pieceType)
			} else if fn == 2 {
				for j := 0; j < len(sub); {
					st, nj := readProtoVarint(sub, j)
					j = nj
					sfn, swt := st>>3, st&7
					switch swt {
					case 0:
						v, nj := readProtoVarint(sub, j)
						j = nj
						if sfn == 35 {
							byteFallback = v != 0
						}
					case 1:
						j += 8
					case 5:
						j += 4
					case 2:
						sln, nj := readProtoVarint(sub, j)
						j = nj + int(sln)
					}
				}
			}
		}
	}
	blobStr := blob.String()
	n := len(offs)
	capPow := uint32(1) << bits.Len(uint(n*2))
	if capPow < 16 {
		capPow = 16
	}
	table := make([]uint32, capPow)
	mask := capPow - 1
	userDefined := map[string]bool{}
	reserved := map[string]bool{}
	var userFirst [256]bool
	uMin, uMax := math.MaxInt, 0
	for id := 0; id < n; id++ {
		tp := types[id]
		p := blobStr[offs[id] : offs[id]+uint32(lens[id])]
		if tp == 1 || tp == 4 || tp == 5 {
			h := uint32(fnv64a(p)) & mask
			for table[h] != 0 {
				h = (h + 1) & mask
			}
			table[h] = uint32(id + 1)
			if tp == 4 {
				userDefined[p] = true
				if len(p) > 0 {
					userFirst[p[0]] = true
				}
				if len(p) < uMin {
					uMin = len(p)
				}
				if len(p) > uMax {
					uMax = len(p)
				}
			}
		} else if tp != 2 {
			reserved[p] = true
		}
	}
	return &compactBPE{
		blob:          blobStr,
		offs:          offs,
		lens:          lens,
		scores:        scores,
		hashTable:     table,
		hashMask:      mask,
		reserved:      reserved,
		userDefined:   userDefined,
		userFirstByte: userFirst,
		userMinLen:    uMin,
		userMaxLen:    uMax,
		byteFallback:  byteFallback,
	}
}

// Count 返回 text 经 Gemma 3 SentencePiece BPE 分词后的 Token 数，并发安全
// 空格归一为 U+2581，按最大堆（高分优先、同分靠左优先）合并，userDefined 词元不参与合并
func (c *compactBPE) Count(text string) int {
	if text == "" {
		return 0
	}
	text = strings.ReplaceAll(text, " ", "\u2581")
	type sym struct {
		prev, next int32
		noMerge    bool
		start, end int32
	}
	syms := make([]sym, 0, len(text))
	for pos := 0; pos < len(text); {
		rem := text[pos:]
		found, slen := false, 0
		if len(c.userDefined) > 0 && c.userFirstByte[rem[0]] && len(rem) >= c.userMinLen {
			for l := min(c.userMaxLen, len(rem)); l >= c.userMinLen; l-- {
				if c.userDefined[rem[:l]] {
					slen, found = l, true
					break
				}
			}
		}
		if !found {
			_, slen = utf8.DecodeRuneInString(rem)
		}
		idx := int32(len(syms))
		syms = append(syms, sym{prev: idx - 1, next: idx + 1, noMerge: found, start: int32(pos), end: int32(pos + slen)})
		pos += slen
	}
	syms[len(syms)-1].next = -1
	type cand struct {
		left, right, length int32
		score               float32
	}
	heap := make([]cand, 0, len(syms))
	less := func(a, b cand) bool {
		if a.score != b.score {
			return a.score > b.score
		}
		return a.left < b.left
	}
	push := func(v cand) {
		heap = append(heap, v)
		for i := len(heap) - 1; i > 0; {
			p := (i - 1) >> 1
			if !less(heap[i], heap[p]) {
				break
			}
			heap[i], heap[p] = heap[p], heap[i]
			i = p
		}
	}
	pop := func() cand {
		top, last := heap[0], heap[len(heap)-1]
		heap = heap[:len(heap)-1]
		if len(heap) > 0 {
			heap[0] = last
			for i, n := 0, len(heap); ; {
				l, r, best := 2*i+1, 2*i+2, i
				if l < n && less(heap[l], heap[best]) {
					best = l
				}
				if r < n && less(heap[r], heap[best]) {
					best = r
				}
				if best == i {
					break
				}
				heap[i], heap[best] = heap[best], heap[i]
				i = best
			}
		}
		return top
	}
	maybeAdd := func(left, right int32) {
		if left < 0 || right < 0 || syms[left].noMerge || syms[right].noMerge {
			return
		}
		merged := text[syms[left].start:syms[right].end]
		if id, ok := c.lookup(merged); ok {
			push(cand{left: left, right: right, length: int32(len(merged)), score: c.scores[id]})
		}
	}
	for i := int32(1); i < int32(len(syms)); i++ {
		maybeAdd(i-1, i)
	}
	for len(heap) > 0 {
		m := pop()
		l, r := &syms[m.left], &syms[m.right]
		if l.end == l.start || r.end == r.start || (l.end-l.start)+(r.end-r.start) != m.length {
			continue
		}
		l.end, r.end, l.next = r.end, r.start, r.next
		if r.next >= 0 {
			syms[r.next].prev = m.left
		}
		maybeAdd(l.prev, m.left)
		maybeAdd(m.left, l.next)
	}
	total := 0
	for i := int32(0); i >= 0; i = syms[i].next {
		s := text[syms[i].start:syms[i].end]
		if c.reserved[s] {
			total++
		} else if _, ok := c.lookup(s); ok {
			total++
		} else if c.byteFallback {
			total += len(s)
		} else {
			total++
		}
	}
	return total
}

// tokenCountCacheMinBytes 是缓存本地 Token 数的最短文本字节数
const tokenCountCacheMinBytes = 1024

// tokenCountCacheLimit 是本地 Token 数缓存的条目上限，达到上限时淘汰最久未用的条目
const tokenCountCacheLimit = 4096

// tokenCountEntry 是本地 Token 数缓存的一条记录
type tokenCountEntry struct {
	key   uint64
	count int64
}

// tokenCountCache 按 maphash 缓存长文本（>= tokenCountCacheMinBytes 字节）的本地 Token 数
// 采用 LRU 淘汰（上限 tokenCountCacheLimit），内嵌 Mutex 保护 entries 与 order；锁外调用 segmentedTokens
var tokenCountCache = struct {
	sync.Mutex
	seed    maphash.Seed
	entries map[uint64]*list.Element
	order   list.List
}{seed: maphash.MakeSeed(), entries: map[uint64]*list.Element{}}

func localTextTokens(value string) int64 {
	if len(value) < tokenCountCacheMinBytes {
		return segmentedTokens(value)
	}
	key := maphash.String(tokenCountCache.seed, value)
	tokenCountCache.Lock()
	if element, ok := tokenCountCache.entries[key]; ok {
		tokenCountCache.order.MoveToFront(element)
		count := element.Value.(tokenCountEntry).count
		tokenCountCache.Unlock()
		return count
	}
	tokenCountCache.Unlock()
	count := segmentedTokens(value)
	tokenCountCache.Lock()
	defer tokenCountCache.Unlock()
	if element, ok := tokenCountCache.entries[key]; ok {
		tokenCountCache.order.MoveToFront(element)
		return count
	}
	if tokenCountCache.order.Len() >= tokenCountCacheLimit {
		oldest := tokenCountCache.order.Back()
		delete(tokenCountCache.entries, oldest.Value.(tokenCountEntry).key)
		tokenCountCache.order.Remove(oldest)
	}
	tokenCountCache.entries[key] = tokenCountCache.order.PushFront(tokenCountEntry{key: key, count: count})
	return count
}

// tokenSegmentLimit 是分段 Token 数缓存每一代的条目上限
const tokenSegmentLimit = 1 << 16

// tokenSegments 为两代分段 Token 数缓存（每代上限 tokenSegmentLimit 条），内嵌 Mutex 保护 current 与 previous
// current 满时整体转为 previous，previous 命中项提升回 current；缺失分段在锁外分词
var tokenSegments = struct {
	sync.Mutex
	current, previous map[string]int32
}{current: map[string]int32{}}

// textSegments 在跟在非空格字符后的空格处切分文本，"> </" 与原文 “▁” 后的空格不切
// Gemma 3 词表仅 ">▁</" 在非空白后含空格，且空格归一为 “▁” 后与原文 “▁” 相连，故各段分词总数与整段相同
func textSegments(text string) []string {
	var segments []string
	start := 0
	for i := 1; i < len(text); i++ {
		if text[i] == ' ' && text[i-1] != ' ' && !(text[i-1] == '>' && strings.HasPrefix(text[i+1:], "</")) && !strings.HasSuffix(text[:i], "▁") {
			segments = append(segments, text[start:i])
			start = i
		}
	}
	if start < len(text) {
		segments = append(segments, text[start:])
	}
	return segments
}

// rememberSegment 在持有 tokenSegments 锁时以分段的独立副本为键记下 Token 数，当代满 tokenSegmentLimit 条时先轮换
func rememberSegment(segment string, count int32) {
	if len(tokenSegments.current) >= tokenSegmentLimit {
		tokenSegments.previous, tokenSegments.current = tokenSegments.current, make(map[string]int32, tokenSegmentLimit)
	}
	tokenSegments.current[strings.Clone(segment)] = count
}

// segmentedTokens 返回 text 各段 Token 数之和，分段 Token 数取自 tokenSegments，缺少的分段在锁外分词后写回
func segmentedTokens(text string) int64 {
	segments := textSegments(text)
	counts := make([]int32, len(segments))
	var missing []int
	tokenSegments.Lock()
	for index, segment := range segments {
		if count, ok := tokenSegments.current[segment]; ok {
			counts[index] = count
		} else if count, ok := tokenSegments.previous[segment]; ok {
			counts[index] = count
			rememberSegment(segment, count)
		} else {
			missing = append(missing, index)
		}
	}
	tokenSegments.Unlock()
	encoded := make(map[string]int32, len(missing))
	for _, index := range missing {
		count, ok := encoded[segments[index]]
		if !ok {
			count = int32(geminiTokenizer().Count(segments[index]))
			encoded[segments[index]] = count
		}
		counts[index] = count
	}
	if len(encoded) > 0 {
		tokenSegments.Lock()
		for segment, count := range encoded {
			rememberSegment(segment, count)
		}
		tokenSegments.Unlock()
	}
	var total int64
	for _, count := range counts {
		total += int64(count)
	}
	return total
}
