// Package egress 检测出口能否连到 AI Studio，经出口在线查询公网 IP 与所在的国家和时区，推出出口所在地的语言
package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
)

// Exit 是一个出口的公网 IP 与按 IP 定位的国家、时区和语言
type Exit struct {
	IP       string `json:"ip"`
	Country  string `json:"country"`
	Timezone string `json:"timezone"`
	Locale   string `json:"locale"`
}

// lookupTarget 是一个返回请求方公网 IP、国家代码与 IANA 时区的查询服务
type lookupTarget struct {
	url string
	cdn bool
}

// lookupTargets 同时请求；非 CDN 服务有有效结果时优先采用，全部失败后才使用 CDN 服务的结果
var lookupTargets = []lookupTarget{
	{url: "https://ipinfo.io/json"},
	{url: "https://api.ipquery.io/?format=json"},
	{url: "https://ipapi.co/json/", cdn: true},
	{url: "https://ipwho.is/", cdn: true},
	{url: "https://api.ip.sb/geoip", cdn: true},
}

// lookupTimeout 是一次出口查询等待全部查询服务的总时限
const lookupTimeout = 5 * time.Second

const (
	fallbackLocale   = "en-US"
	fallbackTimezone = "UTC"
)

// checkTarget 是检测出口时建立 TCP 隧道的目标地址
const checkTarget = "aistudio.google.com:443"

// Check 经代理向 AI Studio 建立 TCP 隧道（单次拨号超时 15s），proxy 为空时直连，建连成功即判定出口可用并关闭连接
func Check(ctx context.Context, proxy string) error {
	var dialer proxydial.ContextDialer = &net.Dialer{}
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		parsed, err := url.Parse(proxy)
		if err != nil {
			return err
		}
		if dialer, err = proxydial.Dialer(parsed); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	connection, err := dialer.DialContext(ctx, "tcp", checkTarget)
	if err != nil {
		return err
	}
	return connection.Close()
}

// answer 是查询服务的响应：国家代码在 country 或 country_code，时区是字符串或带 id 的对象，ipquery.io 的字段在 location 内
type answer struct {
	IP          string          `json:"ip"`
	Country     string          `json:"country"`
	CountryCode string          `json:"country_code"`
	Timezone    json.RawMessage `json:"timezone"`
	Location    struct {
		CountryCode string `json:"country_code"`
		Timezone    string `json:"timezone"`
	} `json:"location"`
}

// Lookup 经 proxy 查询各查询服务，非 CDN 服务有有效结果时优先采用，全部失败后才使用 CDN 服务的结果（IP、国家代码、时区与 CLDR 最可能语言）
// proxy 为空时直连，总时限 lookupTimeout
func Lookup(ctx context.Context, proxy string) (Exit, error) {
	client, err := newClient(proxy)
	if err != nil {
		return Exit{}, err
	}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	type lookupResult struct {
		exit Exit
		err  error
		cdn  bool
	}
	results := make(chan lookupResult, len(lookupTargets))
	preferredCount, fallbackCount := 0, 0
	for _, target := range lookupTargets {
		if target.cdn {
			fallbackCount++
		} else {
			preferredCount++
		}
		go func(target lookupTarget) {
			exit, err := query(ctx, client, target.url)
			results <- lookupResult{exit: exit, err: err, cdn: target.cdn}
		}(target)
	}
	errs := make([]error, 0, len(lookupTargets))
	pendingPreferred, pendingFallback := preferredCount, fallbackCount
	var fallbackExit *Exit
	for pendingPreferred > 0 {
		outcome := <-results
		if outcome.cdn {
			pendingFallback--
			if outcome.err != nil {
				errs = append(errs, outcome.err)
			} else if fallbackExit == nil {
				exit := outcome.exit
				fallbackExit = &exit
			}
			continue
		}
		pendingPreferred--
		if outcome.err != nil {
			errs = append(errs, outcome.err)
			continue
		}
		return outcome.exit, nil
	}
	if fallbackExit != nil {
		return *fallbackExit, nil
	}
	for pendingFallback > 0 {
		outcome := <-results
		pendingFallback--
		if outcome.err != nil {
			errs = append(errs, outcome.err)
			continue
		}
		return outcome.exit, nil
	}
	return Exit{}, errors.Join(errs...)
}

// Environment 返回账户的语言与时区：已给出的项原样保留，未给出的项经 proxy 查询出口补齐
// 查询失败时未给出的项退回本机语言与时区，并同时返回查询错误
func Environment(ctx context.Context, proxy string, locale string, timezone string) (Exit, error) {
	if locale != "" && timezone != "" {
		return Exit{Locale: locale, Timezone: timezone}, nil
	}
	exit, err := Lookup(ctx, proxy)
	if err != nil {
		exit = Exit{Locale: localLocale(), Timezone: localTimezone()}
	}
	if locale != "" {
		exit.Locale = locale
	}
	if timezone != "" {
		exit.Timezone = timezone
	}
	return exit, err
}

func newClient(proxy string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		proxyURL, err := url.Parse(proxy)
		if err != nil {
			return nil, fmt.Errorf("解析出口代理: %w", err)
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	return &http.Client{Transport: transport}, nil
}

func query(ctx context.Context, client *http.Client, address string) (Exit, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return Exit{}, err
	}
	response, err := client.Do(request)
	if err != nil {
		return Exit{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return Exit{}, fmt.Errorf("%s: %w", address, err)
	}
	if response.StatusCode != http.StatusOK {
		return Exit{}, fmt.Errorf("%s 返回 HTTP %d", address, response.StatusCode)
	}
	exit, err := parse(body)
	if err != nil {
		return Exit{}, fmt.Errorf("%s: %w", address, err)
	}
	return exit, nil
}

func parse(body []byte) (Exit, error) {
	var value answer
	if err := json.Unmarshal(body, &value); err != nil {
		return Exit{}, fmt.Errorf("响应不是 JSON: %w", err)
	}
	address, err := netip.ParseAddr(strings.TrimSpace(value.IP))
	if err != nil {
		return Exit{}, fmt.Errorf("响应中的 IP 无效: %q", value.IP)
	}
	code := value.CountryCode
	if code == "" {
		code = value.Country
	}
	if code == "" {
		code = value.Location.CountryCode
	}
	country, locale, ok := resolveCountry(strings.TrimSpace(code))
	if !ok {
		return Exit{}, fmt.Errorf("响应中的国家代码无效: %q", code)
	}
	var zone string
	if err := json.Unmarshal(value.Timezone, &zone); err != nil {
		var object struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(value.Timezone, &object); err == nil {
			zone = object.ID
		}
	}
	if zone == "" {
		zone = value.Location.Timezone
	}
	if _, err := time.LoadLocation(zone); err != nil || zone == "" || zone == "Local" {
		return Exit{}, fmt.Errorf("响应中的时区无效: %q", zone)
	}
	return Exit{IP: address.Unmap().String(), Country: country, Timezone: zone, Locale: locale}, nil
}
