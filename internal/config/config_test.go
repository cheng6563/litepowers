package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathPrefersExeAndParent(t *testing.T) {
	tmp := t.TempDir()
	projectDir := filepath.Join(tmp, "litepowers")
	binDir := filepath.Join(projectDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootCfg := filepath.Join(projectDir, FileName)
	if err := os.WriteFile(rootCfg, []byte("[network]\nproxy = \"http://127.0.0.1:30808\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exePath := filepath.Join(binDir, "lpt.exe")

	got := ResolvePath("", exePath, tmp)
	if filepath.Clean(got) != filepath.Clean(rootCfg) {
		t.Fatalf("期望命中上级目录配置 %q，实际得到 %q", rootCfg, got)
	}

	binCfg := filepath.Join(binDir, FileName)
	if err := os.WriteFile(binCfg, []byte("[network]\nproxy = \"http://127.0.0.1:18080\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got = ResolvePath("", exePath, tmp)
	if filepath.Clean(got) != filepath.Clean(binCfg) {
		t.Fatalf("期望优先命中同目录配置 %q，实际得到 %q", binCfg, got)
	}
}

func TestLoadFromAndSanitize(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, FileName)
	body := `
[network]
proxy = "http://127.0.0.1:30808"
timeout_sec = 45

[tavily]
keys = ["tvly-dev-abcdef1234567890"]

[mem]
scan_interval_sec = 90
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LPT_CONFIG", "")
	t.Setenv("LPT_PROXY", "")
	t.Setenv("TAVILY_API_KEYS", "")
	t.Setenv("TAVILY_API_KEY", "")

	cfg, err := LoadFrom("", filepath.Join(tmp, "lpt.exe"), tmp)
	if err != nil {
		t.Fatalf("加载配置失败：%v", err)
	}
	if !cfg.Loaded || cfg.Network.Proxy != "http://127.0.0.1:30808" || cfg.Network.TimeoutSec != 45 {
		t.Fatalf("网络配置不符：%+v", cfg.Network)
	}
	if len(cfg.Tavily.Keys) != 1 || cfg.Tavily.Keys[0] != "tvly-dev-abcdef1234567890" {
		t.Fatalf("Tavily keys 不符：%+v", cfg.Tavily.Keys)
	}
	sanitized := cfg.Sanitized()
	if sanitized.Tavily.Keys[0] == cfg.Tavily.Keys[0] || sanitized.Tavily.Keys[0] != "tvly-dev***7890" {
		t.Fatalf("脱敏结果异常：%q", sanitized.Tavily.Keys[0])
	}
}

func TestLoadRejectsUnknownField(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, FileName)
	if err := os.WriteFile(cfgPath, []byte("[network]\nproxi = \"http://127.0.0.1:30808\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFrom(cfgPath, "", tmp); err == nil {
		t.Fatal("预期未知字段报错，但未报错")
	}
}

func TestStripWindowsVerbatimPrefix(t *testing.T) {
	if got := stripWindowsVerbatimPrefix(`\\?\C:\foo\bar`); got != `C:\foo\bar` {
		t.Fatalf("意外结果：%q", got)
	}
	if got := stripWindowsVerbatimPrefix(`\\?\UNC\srv\share\a`); got != `\\srv\share\a` {
		t.Fatalf("意外 UNC 结果：%q", got)
	}
}

func TestEnvConfigErrorsAndOverrides(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "missing.toml")
	t.Setenv("LPT_CONFIG", missing)
	if _, err := LoadFrom("", "", tmp); err == nil {
		t.Fatal("LPT_CONFIG 指向不存在文件时应明确报错")
	}

	cfgPath := filepath.Join(tmp, FileName)
	body := "[network]\nproxy = \"http://127.0.0.1:30808\"\n[tavily]\nkeys = [\"tvly-old-key-1111\"]\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LPT_CONFIG", cfgPath)
	t.Setenv("LPT_PROXY", "direct")
	t.Setenv("TAVILY_API_KEYS", "")
	t.Setenv("TAVILY_API_KEY", "tvly-override-key-2222")

	cfg, err := LoadFrom("", "", tmp)
	if err != nil {
		t.Fatalf("加载配置失败：%v", err)
	}
	if !cfg.Network.Direct || cfg.Network.Proxy != "" {
		t.Fatalf("LPT_PROXY=direct 应启用直连模式：%+v", cfg.Network)
	}
	if len(cfg.Tavily.Keys) != 1 || cfg.Tavily.Keys[0] != "tvly-override-key-2222" {
		t.Fatalf("TAVILY_API_KEY 应覆盖配置中的 keys：%+v", cfg.Tavily.Keys)
	}
}

func TestPromptLocalDirConfigAndEnvOverride(t *testing.T) {
	tmp := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("获取主目录失败：%v", err)
	}

	cfgPath := filepath.Join(tmp, FileName)
	body := "[prompt]\nlocal_dir = \"~/custom-lpt-prompts\"\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LPT_CONFIG", "")
	t.Setenv("LPT_PROMPT_LOCAL_DIR", "")

	cfg, err := LoadFrom(cfgPath, "", tmp)
	if err != nil {
		t.Fatalf("加载配置失败：%v", err)
	}
	wantFromFile := normalizeSlash(filepath.Join(home, "custom-lpt-prompts"))
	if cfg.Prompt.LocalDir != wantFromFile {
		t.Fatalf("期望展开 ~ 为 %q，实际=%q", wantFromFile, cfg.Prompt.LocalDir)
	}

	t.Setenv("LPT_PROMPT_LOCAL_DIR", "~/env-lpt-prompts")
	cfg2, err := LoadFrom(cfgPath, "", tmp)
	if err != nil {
		t.Fatalf("加载环境变量覆盖配置失败：%v", err)
	}
	wantFromEnv := normalizeSlash(filepath.Join(home, "env-lpt-prompts"))
	if cfg2.Prompt.LocalDir != wantFromEnv {
		t.Fatalf("期望 LPT_PROMPT_LOCAL_DIR 覆盖为 %q，实际=%q", wantFromEnv, cfg2.Prompt.LocalDir)
	}
}
