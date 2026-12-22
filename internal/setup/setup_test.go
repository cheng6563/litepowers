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
	gotOff, err := FormatScoopConfigProxy("off")
	if err != nil || gotOff != "none" {
		t.Fatalf("FormatScoopConfigProxy off 失败: got=%q err=%v", gotOff, err)
	}
	if _, err := FormatInstallProxy("socks5://127.0.0.1:1080"); err == nil {
		t.Fatalf("预期拒绝 socks5 代理，但未报错")
	}
	if masked := maskProxyURL("http://alice:secret@127.0.0.1:30808"); masked != "http://alice:***@127.0.0.1:30808" {
		t.Fatalf("代理密码脱敏不符合预期: %q", masked)
	}
}

func TestRunNonWindowsExportsSkillsAndReturnsGuide(t *testing.T) {
	home := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	deps := envDeps{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		exePath: func() (string, error) { return "/usr/local/bin/lpt", nil },
		getwd:   func() (string, error) { return home, nil },
	}
	cfg := &config.Config{Mem: config.MemConfig{CacheDir: cacheDir}}
	res, err := runWithDeps(context.Background(), cfg, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("非 Windows 不应报错: %v", err)
	}
	if res.ScoopStatus != "skipped" || res.ProxyStatus != "skipped" {
		t.Fatalf("期望 scoop/proxy 均为 skipped，实际 scoop=%q proxy=%q", res.ScoopStatus, res.ProxyStatus)
	}
	if res.SkillsStatus != "exported" || len(res.Skills) != 5 {
		t.Fatalf("期望导出 5 个技能，实际 status=%q skills=%v", res.SkillsStatus, res.Skills)
	}
	// 确认导出目录包含 SKILL.md、包含 scripts/__init__.py，且未导出 __pycache__ 或 tests。
	if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "lp-skill-creation-and-maintenance", "scripts", "__init__.py")); err != nil {
		t.Fatalf("缺少 scripts/__init__.py: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "lp-skill-creation-and-maintenance", "tests")); !os.IsNotExist(err) {
		t.Fatalf("不应导出 tests 目录")
	}
	// 确认不会写入 ~/.agents/AGENTS.md，而是导出到 lpt 专用缓存目录。
	if _, err := os.Stat(filepath.Join(home, ".agents", "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("不应自动写入 ~/.agents/AGENTS.md 以防重复加载")
	}
	if res.PromptSource != "exported" || !strings.HasPrefix(res.PromptPath, cacheDir) {
		t.Fatalf("脱离仓库时主提示词应导出到 cacheDir，实际 source=%q path=%q", res.PromptSource, res.PromptPath)
	}
	// 确认非 Windows 指引明确标注 Windows PowerShell 适用范围，不误导 Linux/macOS。
	if len(res.Guide) < 3 || !strings.Contains(strings.Join(res.Guide, "\n"), "Linux/macOS") {
		t.Fatalf("非 Windows 接入指引应标明平台适用范围: %v", res.Guide)
	}

	// 回归 B1：非 Windows 传入非法 --proxy 必须在任何写盘之前报错。
	freshHome := t.TempDir()
	badDeps := envDeps{
		goos:    "linux",
		homeDir: func() (string, error) { return freshHome, nil },
		exePath: func() (string, error) { return "/usr/local/bin/lpt", nil },
		getwd:   func() (string, error) { return freshHome, nil },
	}
	if _, err := runWithDeps(context.Background(), cfg, Options{Proxy: "socks5://127.0.0.1:1080"}, nil, badDeps); err == nil {
		t.Fatalf("非 Windows 传入非法 --proxy 应报错")
	}
	if _, err := os.Stat(filepath.Join(freshHome, ".agents", "skills")); !os.IsNotExist(err) {
		t.Fatalf("参数校验失败时不应提前写入 ~/.agents/skills")
	}

	// 复跑应为幂等 present
	res2, err := runWithDeps(context.Background(), cfg, Options{}, nil, deps)
	if err != nil || res2.SkillsStatus != "present" {
		t.Fatalf("复跑期望 skills_status=present，实际 status=%q err=%v", res2.SkillsStatus, err)
	}
}

func TestManagedNestedSkillsSkipsWritingAndRepoPromptUsedDirectly(t *testing.T) {
	home := t.TempDir()
	skillsDir := filepath.Join(home, ".agents", "skills")
	// 回归 M3：即使嵌套包只有改名前的 delegation，也应判定 managed，避免重复导出。
	p := filepath.Join(skillsDir, "litepowers", "skills", "delegation", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("managed"), 0o644); err != nil {
		t.Fatal(err)
	}

	repoDir := t.TempDir()
	repoPrompt := filepath.Join(repoDir, "prompts", "AGENTS.powershell.md")
	if err := os.MkdirAll(filepath.Dir(repoPrompt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repoPrompt, []byte("# prompt"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 仓库标识文件 go.mod
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	deps := envDeps{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		exePath: func() (string, error) { return filepath.Join(repoDir, "bin", "lpt"), nil },
		getwd:   func() (string, error) { return home, nil },
	}
	res, err := runWithDeps(context.Background(), &config.Config{}, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("运行失败: %v", err)
	}
	if res.SkillsStatus != "managed" {
		t.Fatalf("期望 skills_status=managed，实际=%q", res.SkillsStatus)
	}
	if guide := strings.Join(res.Guide, "\n"); !strings.Contains(guide, "托管") || strings.Contains(guide, "已就绪") {
		t.Fatalf("托管包应提示核对实际技能，不能把内嵌清单当作安装结果: %s", guide)
	}
	if _, err := os.Stat(filepath.Join(skillsDir, "lp-subagent-delegation-and-review")); !os.IsNotExist(err) {
		t.Fatalf("托管嵌套包模式下不应往顶层写入重复技能目录")
	}
	if res.PromptSource != "repo" || res.PromptPath != repoPrompt {
		t.Fatalf("仓库内应直接指向仓库主提示词，实际 source=%q path=%q", res.PromptSource, res.PromptPath)
	}
}

func TestCacheDirWithExportedPromptIsNotMistakenForRepo(t *testing.T) {
	// 回归 M4：单二进制放在缓存导出目录运行时，旧版导出的 prompts/AGENTS.powershell.md 不应被误判为源码仓。
	home := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "lpt-cache")
	oldPrompt := filepath.Join(cacheDir, "prompts", "AGENTS.powershell.md")
	if err := os.MkdirAll(filepath.Dir(oldPrompt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPrompt, []byte("outdated prompt"), 0o644); err != nil {
		t.Fatal(err)
	}

	deps := envDeps{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		exePath: func() (string, error) { return filepath.Join(cacheDir, "lpt"), nil },
		getwd:   func() (string, error) { return cacheDir, nil },
	}
	cfg := &config.Config{Mem: config.MemConfig{CacheDir: cacheDir}}
	res, err := runWithDeps(context.Background(), cfg, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("运行失败: %v", err)
	}
	if res.PromptSource != "exported" {
		t.Fatalf("无仓库标识文件时不应判为 repo，实际 source=%q", res.PromptSource)
	}
	updated, err := os.ReadFile(oldPrompt)
	if err != nil || string(updated) == "outdated prompt" {
		t.Fatalf("旧版缓存主提示词应被最新内嵌内容覆盖更新")
	}
}

func TestManagedNestedSkillsBeforePrefix(t *testing.T) {
	skillsDir := t.TempDir()
	old := filepath.Join(skillsDir, "litepowers", "skills", "git-worktrees")
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "SKILL.md"), []byte("managed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !hasManagedNestedSkills(skillsDir, []string{"lp-git-worktrees"}) {
		t.Fatal("缺少 lp- 前缀的旧版嵌套技能仍应由外部托管")
	}
}

func TestIsLinkedSkillDirOnlyChecksLeafDirectory(t *testing.T) {
	// 回归 M1：祖先目录为软链时，其下普通技能子目录应可被更新；仅当技能目录自身是软链时才跳过。
	base := t.TempDir()
	realParent := filepath.Join(base, "real-parent")
	realSkill := filepath.Join(realParent, "lp-subagent-delegation-and-review")
	if err := os.MkdirAll(realSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	linkParent := filepath.Join(base, "link-parent")
	if err := os.Symlink(realParent, linkParent); err != nil {
		t.Skipf("当前环境无符号链接权限，跳过 M1 实链测试: %v", err)
	}
	if isLinkedSkillDir(filepath.Join(linkParent, "lp-subagent-delegation-and-review")) {
		t.Fatalf("祖先目录是软链时，普通子目录不应被误判为外部链接")
	}

	otherDir := filepath.Join(base, "external-skill")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkedLeaf := filepath.Join(realParent, "linked-leaf")
	if err := os.Symlink(otherDir, linkedLeaf); err != nil {
		t.Skipf("当前环境无符号链接权限: %v", err)
	}
	if !isLinkedSkillDir(linkedLeaf) {
		t.Fatalf("技能子目录自身为软链时应返回 true")
	}
}

func TestScoopPrefersPS1OverCmdToAvoidCmdMetacharacters(t *testing.T) {
	// 回归 M2：shims 下同时存在 scoop.cmd 与 scoop.ps1 时优先用 PowerShell 直接调用 scoop.ps1，绕开 cmd.exe。
	home := t.TempDir()
	shims := filepath.Join(home, "scoop", "shims")
	pwshDir := filepath.Join(home, "pwsh")
	existing := map[string]bool{
		strings.ToLower(filepath.Join(shims, "scoop.cmd")):   true,
		strings.ToLower(filepath.Join(shims, "scoop.ps1")):   true,
		strings.ToLower(filepath.Join(pwshDir, "pwsh.exe")):  true,
		strings.ToLower(filepath.Join(shims, "rg.exe")):      true,
		strings.ToLower(filepath.Join(shims, "fd.exe")):      true,
		strings.ToLower(filepath.Join(shims, "jq.exe")):      true,
		strings.ToLower(filepath.Join(shims, "python3.exe")): true,
	}

	var calls []cmdCall
	deps := envDeps{
		goos:    "windows",
		homeDir: func() (string, error) { return home, nil },
		getenv: func(k string) string {
			if k == "PATH" {
				return shims + ";" + pwshDir
			}
			return ""
		},
		environ:  func() []string { return []string{"PATH=" + shims + ";" + pwshDir} },
		tempDir:  t.TempDir,
		isAdmin:  func() bool { return false },
		readFile: func(string) ([]byte, error) { return []byte(`{}`), nil },
		stat: func(p string) (os.FileInfo, error) {
			if existing[strings.ToLower(p)] {
				return fakeFileInfo{name: filepath.Base(p)}, nil
			}
			return nil, os.ErrNotExist
		},
		runCmd: func(_ context.Context, name string, args []string, env []string) (string, error) {
			calls = append(calls, cmdCall{name: name, args: args, env: env})
			return "ok", nil
		},
	}

	cfg := &config.Config{Network: config.NetworkConfig{Proxy: "http://user:a%26b@127.0.0.1:30808"}}
	res, err := runWithDeps(context.Background(), cfg, Options{SkipAssets: true}, nil, deps)
	if err != nil {
		t.Fatalf("运行失败: %v", err)
	}
	if !strings.HasSuffix(strings.ToLower(res.ScoopPath), "scoop.ps1") {
		t.Fatalf("应优先选中 scoop.ps1，实际=%q", res.ScoopPath)
	}
	if len(calls) != 1 || !strings.HasSuffix(strings.ToLower(calls[0].name), "pwsh.exe") {
		t.Fatalf("应通过 pwsh.exe 参数数组调用而非 cmd.exe，实际=%+v", calls)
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
	res, err := runWithDeps(context.Background(), cfg, Options{DryRun: true, SkipAssets: true}, nil, deps)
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
	res, err := runWithDeps(context.Background(), cfg, Options{SkipAssets: true}, nil, deps)
	if err != nil {
		t.Fatalf("安装失败: %v", err)
	}
	if res.ProxyStatus != "updated" {
		t.Fatalf("期望 ProxyStatus=updated，实际=%q", res.ProxyStatus)
	}
	if strings.Join(res.Installed, ",") != "fd,jq,python" || len(res.Missing) != 0 {
		t.Fatalf("期望 Installed=fd,jq,python 且 Missing 为空，实际 installed=%v missing=%v", res.Installed, res.Missing)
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
	res1, err := runWithDeps(context.Background(), cfg, Options{SkipAssets: true}, nil, deps)
	if err != nil {
		t.Fatalf("首次同步代理失败: %v", err)
	}
	if res1.ProxyStatus != "updated" || len(cmds) != 1 || !strings.HasSuffix(cmds[0], "config proxy 127.0.0.1:30808") {
		t.Fatalf("首次应仅写入 proxy，实际 status=%q cmds=%v", res1.ProxyStatus, cmds)
	}

	// 第二次运行：工具与代理均已一致，零命令幂等
	cmds = nil
	res2, err := runWithDeps(context.Background(), cfg, Options{SkipAssets: true}, nil, deps)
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
	res, err := runWithDeps(context.Background(), cfg, Options{Packages: []string{"ripgrep"}, SkipAssets: true}, nil, deps)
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

func TestLocalPromptOverlaysMergeCommonAndProfilesIdempotently(t *testing.T) {
	home := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	localDir := filepath.Join(t.TempDir(), "local-prompts")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"local.md":   "# 本机通用追加\r\n- 共用规则\r\n",
		"toolA.md":   "# ToolA\r\n- 轻量档用 model-a-low\r\n",
		"toolB.md":   "# ToolB\n- 轻量档用 model-b-low",
		"README.md":  "should be ignored",
		".hidden.md": "should be ignored",
		"empty.md":   "   \n\t  ",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(localDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	deps := envDeps{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		exePath: func() (string, error) { return "/usr/local/bin/lpt", nil },
		getwd:   func() (string, error) { return home, nil },
	}
	cfg := &config.Config{
		Mem:    config.MemConfig{CacheDir: cacheDir},
		Prompt: config.PromptConfig{LocalDir: localDir},
	}

	// 1. DryRun 仅规划不落盘。
	dryRes, err := runWithDeps(context.Background(), cfg, Options{DryRun: true}, nil, deps)
	if err != nil {
		t.Fatalf("dry-run 失败: %v", err)
	}
	if dryRes.PromptSource != "planned" || filepath.Base(dryRes.PromptPath) != "AGENTS.md" {
		t.Fatalf("存在 local.md 时基线应规划为 AGENTS.md，实际 source=%q path=%q", dryRes.PromptSource, dryRes.PromptPath)
	}
	if guide := strings.Join(dryRes.Guide, "\n"); strings.Contains(guide, "已生成") || strings.Contains(guide, "已就绪") {
		t.Fatalf("预览不能声称已生成提示词或技能已就绪: %s", guide)
	}
	if len(dryRes.PromptProfiles) != 2 || dryRes.PromptProfiles[0].Name != "toolA" || dryRes.PromptProfiles[1].Name != "toolB" {
		t.Fatalf("期望识别 toolA 与 toolB 两个档位，实际=%+v", dryRes.PromptProfiles)
	}
	if dryRes.PromptProfiles[0].Status != "planned" || dryRes.PromptProfiles[1].Status != "planned" {
		t.Fatalf("dry-run 下档位状态应为 planned，实际=%+v", dryRes.PromptProfiles)
	}
	if _, err := os.Stat(dryRes.PromptPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run 不应写入合并后的 AGENTS.md")
	}
	if dryRes.ConfigTemplatePath == "" {
		t.Fatalf("脱离仓库 + local.md + dry-run 时应返回 ConfigTemplatePath")
	}

	// 2. 实际执行合并写入。
	res, err := runWithDeps(context.Background(), cfg, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("执行合并失败: %v", err)
	}
	if res.PromptSource != "merged" {
		t.Fatalf("期望 PromptSource=merged，实际=%q", res.PromptSource)
	}
	if len(res.PromptProfiles) != 2 || res.PromptProfiles[0].Status != "written" || res.PromptProfiles[1].Status != "written" {
		t.Fatalf("首次写入档位状态应为 written，实际=%+v", res.PromptProfiles)
	}

	baseBody, err := os.ReadFile(res.PromptPath)
	if err != nil {
		t.Fatalf("读取合并基线失败: %v", err)
	}
	if !strings.Contains(string(baseBody), "# 全局工作约定") || !strings.Contains(string(baseBody), "共用规则") || strings.Contains(string(baseBody), "model-a-low") {
		t.Fatalf("基线合并内容不符预期: %s", string(baseBody))
	}

	toolABody, err := os.ReadFile(res.PromptProfiles[0].OutputPath)
	if err != nil {
		t.Fatalf("读取 toolA 合并文件失败: %v", err)
	}
	if !strings.Contains(string(toolABody), "# 全局工作约定") || !strings.Contains(string(toolABody), "共用规则") || !strings.Contains(string(toolABody), "model-a-low") || strings.Contains(string(toolABody), "model-b-low") {
		t.Fatalf("toolA 合并内容不符预期: %s", string(toolABody))
	}
	if strings.Contains(string(baseBody), "\r") || strings.Contains(string(toolABody), "\r") {
		t.Fatalf("合并输出应统一为 LF，不应包含 \\r")
	}

	guideJoined := strings.Join(res.Guide, "\n")
	if !strings.Contains(guideJoined, "AGENTS.toolA.md") || strings.Contains(guideJoined, "~/.kiro/steering") {
		t.Fatalf("接入指引应包含合并档位且不包含特化工具路径: %s", guideJoined)
	}

	// 3. 复跑幂等。
	res2, err := runWithDeps(context.Background(), cfg, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("复跑失败: %v", err)
	}
	if res2.PromptSource != "merged" || res2.PromptProfiles[0].Status != "present" || res2.PromptProfiles[1].Status != "present" {
		t.Fatalf("复跑期望档位状态为 present，实际 source=%q profiles=%+v", res2.PromptSource, res2.PromptProfiles)
	}

	// 4. 删除 local.md 并清空 toolA.md 后：dry-run 预告清理，正式执行清理失效缓存文件并保留有效 toolB。
	if err := os.Remove(filepath.Join(localDir, "local.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "toolA.md"), []byte("   \r\n "), 0o644); err != nil {
		t.Fatal(err)
	}
	dryClean, err := runWithDeps(context.Background(), cfg, Options{DryRun: true}, nil, deps)
	if err != nil {
		t.Fatalf("清理 dry-run 失败: %v", err)
	}
	if _, err := os.Stat(res.PromptPath); err != nil {
		t.Fatalf("dry-run 不应删除旧 AGENTS.md: %v", err)
	}
	if !strings.Contains(strings.Join(dryClean.Notes, "\n"), "AGENTS.toolA.md") {
		t.Fatalf("dry-run 应预告清理失效的 AGENTS.toolA.md，实际 notes=%v", dryClean.Notes)
	}

	cleanRes, err := runWithDeps(context.Background(), cfg, Options{}, nil, deps)
	if err != nil {
		t.Fatalf("清理执行失败: %v", err)
	}
	if _, err := os.Stat(res.PromptPath); !os.IsNotExist(err) {
		t.Fatalf("移除 local.md 后应清理旧的合并基线 AGENTS.md")
	}
	if _, err := os.Stat(res.PromptProfiles[0].OutputPath); !os.IsNotExist(err) {
		t.Fatalf("清空 toolA.md 后应清理旧的 AGENTS.toolA.md")
	}
	if len(cleanRes.PromptProfiles) != 1 || cleanRes.PromptProfiles[0].Name != "toolB" {
		t.Fatalf("清理后应仅保留 toolB 档位，实际=%+v", cleanRes.PromptProfiles)
	}
	if _, err := os.Stat(cleanRes.PromptProfiles[0].OutputPath); err != nil {
		t.Fatalf("有效的 AGENTS.toolB.md 不应被误删: %v", err)
	}
}

func TestRepoWithProfileOnlyAndCLITildePromptLocalDir(t *testing.T) {
	home := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	repoDir := t.TempDir()
	repoPrompt := filepath.Join(repoDir, "prompts", "AGENTS.powershell.md")
	if err := os.MkdirAll(filepath.Dir(repoPrompt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repoPrompt, []byte("# Repo Base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	localDir := filepath.Join(home, "my-prompts")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "mytool.md"), []byte("# MyTool\n- low=fast"), 0o644); err != nil {
		t.Fatal(err)
	}

	deps := envDeps{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		exePath: func() (string, error) { return filepath.Join(repoDir, "bin", "lpt"), nil },
		getwd:   func() (string, error) { return home, nil },
	}
	cfg := &config.Config{Mem: config.MemConfig{CacheDir: cacheDir}}
	res, err := runWithDeps(context.Background(), cfg, Options{PromptLocalDir: "~/my-prompts"}, nil, deps)
	if err != nil {
		t.Fatalf("运行失败: %v", err)
	}
	if res.PromptLocalDir != localDir {
		t.Fatalf("CLI --prompt-local-dir 应展开 ~ 为 %q，实际=%q", localDir, res.PromptLocalDir)
	}
	if res.PromptSource != "repo" || res.PromptPath != repoPrompt {
		t.Fatalf("源码仓内无 local.md 时基线应保持 repo，实际 source=%q path=%q", res.PromptSource, res.PromptPath)
	}
	if len(res.PromptProfiles) != 1 || res.PromptProfiles[0].Name != "mytool" || res.PromptProfiles[0].Status != "written" {
		t.Fatalf("应生成 mytool 合并档位，实际=%+v", res.PromptProfiles)
	}
	merged, err := os.ReadFile(res.PromptProfiles[0].OutputPath)
	if err != nil || !strings.Contains(string(merged), "# Repo Base") || !strings.Contains(string(merged), "low=fast") {
		t.Fatalf("源码仓内合并档位内容不符预期: err=%v body=%q", err, string(merged))
	}
}
