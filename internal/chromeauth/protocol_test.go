package chromeauth

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"

	http "github.com/Mag1cFall/fhttp"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type testBindingKey struct {
	key *ecdsa.PrivateKey
}

func newTestBindingKey(t *testing.T) *testBindingKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &testBindingKey{key: key}
}

func (k *testBindingKey) PublicKey() ([]byte, error) {
	return x509.MarshalPKIXPublicKey(&k.key.PublicKey)
}

func (k *testBindingKey) SignSHA256(data []byte) ([]byte, error) {
	sum := sha256.Sum256(data)
	r, s, err := ecdsa.Sign(rand.Reader, k.key, sum[:])
	if err != nil {
		return nil, err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return sig, nil
}

func (k *testBindingKey) Close() {}

// extractMultiOAuthAssertion 解码请求头的 MultiOAuth protobuf，返回其中的 assertion 字段
func extractMultiOAuthAssertion(t *testing.T, authHeader string) string {
	t.Helper()
	encoded, ok := strings.CutPrefix(authHeader, "MultiOAuth ")
	if !ok {
		t.Fatalf("unexpected Authorization header %q", authHeader)
	}
	outer, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode MultiOAuth header: %v", err)
	}
	account := readProtoBytesField(t, outer, 1)
	return string(readProtoBytesField(t, account, 3))
}

func readProtoBytesField(t *testing.T, raw []byte, wantField uint64) []byte {
	t.Helper()
	for len(raw) > 0 {
		tag, n := binary.Uvarint(raw)
		if n <= 0 {
			t.Fatalf("invalid protobuf tag")
		}
		raw = raw[n:]
		fieldNum, wire := tag>>3, tag&7
		switch wire {
		case 0:
			_, vn := binary.Uvarint(raw)
			if vn <= 0 {
				t.Fatalf("invalid protobuf varint")
			}
			raw = raw[vn:]
		case 2:
			size, sn := binary.Uvarint(raw)
			if sn <= 0 || uint64(len(raw[sn:])) < size {
				t.Fatalf("invalid protobuf bytes")
			}
			val := raw[sn : sn+int(size)]
			raw = raw[sn+int(size):]
			if fieldNum == wantField {
				return val
			}
		default:
			t.Fatalf("unsupported protobuf wire type %d", wire)
		}
	}
	t.Fatalf("protobuf field %d not found", wantField)
	return nil
}

// extractAssertionChallengeAndPubKey 解析签名 JWT assertion，返回 jti 与临时 X25519 公钥
func extractAssertionChallengeAndPubKey(t *testing.T, assertion string) (string, *ecdh.PublicKey) {
	t.Helper()
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		t.Fatalf("expected JWT assertion, got %q", assertion)
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode JWT payload: %v", err)
	}
	var payload struct {
		JWTID        string `json:"jti"`
		EphemeralKey struct {
			KeyInfo string `json:"TinkKeysetPublicKeyInfo"`
		} `json:"ephemeral_key"`
	}
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		t.Fatalf("unmarshal JWT payload: %v", err)
	}
	keyset, err := base64.RawURLEncoding.DecodeString(payload.EphemeralKey.KeyInfo)
	if err != nil {
		t.Fatalf("decode Tink keyset: %v", err)
	}
	key := readProtoBytesField(t, keyset, 2)
	keyData := readProtoBytesField(t, key, 1)
	hpkePub := readProtoBytesField(t, keyData, 2)
	pubBytes := readProtoBytesField(t, hpkePub, 3)
	pub, err := ecdh.X25519().NewPublicKey(pubBytes)
	if err != nil {
		t.Fatalf("parse X25519 pubkey: %v", err)
	}
	return payload.JWTID, pub
}

