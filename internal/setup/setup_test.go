package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
)

type fakeFileInfo struct {
	name string
	dir  bool
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 1024 }
func (f fakeFileInfo) Mode() os.FileMode  { return 0o755 }
func (f fakeFileInfo) ModTime() time.Time { return time.Now() }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

type cmdCall struct {
	name string
	args []string
	env  []string
}

func TestProxyFormatting(t *testing.T) {
	gotInstall, err := FormatInstallProxy("127.0.0.1:30808")
	if err != nil || gotInstall != "http://127.0.0.1:30808" {
		t.Fatalf("FormatInstallProxy 无协议头失败: got=%q err=%v", gotInstall, err)
	}
	gotScoop, err := FormatScoopConfigProxy("http://127.0.0.1:30808")
	if err != nil || gotScoop != "127.0.0.1:30808" {
		t.Fatalf("FormatScoopConfigProxy 失败: got=%q err=%v", gotScoop, err)
	}
	gotAuth, err := FormatScoopConfigProxy("http://u%401:p%3Aa%40s@proxy.local:8080")
	if err != nil || gotAuth != `u\@1:p\:a\@s@proxy.local:8080` {
		t.Fatalf("FormatScoopConfigProxy 凭据转义失败: got=%q err=%v", gotAuth, err)
	}
	gotDirect, err := FormatScoopConfigProxy("direct")
	if err != nil || gotDirect != "none" {
		t.Fatalf("FormatScoopConfigProxy direct 失败: got=%q err=%v", gotDirect, err)
	}
	if _, err := FormatInstallProxy("socks5://127.0.0.1:1080"); err == nil {
		t.Fatalf("预期拒绝 socks5 代理，但未报错")
	}
	if masked := maskProxyURL("http://alice:secret@127.0.0.1:30808"); masked != "http://alice:***@127.0.0.1:30808" {
		t.Fatalf("代理密码脱敏不符合预期: %q", masked)
	}
}

func TestRunNonWindowsSkipped(t *testing.T) {
	deps := envDeps{goos: "linux"}
	res, err := runWithDeps(context.Background(), &config.Config{}, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("非 Windows 不应报错: %v", err)
	}
	if res.ScoopStatus != "skipped" || res.ProxyStatus != "skipped" {
		t.Fatalf("期望 scoop/proxy 均为 skipped，实际 scoop=%q proxy=%q", res.ScoopStatus, res.ProxyStatus)
	}
}

func TestDryRunFiltersWindowsAppsPythonAliasAndDetectsProxySync(t *testing.T) {
	home := t.TempDir()
	winApps := filepath.Join(home, "AppData", "Local", "Microsoft", "WindowsApps")
	shims := filepath.Join(home, "scoop", "shims")
	existing := map[string]bool{
		strings.ToLower(filepath.Join(shims, "scoop.cmd")):     true,
		strings.ToLower(filepath.Join(shims, "rg.exe")):        true,
		strings.ToLower(filepath.Join(winApps, "python3.exe")): true,
	}

	var calls []cmdCall
	deps := envDeps{
		goos:    "windows",
		homeDir: func() (string, error) { return home, nil },
		getenv: func(k string) string {
			if k == "PATH" {
				return winApps + ";" + shims
			}
			return ""
		},
		environ: func() []string { return []string{"PATH=" + winApps + ";" + shims} },
		tempDir: t.TempDir,
		isAdmin: func() bool { return false },
		stat: func(p string) (os.FileInfo, error) {
			if existing[strings.ToLower(p)] {
				return fakeFileInfo{name: filepath.Base(p)}, nil
			}
			return nil, os.ErrNotExist
		},
		readFile: func(string) ([]byte, error) { return []byte(`{"last_update":"2026-12-09"}`), nil },
		runCmd: func(_ context.Context, name string, args []string, env []string) (string, error) {
			calls = append(calls, cmdCall{name: name, args: args, env: env})
			if strings.Contains(strings.ToLower(name), "windowsapps") {
				return "Python was not found", errors.New("exit status 9009")
			}
			return "", nil
		},
		downloadScript: func(context.Context, string, config.NetworkConfig) ([]byte, error) {
			t.Fatalf("dry-run 不应下载脚本")
			return nil, nil
		},
	}

	cfg := &config.Config{Network: config.NetworkConfig{Proxy: "http://127.0.0.1:30808"}}
	res, err := runWithDeps(context.Background(), cfg, Options{DryRun: true}, nil, deps)
	if err != nil {
		t.Fatalf("dry-run 失败: %v", err)
	}
	if res.ScoopStatus != "present" || res.ProxyStatus != "planned" {
		t.Fatalf("期望 scoop=present proxy=planned，实际 scoop=%q proxy=%q", res.ScoopStatus, res.ProxyStatus)
	}
	if strings.Join(res.Missing, ",") != "fd,jq,python" {
		t.Fatalf("期望 missing=fd,jq,python，实际=%v", res.Missing)
	}
	if len(calls) != 1 || !strings.Contains(strings.ToLower(calls[0].name), "windowsapps") {
		t.Fatalf("dry-run 仅应验证 WindowsApps 占位符，实际调用=%+v", calls)
	}
}

