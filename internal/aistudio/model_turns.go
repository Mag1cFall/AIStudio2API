package aistudio

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"
)

// modelTurnLimit 是本进程保存的 Playground 模型轮条数上限
const modelTurnLimit = 1000

// modelTurn 是一次 Playground 生成按上游顺序给出的模型轮 Part 与最后一帧的轮次令牌
type modelTurn struct {
	parts     []Part
	turnToken string
}

// modelTurnKey 是请求所用 API key 与到该模型轮为止的对话摘要
type modelTurnKey struct {
	apiKey string
	digest string
}

// modelTurnEntry 是模型回复历史中的一条记录
type modelTurnEntry struct {
	key  modelTurnKey
	turn modelTurn
}

// modelTurnHistory 按 API key 与对话摘要以 LRU 方式保存本进程生成的模型轮（上限 modelTurnLimit）
// 客户端回传同一回复时与官网一致带回思考 Part、签名 Part 与轮次令牌；mu 保护 entries 与 order，并发安全
type modelTurnHistory struct {
	mu      sync.Mutex
	entries map[modelTurnKey]*list.Element
	order   list.List
}

func newModelTurnHistory() *modelTurnHistory {
	return &modelTurnHistory{entries: make(map[modelTurnKey]*list.Element)}
}

// store 保存接在 tip 所在对话之后生成的模型轮；tip 为模型轮、回复带内联媒体或没有思考、签名与轮次令牌时不保存，达到上限时淘汰最久未用的一条
func (turns *modelTurnHistory) store(apiKey string, tip turnLink, turn modelTurn) {
	if tip.model || slices.ContainsFunc(turn.parts, func(part Part) bool { return part.InlineData != nil }) ||
		turn.turnToken == "" && !slices.ContainsFunc(turn.parts, func(part Part) bool { return part.Thought || part.ThoughtSignature != "" }) {
		return
	}
	key := modelTurnKey{apiKey: apiKey, digest: turnLinkDigest(tip.digest, true, turn.parts)}
	turns.mu.Lock()
	defer turns.mu.Unlock()
	if element, exists := turns.entries[key]; exists {
		element.Value = modelTurnEntry{key: key, turn: turn}
		turns.order.MoveToFront(element)
		return
	}
	if turns.order.Len() >= modelTurnLimit {
		oldest := turns.order.Back()
		delete(turns.entries, oldest.Value.(modelTurnEntry).key)
		turns.order.Remove(oldest)
	}
	turns.entries[key] = turns.order.PushFront(modelTurnEntry{key: key, turn: turn})
}

// restore 把对话中本进程生成过的模型轮换成生成时的 Part 并刷新其最近使用顺序，函数调用沿用客户端回传的 ID，返回改写后的对话、最后一个模型轮的轮次令牌与对话最后一组轮次的累积摘要
func (turns *modelTurnHistory) restore(apiKey string, contents []Content) ([]Content, string, turnLink) {
	links := turnLinks(contents)
	turns.mu.Lock()
	defer turns.mu.Unlock()
	restored := make([]Content, 0, len(contents))
	token := ""
	start := 0
	var tip turnLink
	for _, link := range links {
		if link.model {
			if element, found := turns.entries[modelTurnKey{apiKey: apiKey, digest: link.digest}]; found {
				turns.order.MoveToFront(element)
				turn := element.Value.(modelTurnEntry).turn
				restored = append(restored, Content{Role: RoleAssistant, Parts: withCallIDs(turn.parts, contents[start:link.end])})
				token = turn.turnToken
			} else {
				restored = append(restored, contents[start:link.end]...)
				token = ""
			}
		} else {
			restored = append(restored, contents[start:link.end]...)
		}
		start, tip = link.end, link
	}
	return restored, token, tip
}

// withCallIDs 返回 parts 的副本，其中的函数调用依次换成 echoed 中函数调用的 ID
func withCallIDs(parts []Part, echoed []Content) []Part {
	var ids []string
	for _, content := range echoed {
		for _, part := range content.Parts {
			if part.FunctionCall != nil {
				ids = append(ids, part.FunctionCall.ID)
			}
		}
	}
	restored := slices.Clone(parts)
	for index, part := range restored {
		if part.FunctionCall == nil {
			continue
		}
		call := *part.FunctionCall
		call.ID, ids = ids[0], ids[1:]
		restored[index].FunctionCall = &call
	}
	return restored
}

// turnLink 是对话中一组连续的模型轮或其余轮次结束处的累积摘要
type turnLink struct {
	end    int
	model  bool
	digest string
}

// turnChain 是一份对话与其末尾一组轮次的累积摘要
type turnChain struct {
	contents []Content
	tip      turnLink
}

// tipOf 返回 contents 末尾一组轮次的累积摘要：contents 就是 chain 记下的那份对话时直接沿用，否则重新计算
func (chain turnChain) tipOf(contents []Content) turnLink {
	if len(contents) > 0 && len(chain.contents) == len(contents) && &chain.contents[0] == &contents[0] {
		return chain.tip
	}
	links := turnLinks(contents)
	if len(links) == 0 {
		return turnLink{}
	}
	return links[len(links)-1]
}

// turnLinks 把对话按连续的模型轮与其余轮次分组，返回每组结束处的累积摘要
func turnLinks(contents []Content) []turnLink {
	var links []turnLink
	digest := ""
	for start := 0; start < len(contents); {
		model := contents[start].Role == RoleAssistant
		parts := slices.Clip(contents[start].Parts)
		end := start + 1
		for ; end < len(contents) && (contents[end].Role == RoleAssistant) == model; end++ {
			parts = append(parts, contents[end].Parts...)
		}
		digest = turnLinkDigest(digest, model, parts)
		links = append(links, turnLink{end: end, model: model, digest: digest})
		start = end
	}
	return links
}

