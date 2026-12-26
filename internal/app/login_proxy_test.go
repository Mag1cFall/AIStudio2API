package app

import (
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func TestLoginProxyBinding(t *testing.T) {
	const first = "http://first.invalid:8080"
	const second = "http://second.invalid:8080"
	const fixed = "socks5://fixed.invalid:1080"
	dir := t.TempDir()
	admin := &runtimeAdmin{globalProxy: first}
	account := &aistudio.Account{}
	if admin.loginRequest(account, dir).Proxy != first {
		t.Fatal("expected default egress")
	}
	pool := aistudio.NewAccountPool(nil, 1)
	admin.proxies = aistudio.NewProxyPool(pool, []string{first, second})
	login := admin.effectiveProxy("")
	admin.proxies = aistudio.NewProxyPool(pool, []string{second, first})
	admin.bindNewAccountProxy(account, login)
	admin.globalProxy = second
	if login != first || account.Config.Proxy != "" || admin.loginRequest(account, dir).Proxy != first {
		t.Fatal("login pool binding should survive a different default")
	}
	admin.proxies = aistudio.NewProxyPool(pool, []string{second})
	replacement := &aistudio.Account{}
	admin.bindNewAccountProxy(replacement, login)
	if replacement.PoolProxy("") != second {
		t.Fatal("removed proxy should be replaced")
	}
	account.Config.Proxy = fixed
	if admin.effectiveProxy(fixed) != fixed || admin.loginRequest(account, dir).Proxy != fixed {
		t.Fatal("fixed proxy should take precedence")
	}
	// 登录过程中系统代理关闭，保存账户时应跟随当前的直连设置。
	if _, err := admin.proxies.SetProxies(second, nil); err != nil {
		t.Fatal(err)
	}
	admin.setProxyState("", "", true)
	direct := &aistudio.Account{}
	admin.bindNewAccountProxy(direct, second)
	if admin.loginRequest(direct, dir).Proxy != "" || direct.Config.Proxy != "" {
		t.Fatal("disabled system proxy must not be rebound on login")
	}
	admin = &runtimeAdmin{}
	if admin.loginRequest(&aistudio.Account{}, dir).Proxy != "" || admin.effectiveProxy("") != "" {
		t.Fatal("empty default should stay direct")
	}
}