func TestInstallPersistsProxyAndInstallsMissingPackages(t *testing.T) {
	home := t.TempDir()
	shims := filepath.Join(home, "scoop", "shims")
	existing := map[string]bool{
		strings.ToLower(filepath.Join(shims, "scoop.cmd")): true,
		strings.ToLower(filepath.Join(shims, "rg.exe")):    true,
	}

	var cmds []string
	deps := envDeps{
		goos:    "windows",
		homeDir: func() (string, error) { return home, nil },
		getenv: func(k string) string {
			if k == "PATH" {
				return shims
			}
			return ""
		},
		environ: func() []string { return []string{"PATH=" + shims} },
		tempDir: t.TempDir,
		isAdmin: func() bool { return false },
		stat: func(p string) (os.FileInfo, error) {
			if existing[strings.ToLower(p)] {
				return fakeFileInfo{name: filepath.Base(p)}, nil
			}
			return nil, os.ErrNotExist
		},
		readFile: func(string) ([]byte, error) { return []byte(`{"last_update":"2026-12-09"}`), nil },
		runCmd: func(_ context.Context, name string, args []string, _ []string) (string, error) {
			line := name + " " + strings.Join(args, " ")
			cmds = append(cmds, line)
			if strings.Contains(line, " install ") {
				existing[strings.ToLower(filepath.Join(shims, "fd.exe"))] = true
				existing[strings.ToLower(filepath.Join(shims, "jq.exe"))] = true
				existing[strings.ToLower(filepath.Join(shims, "python3.exe"))] = true
			}
			return "ok", nil
		},
		downloadScript: func(context.Context, string, config.NetworkConfig) ([]byte, error) {
			t.Fatalf("Scoop 已存在不应下载安装脚本")
			return nil, nil
		},
	}

	cfg := &config.Config{Network: config.NetworkConfig{Proxy: "http://127.0.0.1:30808"}}
	res, err := runWithDeps(context.Background(), cfg, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("安装失败: %v", err)
	}
	if res.ProxyStatus != "updated" {
		t.Fatalf("期望 ProxyStatus=updated，实际=%q", res.ProxyStatus)
	}
	if len(cmds) != 2 {
		t.Fatalf("期望 2 条 Scoop 命令（持久化设代理、安装），实际=%v", cmds)
	}
	if !strings.HasSuffix(cmds[0], "config proxy 127.0.0.1:30808") {
		t.Fatalf("第 1 条命令应持久化写入代理，实际=%q", cmds[0])
	}
	if !strings.HasSuffix(cmds[1], "install fd jq python") {
		t.Fatalf("第 2 条命令应批量安装缺失包，实际=%q", cmds[1])
	}
}

func TestSyncProxyOnlyWhenToolsAlreadyPresentAndIdempotentWhenMatched(t *testing.T) {
	home := t.TempDir()
	shims := filepath.Join(home, "scoop", "shims")
	existing := map[string]bool{
		strings.ToLower(filepath.Join(shims, "scoop.cmd")):   true,
		strings.ToLower(filepath.Join(shims, "rg.exe")):      true,
		strings.ToLower(filepath.Join(shims, "fd.exe")):      true,
		strings.ToLower(filepath.Join(shims, "jq.exe")):      true,
		strings.ToLower(filepath.Join(shims, "python3.exe")): true,
	}

	configContent := []byte(`{"last_update":"2026-12-09"}`)
	var cmds []string
	deps := envDeps{
		goos:    "windows",
		homeDir: func() (string, error) { return home, nil },
		getenv: func(k string) string {
			if k == "PATH" {
				return shims
			}
			return ""
		},
		environ: func() []string { return []string{"PATH=" + shims} },
		tempDir: t.TempDir,
		isAdmin: func() bool { return false },
		stat: func(p string) (os.FileInfo, error) {
			if existing[strings.ToLower(p)] {
				return fakeFileInfo{name: filepath.Base(p)}, nil
			}
			return nil, os.ErrNotExist
		},
		readFile: func(string) ([]byte, error) { return configContent, nil },
		runCmd: func(_ context.Context, name string, args []string, _ []string) (string, error) {
			line := name + " " + strings.Join(args, " ")
			cmds = append(cmds, line)
			if strings.HasSuffix(line, "config proxy 127.0.0.1:30808") {
				configContent = []byte(`{"proxy":"127.0.0.1:30808"}`)
			}
			return "ok", nil
		},
		downloadScript: func(context.Context, string, config.NetworkConfig) ([]byte, error) { return nil, nil },
	}

	cfg := &config.Config{Network: config.NetworkConfig{Proxy: "http://127.0.0.1:30808"}}
	// 首次运行：工具全在但代理未配，持久化写入代理
	res1, err := runWithDeps(context.Background(), cfg, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("首次同步代理失败: %v", err)
	}
	if res1.ProxyStatus != "updated" || len(cmds) != 1 || !strings.HasSuffix(cmds[0], "config proxy 127.0.0.1:30808") {
		t.Fatalf("首次应仅写入 proxy，实际 status=%q cmds=%v", res1.ProxyStatus, cmds)
	}

	// 第二次运行：工具与代理均已一致，零命令幂等
	cmds = nil
	res2, err := runWithDeps(context.Background(), cfg, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("幂等复跑失败: %v", err)
	}
	if res2.ProxyStatus != "present" || len(cmds) != 0 {
		t.Fatalf("第二次应完全幂等，实际 status=%q cmds=%v", res2.ProxyStatus, cmds)
	}
}