// turnLinkDigest 返回在 previous 之后接上一组轮次的累积 SHA-256 摘要
// 正文 Part 直接连接并去首尾空白，函数调用计入名称与规范参数，函数结果计入规范内容，其余 Part 去签名且内联数据取 SHA-256
// 思考与调用 ID 不计入，确保客户端回传的模型轮与服务原输出得到相同摘要
func turnLinkDigest(previous string, model bool, parts []Part) string {
	key, cacheable := turnDigestKey(previous, model, parts)
	if cacheable {
		if digest, ok := turnDigests.get(key); ok {
			return digest
		}
	}
	digest := computeTurnLinkDigest(previous, model, parts)
	if cacheable {
		turnDigests.put(key, digest)
	}
	return digest
}

// computeTurnLinkDigest 不经缓存计算 turnLinkDigest 的摘要
func computeTurnLinkDigest(previous string, model bool, parts []Part) string {
	digest, _ := encodeTurnLinkDigest(previous, model, parts, func(call *FunctionCall) (any, bool) {
		return []any{call.Name, canonicalJSON(call.Arguments)}, true
	})
	return digest
}

// encodeTurnLinkDigest 按通用规范计算轮次链接摘要，encodeCall 决定如何编码函数调用并返回是否继续
func encodeTurnLinkDigest(previous string, model bool, parts []Part, encodeCall func(*FunctionCall) (any, bool)) (string, bool) {
	var text []string
	items := []any{}
	for _, part := range parts {
		switch {
		case part.Thought:
		case part.FunctionCall != nil:
			item, ok := encodeCall(part.FunctionCall)
			if !ok {
				return "", false
			}
			items = append(items, item)
		case part.FunctionResult != nil:
			items = append(items, []any{canonicalJSON(part.FunctionResult.Content)})
		case part.Text != "":
			text = append(text, part.Text)
		case !part.payload():
		default:
			part.ThoughtSignature = ""
			if part.InlineData != nil {
				sum := part.InlineData.SHA256()
				part.InlineData = &Blob{MIME: part.InlineData.MIME, Data: sum[:]}
			} else if part.File != nil && part.File.inlineMIME != "" {
				sum := part.File.inlineSHA256
				mime := part.File.inlineMIME
				part.File = nil
				part.InlineData = &Blob{MIME: mime, Data: sum[:]}
			}
			items = append(items, part)
		}
	}
	encoded, _ := json.Marshal([]any{previous, model, strings.TrimSpace(strings.Join(text, "")), items})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), true
}

// turnDigestLimit 是本进程缓存的轮次摘要条数上限
const turnDigestLimit = 4096

// turnDigestCache 是 FIFO 轮次摘要缓存（上限 turnDigestLimit），键为前序摘要与轮次原文的 SHA-256；mu 保护内部字段，并发安全
type turnDigestCache struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]string
	order   [][sha256.Size]byte
}

// turnDigests 是本进程的轮次摘要缓存，同一对话的后续请求与同一请求的多次计算沿用已算出的摘要
var turnDigests = &turnDigestCache{entries: make(map[[sha256.Size]byte]string)}

func (cache *turnDigestCache) get(key [sha256.Size]byte) (string, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	digest, ok := cache.entries[key]
	return digest, ok
}

// put 保存未缓存的键，达到 turnDigestLimit 时淘汰最早写入的条目
func (cache *turnDigestCache) put(key [sha256.Size]byte, digest string) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if _, exists := cache.entries[key]; exists {
		return
	}
	cache.entries[key] = digest
	cache.order = append(cache.order, key)
	if len(cache.order) > turnDigestLimit {
		delete(cache.entries, cache.order[0])
		cache.order = cache.order[1:]
	}
}

// turnDigestKey 返回轮次摘要的缓存键：前序摘要、角色与按 turnLinkDigest 计入的正文、函数调用与函数结果原文；含其余 Part 的轮次不缓存
func turnDigestKey(previous string, model bool, parts []Part) ([sha256.Size]byte, bool) {
	hash := sha256.New()
	var chunk [4096]byte
	header := func(kind byte, size int) {
		chunk[0] = kind
		binary.LittleEndian.PutUint64(chunk[1:9], uint64(size))
		hash.Write(chunk[:9])
	}
	write := func(kind byte, value []byte) {
		header(kind, len(value))
		hash.Write(value)
	}
	writeString := func(kind byte, value string) {
		header(kind, len(value))
		for len(value) > 0 {
			count := copy(chunk[:], value)
			hash.Write(chunk[:count])
			value = value[count:]
		}
	}
	writeString('p', previous)
	if model {
		header('m', 0)
	}
	for _, part := range parts {
		switch {
		case part.Thought:
		case part.FunctionCall != nil:
			writeString('c', part.FunctionCall.Name)
			write('a', part.FunctionCall.Arguments)
		case part.FunctionResult != nil:
			write('r', part.FunctionResult.Content)
		case part.Text != "":
			writeString('t', part.Text)
		case !part.payload():
		default:
			return [sha256.Size]byte{}, false
		}
	}
	return [sha256.Size]byte(hash.Sum(nil)), true
}

// canonicalJSON 返回键按字典序排列、不含空白的 JSON，不是 JSON 时返回去掉首尾空白的原文
func canonicalJSON(raw json.RawMessage) string {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return strings.TrimSpace(string(raw))
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}
