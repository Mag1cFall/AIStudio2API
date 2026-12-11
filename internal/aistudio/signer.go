package aistudio

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

const (
	aiStudioOrigin = "https://aistudio.google.com"
	aiStudioHost   = "aistudio.google.com"
)

var signatureCookies = [...]struct {
	label string
	name  string
}{
	{label: "SAPISIDHASH", name: "SAPISID"},
	{label: "SAPISID1PHASH", name: "__Secure-1PAPISID"},
	{label: "SAPISID3PHASH", name: "__Secure-3PAPISID"},
}

// Signer 按 docs/protocol.md「SAPISID 授权」生成三段 SAPISID 授权头，无状态且并发安全
type Signer struct{}

func NewSigner() *Signer {
	return &Signer{}
}

// Authorization 使用当前时间生成三段 SAPISID 授权头，缺少任一有效 Cookie 时返回 ErrAuthenticationRequired
func (s *Signer) Authorization(state StorageState) (string, error) {
	return s.AuthorizationAt(state, time.Now())
}

// signatureValues 单遍扫描三段签名 Cookie，跳过已过期与分区项，同名项优先最长匹配路径
func signatureValues(state StorageState, nowSec float64) ([len(signatureCookies)]string, error) {
	var values [len(signatureCookies)]string
	paths := [len(signatureCookies)]int{-1, -1, -1}
	for index := range state.Cookies {
		cookie := &state.Cookies[index]
		slot := -1
		switch cookie.Name {
		case "SAPISID":
			slot = 0
		case "__Secure-1PAPISID":
			slot = 1
		case "__Secure-3PAPISID":
			slot = 2
		default:
			continue
		}
		if cookie.PartitionKey != "" || cookie.Value == "" || (cookie.Expires >= 0 && cookie.Expires <= nowSec) {
			continue
		}
		if !cookieDomainMatches(cookie.Domain, aiStudioHost) || !cookiePathMatches(cookie.Path, "/") {
			continue
		}
		if len(cookie.Path) > paths[slot] {
			values[slot] = cookie.Value
			paths[slot] = len(cookie.Path)
		}
	}
	for slot, item := range signatureCookies {
		if paths[slot] < 0 {
			return values, fmt.Errorf("%w: storage state 缺少有效 Cookie: %s", camoufoxnative.ErrAuthenticationRequired, item.name)
		}
	}
	return values, nil
}

// OriginHashes 返回不带时间戳的三段 SAPISID 摘要，官网 play.google.com/log 上报以它作 auth 参数与 Authorization 头
func (s *Signer) OriginHashes(state StorageState) (string, error) {
	values, err := signatureValues(state, float64(time.Now().UnixNano())/1e9)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(180)
	var srcBuf [192]byte
	var hexBuf [sha1.Size * 2]byte
	for slot, item := range signatureCookies {
		if slot > 0 {
			b.WriteByte(' ')
		}
		src := append(srcBuf[:0], values[slot]...)
		src = append(src, ' ')
		src = append(src, aiStudioOrigin...)
		digest := sha1.Sum(src)
		hex.Encode(hexBuf[:], digest[:])
		b.WriteString(item.label)
		b.WriteByte(' ')
		b.Write(hexBuf[:])
	}
	return b.String(), nil
}

// AuthorizationAt 使用指定时间生成三段 SAPISID 授权头，缺少任一有效 Cookie 时返回 ErrAuthenticationRequired
func (s *Signer) AuthorizationAt(state StorageState, now time.Time) (string, error) {
	timestamp := now.Unix()
	values, err := signatureValues(state, float64(timestamp))
	if err != nil {
		return "", err
	}
	var tsBuf [24]byte
	ts := strconv.AppendInt(tsBuf[:0], timestamp, 10)
	var b strings.Builder
	b.Grow(220)
	var srcBuf [224]byte
	var hexBuf [sha1.Size * 2]byte
	for slot, item := range signatureCookies {
		if slot > 0 {
			b.WriteByte(' ')
		}
		src := append(srcBuf[:0], ts...)
		src = append(src, ' ')
		src = append(src, values[slot]...)
		src = append(src, ' ')
		src = append(src, aiStudioOrigin...)
		digest := sha1.Sum(src)
		hex.Encode(hexBuf[:], digest[:])
		b.WriteString(item.label)
		b.WriteByte(' ')
		b.Write(ts)
		b.WriteByte('_')
		b.Write(hexBuf[:])
	}
	return b.String(), nil
}
