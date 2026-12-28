package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTrashPreservesDoubleDashForLeadingDashName(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"trash", "--", "-nonexistent-lpt-check"}, &stdout, &stderr)
	if code == 2 || strings.Contains(stderr.String(), "flag provided but not defined") {
		t.Fatalf("-- 后的减号参数不应被当成 flag：code=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	if code != 1 {
		t.Fatalf("不存在文件期望退出码 1，实际 %d", code)
	}
}

func TestSubcommandHelpAndTrailingGlobalFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"--no-daemon", "mem", "status", "--help"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "lpt mem status") {
		t.Fatalf("mem status --help 异常：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"mem", "status", "--help", "--no-daemon"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "lpt mem status") {
		t.Fatalf("全局 flag 后置解析失败：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestHelpWorksEvenWithBrokenConfig(t *testing.T) {
	tmp := t.TempDir()
	badCfg := filepath.Join(tmp, "bad.toml")
	if err := os.WriteFile(badCfg, []byte("invalid = [unclosed"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"--config", badCfg, "mem", "--help"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "lpt mem search") {
		t.Fatalf("配置损坏时 --help 不应失败：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestHookSafeDeletionCLI(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runWithStdin(
		[]string{"hook", "safe-deletion", "--windows"},
		strings.NewReader(`{"tool_input":{"command":"rm C:/scratch/a.txt"}}`),
		&stdout, &stderr,
	)
	if code != 0 || !strings.Contains(stdout.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("hook safe-deletion 拦截异常：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runWithStdin(
		[]string{"hook", "safe-deletion", "--agy", "--windows"},
		strings.NewReader(`{"toolCall":{"args":{"CommandLine":"Get-Date"}}}`),
		&stdout, &stderr,
	)
	if code != 0 || strings.TrimSpace(stdout.String()) != `{"decision":"allow"}` {
		t.Fatalf("hook safe-deletion --agy 放行异常：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestMemSessionsAndExportCLI(t *testing.T) {
	tmp := t.TempDir()
	sessDir := filepath.Join(tmp, "pi-sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessFile := filepath.Join(sessDir, "s1.jsonl")
	raw := "{\"type\":\"session\",\"version\":3,\"id\":\"cli-pi-1\",\"cwd\":\"/proj/demo\"}\n" +
		"{\"type\":\"message\",\"id\":\"m1\",\"parentId\":null,\"message\":{\"role\":\"user\",\"content\":\"hello from cli\"}}\n"
	if err := os.WriteFile(sessFile, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"mem", "sessions", "--root", sessDir, "--project", "demo", "--limit", "5"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), `"cli-pi-1"`) {
		t.Fatalf("lpt mem sessions 失败：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"mem", "export", "cli-pi-1", "--root", sessDir, "--output-dir", tmp}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), `"full_file"`) || !strings.Contains(stdout.String(), `"cli-pi-1"`) {
		t.Fatalf("lpt mem export 失败：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// 回归：lpt daemon 不应路由 sessions / export
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"daemon", "sessions"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("lpt daemon sessions 应返回未知子命令退出码 2，实际 %d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// 回归：显式设置无效 LPT_CONFIG 时 mem sessions 必须报错而非静默降级
	t.Setenv("LPT_CONFIG", filepath.Join(tmp, "nonexistent.toml"))
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"mem", "sessions", "--root", sessDir}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("显式无效 LPT_CONFIG 应报错，实际退出码 0 stdout=%q", stdout.String())
	}
}

func TestSetupCLIHelpAndDryRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"setup", "--help"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "lpt setup") {
		t.Fatalf("lpt setup --help 异常：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "lpt.toml")
	cacheDir := filepath.ToSlash(filepath.Join(tmp, "cache"))
	if err := os.WriteFile(cfgPath, []byte("[mem]\ncache_dir = \""+cacheDir+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillsDir := filepath.Join(tmp, "skills")

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--config", cfgPath, "setup", "--dry-run", "--json", "--skills-dir", skillsDir, "--proxy", "http://127.0.0.1:30808"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), `"dry_run": true`) || !strings.Contains(stdout.String(), `"prompt_path"`) || !strings.Contains(stdout.String(), `"guide"`) {
		t.Fatalf("lpt setup --dry-run --json 失败：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"--config", cfgPath, "setup", "--dry-run", "--skills-dir", skillsDir, "--proxy", "socks5://127.0.0.1:1080"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("非法 socks5 代理应报错，实际退出码 0 stdout=%q", stdout.String())
	}
	if strings.Contains(stdout.String(), "平台：") {
		t.Fatalf("前置参数报错不应打印残缺摘要，stdout=%q", stdout.String())
	}
}

func TestWorktreeCLIHelpAndLocateError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"worktree", "--help"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "lpt worktree locate") {
		t.Fatalf("lpt worktree --help 异常：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"worktree", "locate", t.TempDir()}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "error=not inside a git repo:") {
		t.Fatalf("非 Git 目录定位期望退出码 1 与 error= 输出：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestSSHCLIHelpAskpassAndValidation(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"ssh", "--help"}, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "lpt ssh exec") || !strings.Contains(stdout.String(), "lpt ssh sync") {
		t.Fatalf("lpt ssh --help 异常：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// 验证子命令帮助
	for _, sub := range []string{"exec", "cp", "sync", "wrap"} {
		stdout.Reset()
		stderr.Reset()
		code = run([]string{"ssh", sub, "--help"}, &stdout, &stderr)
		if code != 0 || !strings.Contains(stdout.String(), "lpt ssh "+sub) {
			t.Fatalf("lpt ssh %s --help 异常：code=%d stdout=%q stderr=%q", sub, code, stdout.String(), stderr.String())
		}
	}

	// 验证 SSH_ASKPASS 回调入口在主入口生效
	t.Setenv("LPT_SSH_ASKPASS_MODE", "1")
	t.Setenv("LPT_SSH_ASKPASS_VAR", "CLI_ASKPASS_TEST_SECRET")
	t.Setenv("CLI_ASKPASS_TEST_SECRET", "cli-secret-val")
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"root@host's password: "}, &stdout, &stderr)
	if code != 0 || stdout.String() != "cli-secret-val\n" {
		t.Fatalf("主入口 SSH_ASKPASS 回调失败：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// 清除 askpass 标记，验证 cp 同侧本地路径报错
	t.Setenv("LPT_SSH_ASKPASS_MODE", "")
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"ssh", "cp", "./a", "./b"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "一端为本地") {
		t.Fatalf("同侧本地 cp 应报错退出码 1：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// 验证 wrap 缺少 --pass-env 报错退出码 2
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"ssh", "wrap", "ssh", "myhost"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "--pass-env") {
		t.Fatalf("wrap 缺少 --pass-env 应返回退出码 2：code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}