func sealMultiloginCookie(t *testing.T, pub *ecdh.PublicKey, plaintext string) string {
	t.Helper()
	recipient, err := hpke.NewDHKEMPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	ct, err := hpke.Seal(recipient, hpke.HKDFSHA256(), hpke.AES128GCM(), nil, []byte(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(ct)
}

func sampleMultiloginCookies(sid, sapisid, psid string) []map[string]any {
	return []map[string]any{
		{"name": "SID", "value": sid, "domain": ".google.com", "path": "/", "isSecure": true, "isHttpOnly": true, "maxAge": 63070000},
		{"name": "SAPISID", "value": sapisid, "domain": ".google.com", "path": "/", "isSecure": true, "isHttpOnly": false, "maxAge": 63070000},
		{"name": "__Secure-1PSID", "value": psid, "domain": ".google.com", "path": "/", "isSecure": true, "isHttpOnly": true, "maxAge": 63070000},
	}
}

func sampleBoundSessionPayload() []map[string]any {
	return []map[string]any{
		{
			"is_device_bound": true,
			"domain":          "GOOGLE_COM",
			"register_session_payload": map[string]any{
				"session_identifier": "sidts_session",
				"refresh_url":        "/RotateBoundCookies",
				"credentials":        []map[string]string{{"name": "__Secure-1PSIDRTS"}},
			},
		},
	}
}

func writeMultiloginJSON(w stdhttp.ResponseWriter, status int, payload map[string]any) {
	w.WriteHeader(status)
	raw, _ := json.Marshal(payload)
	_, _ = io.WriteString(w, ")]}'\n"+string(raw))
}

// multiloginHandler 在发起请求的协程里应答 OAuthMultilogin，处理函数中可以直接结束测试
type multiloginHandler func(w stdhttp.ResponseWriter, r *http.Request)

func (handler multiloginHandler) RoundTrip(r *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	handler(recorder, r)
	return &http.Response{StatusCode: recorder.Code, Header: http.Header{}, Body: io.NopCloser(recorder.Body), Request: r}, nil
}

// TestFetchBoundCookiesDirectedAndRetry 验证绑定 OAuthMultilogin 对齐 Chromium 的解密判定与 RETRY 自动重试
func TestFetchBoundCookiesDirectedAndRetry(t *testing.T) {
	identity := chromeIdentity{account: "user@example.com", userAgent: "Chrome/157", acceptLanguage: "en-US"}
	client := &http.Client{}

	t.Run("缺少 token_binding_directed_response 时按明文 Cookie 直接成功并保留 DBSC 登记", func(t *testing.T) {
		key := newTestBindingKey(t)
		calls := 0
		client.Transport = multiloginHandler(func(w stdhttp.ResponseWriter, r *http.Request) {
			calls++
			assertion := extractMultiOAuthAssertion(t, r.Header.Get("Authorization"))
			if calls == 1 {
				if assertion != assertionSentinel {
					t.Fatalf("call 1 assertion=%q, want sentinel", assertion)
				}
				writeMultiloginJSON(w, stdhttp.StatusBadRequest, map[string]any{
					"status": "RETRY",
					"failed_accounts": []map[string]any{
						{"obfuscated_id": "111", "status": "RECOVERABLE", "token_binding_retry_response": map[string]any{"challenge": "c1"}},
					},
				})
				return
			}
			jti, _ := extractAssertionChallengeAndPubKey(t, assertion)
			if jti != "c1" {
				t.Fatalf("call 2 jti=%q, want c1", jti)
			}
			writeMultiloginJSON(w, stdhttp.StatusOK, map[string]any{
				"status":                    "OK",
				"cookies":                   sampleMultiloginCookies("plain-sid", "plain-sapisid", "plain-1psid"),
				"device_bound_session_info": sampleBoundSessionPayload(),
			})
		})

		cookies, bound, err := fetchBoundCookiesWithKey(context.Background(), client, identity, "111", "1//rt", key)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 2 || len(cookies) != 3 || cookies[0].Value != "plain-sid" || cookies[1].Value != "plain-sapisid" {
			t.Fatalf("calls=%d cookies=%+v", calls, cookies)
		}
		if bound == nil || bound.ID != "sidts_session" || bound.RefreshURL != "https://accounts.google.com/RotateBoundCookies" {
			t.Fatalf("unexpected bound session: %+v", bound)
		}
	})

	t.Run("带 token_binding_directed_response 时按 HPKE 正常解密", func(t *testing.T) {
		key := newTestBindingKey(t)
		calls := 0
		client.Transport = multiloginHandler(func(w stdhttp.ResponseWriter, r *http.Request) {
			calls++
			assertion := extractMultiOAuthAssertion(t, r.Header.Get("Authorization"))
			if calls == 1 {
				writeMultiloginJSON(w, stdhttp.StatusBadRequest, map[string]any{
					"status": "RETRY",
					"failed_accounts": []map[string]any{
						{"obfuscated_id": "111", "status": "RECOVERABLE", "token_binding_retry_response": map[string]any{"challenge": "c-enc"}},
					},
				})
				return
			}
			jti, pub := extractAssertionChallengeAndPubKey(t, assertion)
			if jti != "c-enc" {
				t.Fatalf("jti=%q, want c-enc", jti)
			}
			writeMultiloginJSON(w, stdhttp.StatusOK, map[string]any{
				"status":                          "OK",
				"token_binding_directed_response": map[string]any{},
				"cookies": sampleMultiloginCookies(
					sealMultiloginCookie(t, pub, "dec-sid"),
					sealMultiloginCookie(t, pub, "dec-sapisid"),
					sealMultiloginCookie(t, pub, "dec-1psid"),
				),
				"device_bound_session_info": sampleBoundSessionPayload(),
			})
		})

		cookies, bound, err := fetchBoundCookiesWithKey(context.Background(), client, identity, "111", "1//rt", key)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 2 || cookies[0].Value != "dec-sid" || cookies[1].Value != "dec-sapisid" || cookies[2].Value != "dec-1psid" || bound == nil {
			t.Fatalf("calls=%d cookies=%+v bound=%+v", calls, cookies, bound)
		}
	})

	t.Run("首轮 sentinel 直接返回 200 明文 Cookie 不报错", func(t *testing.T) {
		key := newTestBindingKey(t)
		calls := 0
		client.Transport = multiloginHandler(func(w stdhttp.ResponseWriter, r *http.Request) {
			calls++
			writeMultiloginJSON(w, stdhttp.StatusOK, map[string]any{
				"status":  "OK",
				"cookies": sampleMultiloginCookies("s1", "sap1", "p1"),
			})
		})

		cookies, bound, err := fetchBoundCookiesWithKey(context.Background(), client, identity, "111", "1//rt", key)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 1 || len(cookies) != 3 || cookies[0].Value != "s1" || bound != nil {
			t.Fatalf("calls=%d cookies=%+v bound=%+v", calls, cookies, bound)
		}
	})

	t.Run("二次挑战与瞬时 RETRY 自动重试至最多 3 次", func(t *testing.T) {
		key := newTestBindingKey(t)
		calls := 0
		client.Transport = multiloginHandler(func(w stdhttp.ResponseWriter, r *http.Request) {
			calls++
			assertion := extractMultiOAuthAssertion(t, r.Header.Get("Authorization"))
			switch calls {
			case 1:
				writeMultiloginJSON(w, stdhttp.StatusBadRequest, map[string]any{
					"status": "RETRY",
					"failed_accounts": []map[string]any{
						{"obfuscated_id": "111", "status": "RECOVERABLE", "token_binding_retry_response": map[string]any{"challenge": "c1"}},
					},
				})
			case 2:
				jti, _ := extractAssertionChallengeAndPubKey(t, assertion)
				if jti != "c1" {
					t.Fatalf("call 2 jti=%q, want c1", jti)
				}
				writeMultiloginJSON(w, stdhttp.StatusBadRequest, map[string]any{
					"status": "RETRY",
					"failed_accounts": []map[string]any{
						{"obfuscated_id": "111", "status": "RECOVERABLE", "token_binding_retry_response": map[string]any{"challenge": "c2"}},
					},
				})
			case 3:
				jti, _ := extractAssertionChallengeAndPubKey(t, assertion)
				if jti != "c2" {
					t.Fatalf("call 3 jti=%q, want c2", jti)
				}
				writeMultiloginJSON(w, stdhttp.StatusOK, map[string]any{
					"status":  "OK",
					"cookies": sampleMultiloginCookies("s2", "sap2", "p2"),
				})
			}
		})

		cookies, _, err := fetchBoundCookiesWithKey(context.Background(), client, identity, "111", "1//rt", key)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 3 || cookies[0].Value != "s2" {
			t.Fatalf("calls=%d cookies=%+v", calls, cookies)
		}
	})

	t.Run("未传临时公钥却收到 token_binding_directed_response 时拒绝而不写密文", func(t *testing.T) {
		key := newTestBindingKey(t)
		calls := 0
		client.Transport = multiloginHandler(func(w stdhttp.ResponseWriter, r *http.Request) {
			calls++
			writeMultiloginJSON(w, stdhttp.StatusOK, map[string]any{
				"status":                          "OK",
				"token_binding_directed_response": map[string]any{},
				"cookies":                         sampleMultiloginCookies("enc-sid", "enc-sapisid", "enc-1psid"),
			})
		})

		if _, _, err := fetchBoundCookiesWithKey(context.Background(), client, identity, "111", "1//rt", key); err == nil || !strings.Contains(err.Error(), "加密 Cookie") {
			t.Fatalf("expected unexpected-encrypted error on sentinel, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("sentinel calls=%d, want 1", calls)
		}
		if _, err := fetchBearerCookies(context.Background(), client, identity, "111", "1//rt"); err == nil || !strings.Contains(err.Error(), "加密 Cookie") {
			t.Fatalf("expected unexpected-encrypted error on bearer, got %v", err)
		}
	})

	t.Run("MultiBearer 瞬时 RETRY 自动重试，耗尽报 ErrSignInUnavailable，INVALID_TOKENS 不重试", func(t *testing.T) {
		calls := 0
		client.Transport = multiloginHandler(func(w stdhttp.ResponseWriter, r *http.Request) {
			calls++
			if calls < 3 {
				writeMultiloginJSON(w, stdhttp.StatusOK, map[string]any{"status": "RETRY"})
				return
			}
			writeMultiloginJSON(w, stdhttp.StatusOK, map[string]any{
				"status":  "OK",
				"cookies": sampleMultiloginCookies("b-sid", "b-sapisid", "b-1psid"),
			})
		})
		cookies, err := fetchBearerCookies(context.Background(), client, identity, "111", "1//rt")
		if err != nil || calls != 3 || cookies[0].Value != "b-sid" {
			t.Fatalf("calls=%d cookies=%+v err=%v", calls, cookies, err)
		}

		calls = 0
		client.Transport = multiloginHandler(func(w stdhttp.ResponseWriter, r *http.Request) {
			calls++
			writeMultiloginJSON(w, stdhttp.StatusOK, map[string]any{"status": "RETRY"})
		})
		err = nil
		if _, err = fetchBearerCookies(context.Background(), client, identity, "111", "1//rt"); !errors.Is(err, aistudio.ErrSignInUnavailable) || calls != 3 {
			t.Fatalf("exhausted RETRY calls=%d err=%v, want ErrSignInUnavailable", calls, err)
		}

		calls = 0
		client.Transport = multiloginHandler(func(w stdhttp.ResponseWriter, r *http.Request) {
			calls++
			writeMultiloginJSON(w, stdhttp.StatusForbidden, map[string]any{"status": "INVALID_TOKENS"})
		})
		if _, err = fetchBearerCookies(context.Background(), client, identity, "111", "1//rt"); !errors.Is(err, ErrCredentialsRejected) || calls != 1 {
			t.Fatalf("INVALID_TOKENS calls=%d err=%v, want ErrCredentialsRejected", calls, err)
		}
	})
}
