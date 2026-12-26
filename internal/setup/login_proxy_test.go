package setup

import (
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

func TestLoginProxyWithRemotePrefix(t *testing.T) {
	const origin = "https://example.com/studio"
	const system = "http://system.invalid:8080"
	options, err := parseSetupFlags([]string{"--login", "--remote", origin + "/"}, config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	options.applyLoginProxy(func() string { return system })
	if options.remote != origin || options.egress != system || setupAccountConfig("test", options).Proxy != "" {
		t.Fatal("remote login must keep the instance prefix and use the system proxy only locally")
	}
}

func TestLoginProxySelection(t *testing.T) {
	const fixed = "socks5://fixed.invalid:1080"
	const first = "http://first.invalid:8080"
	const pool = first + ",http://second.invalid:8080"
	const system = "http://system.invalid:8080"
	for _, tc := range []struct {
		name                          string
		args                          []string
		global, fallback, want, saved string
		lookup                        bool
	}{
		{"fixed", []string{"--login", "--proxy", fixed}, pool, system, fixed, fixed, false},
		{"pool", []string{"--login"}, pool, system, first, "", false},
		{"system", []string{"--login"}, "", system, system, "", true},
		{"direct", []string{"--login"}, "", "", "", "", true},
		{"other imports", nil, "", system, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options, err := parseSetupFlags(tc.args, config.Config{AuthStates: t.TempDir(), Proxy: tc.global})
			if err != nil {
				t.Fatal(err)
			}
			called := false
			options.applyLoginProxy(func() string { called = true; return tc.fallback })
			if called != tc.lookup || options.egress != tc.want || setupAccountConfig("test", options).Proxy != tc.saved {
				t.Fatal("unexpected system lookup, login egress or persisted proxy")
			}
		})
	}
}
