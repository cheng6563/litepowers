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