func TestBootstrapScoopWithAdminAndProxyThenInstall(t *testing.T) {
	home := t.TempDir()
	shims := filepath.Join(home, "scoop", "shims")
	pwshDir := filepath.Join(home, "pwsh")
	existing := map[string]bool{
		strings.ToLower(filepath.Join(pwshDir, "pwsh.exe")): true,
	}

	var downloadedURL string
	var downloadedProxy string
	var cmds []string
	var configContent []byte

	deps := envDeps{
		goos:    "windows",
		homeDir: func() (string, error) { return home, nil },
		getenv: func(k string) string {
			if k == "PATH" {
				return pwshDir
			}
			return ""
		},
		environ: func() []string { return []string{"PATH=" + pwshDir} },
		tempDir: t.TempDir,
		isAdmin: func() bool { return true },
		stat: func(p string) (os.FileInfo, error) {
			if existing[strings.ToLower(p)] {
				return fakeFileInfo{name: filepath.Base(p)}, nil
			}
			return nil, os.ErrNotExist
		},
		readFile: func(string) ([]byte, error) {
			if len(configContent) == 0 {
				return nil, os.ErrNotExist
			}
			return configContent, nil
		},
		downloadScript: func(_ context.Context, u string, netCfg config.NetworkConfig) ([]byte, error) {
			downloadedURL = u
			downloadedProxy = netCfg.Proxy
			return []byte("Write-Output 'scoop installer'"), nil
		},
		runCmd: func(_ context.Context, name string, args []string, _ []string) (string, error) {
			line := name + " " + strings.Join(args, " ")
			cmds = append(cmds, line)
			if strings.HasSuffix(strings.ToLower(name), "pwsh.exe") {
				existing[strings.ToLower(filepath.Join(shims, "scoop.cmd"))] = true
				return "Scoop was installed successfully!", nil
			}
			if strings.Contains(line, " install ") {
				existing[strings.ToLower(filepath.Join(shims, "rg.exe"))] = true
			}
			return "ok", nil
		},
	}

	cfg := &config.Config{Network: config.NetworkConfig{Proxy: "http://127.0.0.1:30808"}}
	res, err := runWithDeps(context.Background(), cfg, Options{Packages: []string{"ripgrep"}}, nil, deps)
	if err != nil {
		t.Fatalf("完整引导安装失败: %v", err)
	}
	if downloadedURL != DefaultScoopInstallURL || downloadedProxy != "http://127.0.0.1:30808" {
		t.Fatalf("下载脚本参数不符: url=%q proxy=%q", downloadedURL, downloadedProxy)
	}
	if res.ScoopStatus != "installed" || res.ProxyStatus != "updated" {
		t.Fatalf("状态不符: scoop=%q proxy=%q", res.ScoopStatus, res.ProxyStatus)
	}
	if len(cmds) != 3 {
		t.Fatalf("期望 3 条命令（install.ps1、scoop config proxy、scoop install），实际=%v", cmds)
	}
	if !strings.Contains(cmds[0], "-Proxy http://127.0.0.1:30808") || !strings.Contains(cmds[0], "-RunAsAdmin") {
		t.Fatalf("install.ps1 应携带 -Proxy 与 -RunAsAdmin，实际=%q", cmds[0])
	}
	if !strings.HasSuffix(cmds[1], "config proxy 127.0.0.1:30808") {
		t.Fatalf("第 2 条命令应持久化设置代理，实际=%q", cmds[1])
	}
	if !strings.HasSuffix(cmds[2], "install ripgrep") {
		t.Fatalf("第 3 条命令应安装 ripgrep，实际=%q", cmds[2])
	}
}
