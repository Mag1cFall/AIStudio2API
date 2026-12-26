package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeTestEnv 在临时目录写入 .env 并返回路径
func writeTestEnv(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// readTestEnv 读取 .env 全文
func readTestEnv(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestSaveWritesOnlyChangedKeys 核对首次加载缺少 .env 时不创建文件，保存只写入与默认值不同的键，未写的键取当前默认值
func TestSaveWritesOnlyChangedKeys(t *testing.T) {
	missing := filepath.Join(t.TempDir(), ".env")
	fresh, err := Load(missing)
	if err != nil || fresh.WAABackend != WAABackendSpiderMonkey {
		t.Fatalf("fresh = %+v, err = %v", fresh, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("加载不存在的 .env 创建了文件: %v", err)
	}

	path := writeTestEnv(t, "")
	cfg := Default()
	cfg.RoutingStrategy = "fill-first"
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	if got := readTestEnv(t, path); got != "ROUTING_STRATEGY=fill-first\n" {
		t.Fatalf(".env = %q", got)
	}
	loaded, err := Load(path)
	if err != nil || loaded.RoutingStrategy != "fill-first" || loaded.WAABackend != WAABackendSpiderMonkey {
		t.Fatalf("loaded = %+v, err = %v", loaded, err)
	}
}

func TestNeonHedgeSettings(t *testing.T) {
	path := writeTestEnv(t, "FIRST_EVENT_HEDGE=auto\nFIRST_EVENT_HEDGE_MODELS=gemini-4-neon\n")
	cfg, err := Load(path)
	if err != nil || !cfg.NeonHedgeEnabled || cfg.NeonHedgeSeconds != 30 {
		t.Fatalf("default enabled=%v seconds=%d err=%v", cfg.NeonHedgeEnabled, cfg.NeonHedgeSeconds, err)
	}
	cfg.NeonHedgeEnabled = false
	for _, seconds := range []int{0, -1, 86401} {
		cfg.NeonHedgeSeconds = seconds
		if cfg.Save(path) == nil {
			t.Fatalf("accepted %d seconds", seconds)
		}
	}
	cfg.NeonHedgeSeconds = 47
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	saved, err := Load(path)
	if err != nil || saved.NeonHedgeEnabled || saved.NeonHedgeSeconds != 47 || saved.FirstEventHedge != "auto" || saved.FirstEventHedgeModels != "gemini-4-neon" {
		t.Fatal("Neon settings did not round trip")
	}
}

func TestRoutingStrategySaveAndReload(t *testing.T) {
	path := writeTestEnv(t, "")
	cfg := Default()
	if cfg.RoutingStrategy != RoutingRoundRobin {
		t.Fatalf("default strategy: %s", cfg.RoutingStrategy)
	}
	for _, strategy := range []string{RoutingNeonAdaptive, RoutingFillFirst, RoutingRoundRobin} {
		cfg.RoutingStrategy = strategy
		if err := cfg.Save(path); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(path)
		if err != nil || loaded.RoutingStrategy != strategy || loaded.FirstEventHedge != cfg.FirstEventHedge {
			t.Fatalf("saved %q, got %q, hedge=%q err=%v", strategy, loaded.RoutingStrategy, loaded.FirstEventHedge, err)
		}
	}
}

// TestLoadInvalidValueUsesDefault 核对取值无效的项按默认值加载并记录键与原值
func TestLoadInvalidValueUsesDefault(t *testing.T) {
	path := writeTestEnv(t, "ROUTING_STRATEGY=fill-first\nMEDIA_OUTPUT=file\nPER_ACCOUNT_CONCURRENCY=abc\nWARM_WORKER_LIMIT=30\nWAA_BACKEND=go\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MediaOutput != MediaOutputInline || cfg.PerAccountConcurrency != defaultAccountConcurrency ||
		cfg.WarmWorkerLimit != defaultWarmWorkerLimit || cfg.MaxActiveWorkers != defaultMaxActiveWorkers ||
		cfg.WAABackend != WAABackendSpiderMonkey || cfg.RoutingStrategy != "fill-first" {
		t.Fatalf("cfg = %+v", cfg)
	}
	var keys []string
	for _, item := range cfg.Invalid {
		keys = append(keys, item.Key+"="+item.Value)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"MEDIA_OUTPUT=file", "PER_ACCOUNT_CONCURRENCY=abc", "WAA_BACKEND=go", "WARM_WORKER_LIMIT=30"}) {
		t.Fatalf("invalid = %v", keys)
	}
}

// TestEnvironmentKeepsSavedFile 核对环境变量决定的项按环境变量生效，保存时保留 .env 中原有的值
func TestEnvironmentKeepsSavedFile(t *testing.T) {
	for _, key := range []string{"CAMOUFOX_PATH", "CAMOUFOX_VERSION"} {
		if orig, ok := os.LookupEnv(key); ok {
			_ = os.Unsetenv(key)
			t.Cleanup(func() { _ = os.Setenv(key, orig) })
		}
	}
	path := writeTestEnv(t, "ROUTING_STRATEGY=fill-first\n")
	t.Setenv("ROUTING_STRATEGY", "round-robin")
	saved, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.RoutingStrategy != "round-robin" || !slices.Equal(saved.Environment, []string{"ROUTING_STRATEGY"}) {
		t.Fatalf("saved = %+v", saved)
	}
	update := Default()
	update.RoutingStrategy = "fill-first"
	update.RequestBodyLog = true
	update = update.KeepEnvironment(saved)
	if update.RoutingStrategy != "round-robin" {
		t.Fatalf("update = %+v", update)
	}
	if err := update.Save(path); err != nil {
		t.Fatal(err)
	}
	if got := readTestEnv(t, path); got != "ROUTING_STRATEGY=fill-first\nREQUEST_BODY_LOG=true\n" {
		t.Fatalf(".env = %q", got)
	}
}

// TestAPIKeyAccounts 核对 API_KEY_ACCOUNTS 按最后一个冒号分出 key 与以竖线分隔的账户，跳过不在 PROXY_API_KEY 中的 key 而保留其余绑定，取值无效时按默认值加载且原因不含 key
func TestAPIKeyAccounts(t *testing.T) {
	accounts, err := ParseAPIKeyAccounts(" sk-a : a@example.com | b@example.com , sk:b:c@example.com", "sk-a, sk:b")
	if err != nil || len(accounts) != 2 || len(accounts["sk-a"]) != 2 || accounts["sk-a"][1] != "b@example.com" || accounts["sk:b"][0] != "c@example.com" {
		t.Fatalf("accounts=%v err=%v", accounts, err)
	}
	if accounts, err := ParseAPIKeyAccounts("sk-a:a@example.com,sk-gone:b@example.com", "sk-a"); err != nil || len(accounts) != 1 || accounts["sk-a"][0] != "a@example.com" {
		t.Fatalf("已删除 key 的绑定 accounts=%v err=%v", accounts, err)
	}
	for _, value := range []string{"sk-a", "sk-a:", "sk-a:a@example.com,sk-a:b@example.com"} {
		if _, err := ParseAPIKeyAccounts(value, "sk-a"); err == nil {
			t.Fatalf("%q accepted", value)
		}
	}
	cfg, err := Load(writeTestEnv(t, "PROXY_API_KEY=sk-secret\nAPI_KEY_ACCOUNTS=sk-secret:a@example.com,sk-gone:b@example.com\n"))
	if err != nil || cfg.APIKeyAccounts != "sk-secret:a@example.com,sk-gone:b@example.com" || len(cfg.Invalid) != 0 {
		t.Fatalf("含已删除 key 的绑定 value=%q invalid=%+v err=%v", cfg.APIKeyAccounts, cfg.Invalid, err)
	}
	cfg, err = Load(writeTestEnv(t, "PROXY_API_KEY=sk-secret\nAPI_KEY_ACCOUNTS=sk-secret:\n"))
	if err != nil || cfg.APIKeyAccounts != "" || len(cfg.Invalid) != 1 || cfg.Invalid[0].Key != "API_KEY_ACCOUNTS" || strings.Contains(cfg.Invalid[0].Reason, "sk-") {
		t.Fatalf("invalid=%+v err=%v", cfg.Invalid, err)
	}
}

// TestEnvInvalidSecretOmitsValue 核对取值无效的凭据配置项只记录键名与原因，不记录原值
func TestEnvInvalidSecretOmitsValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("PROXY=http://alice:s3cret@127.0.0.1:notaport\nMEDIA_OUTPUT=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, invalid := range cfg.Invalid {
		values[invalid.Key] = invalid.Value
	}
	if value, ok := values["PROXY"]; !ok || value != "" {
		t.Fatalf("PROXY 无效记录=%q 存在=%v", value, ok)
	}
	if values["MEDIA_OUTPUT"] != "file" {
		t.Fatalf("MEDIA_OUTPUT 无效记录=%q", values["MEDIA_OUTPUT"])
	}
}

// TestEnvKeepEnvironmentKeepsInvalid 核对保存设置时环境变量决定的无效项仍列在无效记录中
func TestEnvKeepEnvironmentKeepsInvalid(t *testing.T) {
	t.Setenv("MEDIA_OUTPUT", "file")
	path := filepath.Join(t.TempDir(), ".env")
	saved, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	kept := Default().KeepEnvironment(saved)
	if len(kept.Invalid) != 1 || kept.Invalid[0].Key != "MEDIA_OUTPUT" || kept.MediaOutput != MediaOutputInline {
		t.Fatalf("保存后无效记录=%v 媒体输出=%q", kept.Invalid, kept.MediaOutput)
	}
}

// TestCamoufoxAdvancedConfigLoadSaveAndInvalid 核对 Camoufox 有头模式与浏览器实例方式的默认省略、保存、规范化与无效值回退
func TestCamoufoxAdvancedConfigLoadSaveAndInvalid(t *testing.T) {
	path := writeTestEnv(t, "")
	cfg := Default()
	if cfg.CamoufoxHeaded || cfg.CamoufoxBrowserMode != CamoufoxBrowserModeIsolated {
		t.Fatalf("default = %+v", cfg)
	}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	if got := readTestEnv(t, path); got != "" {
		t.Fatalf("default save wrote %q", got)
	}

	cfg.WAABackend = WAABackendCamoufox
	cfg.CamoufoxHeaded = true
	cfg.CamoufoxBrowserMode = CamoufoxBrowserModeShared
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	got := readTestEnv(t, path)
	if !strings.Contains(got, "CAMOUFOX_HEADED=true\n") || !strings.Contains(got, "CAMOUFOX_BROWSER_MODE=shared\n") {
		t.Fatalf(".env = %q", got)
	}
	loaded, err := Load(path)
	if err != nil || !loaded.CamoufoxHeaded || loaded.CamoufoxBrowserMode != CamoufoxBrowserModeShared {
		t.Fatalf("loaded = %+v err = %v", loaded, err)
	}

	upperPath := writeTestEnv(t, "CAMOUFOX_HEADED= TRUE \nCAMOUFOX_BROWSER_MODE= Shared \n")
	upperCfg, err := Load(upperPath)
	if err != nil || !upperCfg.CamoufoxHeaded || upperCfg.CamoufoxBrowserMode != CamoufoxBrowserModeShared || len(upperCfg.Invalid) != 0 {
		t.Fatalf("upperCfg = %+v err = %v", upperCfg, err)
	}

	badPath := writeTestEnv(t, "CAMOUFOX_HEADED=maybe\nCAMOUFOX_BROWSER_MODE=pool\n")
	badCfg, err := Load(badPath)
	if err != nil {
		t.Fatal(err)
	}
	if badCfg.CamoufoxHeaded || badCfg.CamoufoxBrowserMode != CamoufoxBrowserModeIsolated {
		t.Fatalf("badCfg = %+v", badCfg)
	}
	var invalidKeys []string
	for _, item := range badCfg.Invalid {
		invalidKeys = append(invalidKeys, item.Key+"="+item.Value)
	}
	slices.Sort(invalidKeys)
	if !slices.Equal(invalidKeys, []string{"CAMOUFOX_BROWSER_MODE=pool", "CAMOUFOX_HEADED=maybe"}) {
		t.Fatalf("invalid = %v", invalidKeys)
	}
}

// TestExampleEnvMatchesDefaults 核对 .env.example 列出全部配置键，原样用作 .env 时没有无效项且各项等于默认值
func TestExampleEnvMatchesDefaults(t *testing.T) {
	path := filepath.Join("..", "..", ".env.example")
	content := "\n" + strings.ReplaceAll(readTestEnv(t, path), "\r\n", "\n")
	for _, field := range configFields {
		if !strings.Contains(content, "\n"+field.key+"=") && !strings.Contains(content, "\n# "+field.key+"=") {
			t.Errorf(".env.example 没有 %s", field.key)
		}
		t.Setenv(field.key, "")
		os.Unsetenv(field.key)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range cfg.Invalid {
		t.Errorf("%s=%s 无效: %s", invalid.Key, invalid.Value, invalid.Reason)
	}
	values, defaults := cfg.envValues(), Default().envValues()
	for _, field := range configFields {
		if values[field.key] != defaults[field.key] {
			t.Errorf("%s=%q，默认值为 %q", field.key, values[field.key], defaults[field.key])
		}
	}
}
