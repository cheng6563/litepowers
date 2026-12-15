package guard

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

const canonicalRemove = "Remove-Item -LiteralPath 'C:/scratch/example.txt'"

func invokeHook(t *testing.T, payload []byte, opts Options) (blocked bool, stdout, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code := RunSafeDeletion(bytes.NewReader(payload), &outBuf, &errBuf, opts)
	if code != 0 {
		t.Fatalf("期望退出码 0，实际 %d", code)
	}
	stdout = outBuf.String()
	stderr = errBuf.String()
	// 确认所有输出严格为纯 ASCII。
	for _, b := range outBuf.Bytes() {
		if b > 0x7f {
			t.Fatalf("stdout 含非 ASCII 字节 0x%x：%q", b, stdout)
		}
	}
	for _, b := range errBuf.Bytes() {
		if b > 0x7f {
			t.Fatalf("stderr 含非 ASCII 字节 0x%x：%q", b, stderr)
		}
	}

	if opts.AgyMode {
		var decision map[string]any
		if err := json.Unmarshal(outBuf.Bytes(), &decision); err != nil {
			t.Fatalf("AGY 输出非法 JSON：%v, raw=%q", err, stdout)
		}
		if decision["decision"] == "allow" {
			if stderr != "" {
				t.Fatalf("放行时 stderr 应为空，实际 %q", stderr)
			}
			return false, stdout, stderr
		}
		if decision["decision"] != "deny" {
			t.Fatalf("未知 AGY 决策：%v", decision)
		}
		assertDeniedStderr(t, stderr)
		return true, stdout, stderr
	}

	if stdout == "" {
		if stderr != "" {
			t.Fatalf("放行时 stderr 应为空，实际 %q", stderr)
		}
		return false, stdout, stderr
	}
	var decision struct {
		HookSpecificOutput struct {
			HookEventName            string `json:"hookEventName"`
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(outBuf.Bytes(), &decision); err != nil {
		t.Fatalf("Hook 输出非法 JSON：%v, raw=%q", err, stdout)
	}
	if decision.HookSpecificOutput.PermissionDecision != "deny" {
		t.Fatalf("期望 deny，实际 %q", decision.HookSpecificOutput.PermissionDecision)
	}
	assertDeniedStderr(t, stderr)
	return true, stdout, stderr
}

func assertDeniedStderr(t *testing.T, stderr string) {
	t.Helper()
	var logEntry map[string]any
	if err := json.Unmarshal([]byte(stderr), &logEntry); err != nil {
		t.Fatalf("stderr 日志非法 JSON：%v, raw=%q", err, stderr)
	}
	if logEntry["event"] != "safe_deletion_guard.denied" {
		t.Fatalf("期望 event=safe_deletion_guard.denied，实际 %v", logEntry["event"])
	}
}

func blockedWithKey(t *testing.T, command, key string) bool {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"tool_input": map[string]any{key: command}})
	if err != nil {
		t.Fatal(err)
	}
	blocked, _, _ := invokeHook(t, raw, Options{ForceWindows: true})
	return blocked
}

func TestCMDWrappedDeletion(t *testing.T) {
	launchers := []string{
		"cmd /c", "CMD.EXE /C", "cmd /d /s /c", "cmd /q /v:off /c",
		"cmd /k", "cmd /r", "cmd /s /c", "cmd /a /d /c",
		"$env:ComSpec /c", "& $env:ComSpec /c", "%ComSpec% /c",
		"& 'C:/Windows/System32/cmd.exe' /c",
		`& "C:\Windows\System32\cmd.exe" /c`,
	}
	payloads := []string{
		`del /f /q "C:/scratch/example.txt"`,
		"erase C:/scratch/example.txt", "rd /s /q C:/scratch/example",
		"rmdir /s /q C:/scratch/example",
	}
	quotes := []string{"", "'", `"`}
	for _, launcher := range launchers {
		for _, payload := range payloads {
			for _, quote := range quotes {
				command := launcher + " " + quote + payload + quote
				if !blockedWithKey(t, command, "command") {
					t.Errorf("期望拦截 CMD 包装删除，实际放行：%s", command)
				}
			}
		}
	}
}

func TestCMDCompoundAndCompactPayloads(t *testing.T) {
	commands := []string{
		`cmd /c"del C:/scratch/example.txt"`,
		`cmd /cdel C:/scratch/example.txt`,
		`cmd /c "@del C:/scratch/example.txt"`,
		`cmd /c "(del C:/scratch/example.txt)"`,
		`cmd /c "echo ready & del C:/scratch/example.txt"`,
		`cmd /c "echo ready && del C:/scratch/example.txt"`,
		`cmd /c 'del C:/scratch/中文.txt'`,
		`cmd /c 'powershell -Command "del C:/scratch/example.txt"'`,
		`cmd /c "` + canonicalRemove + `"`,
		canonicalRemove + ` & del C:/scratch/other.txt`,
		`del C:/scratch/other.txt & ` + canonicalRemove,
		canonicalRemove + `; cmd /c "del C:/scratch/other.txt"`,
		canonicalRemove + ` && rm C:/scratch/other.txt`,
	}
	for _, command := range commands {
		if !blockedWithKey(t, command, "command") {
			t.Errorf("期望拦截复合/紧凑 CMD 删除，实际放行：%s", command)
		}
	}
}

func TestExistingDeletionRestrictions(t *testing.T) {
	commands := []string{
		"rm C:/scratch/example.txt", "ri C:/scratch/example.txt",
		"del C:/scratch/example.txt", "rd C:/scratch/example",
		"erase C:/scratch/example.txt", "rmdir C:/scratch/example",
		`Microsoft.PowerShell.Management\` + canonicalRemove,
		"& 'Remove-Item' -LiteralPath 'C:/scratch/example.txt'",
		"& " + canonicalRemove, "Remove-Item.exe -LiteralPath 'C:/scratch/example.txt'",
		"Remove-Item 'C:/scratch/example.txt'",
		`Remove-Item -LiteralPath "C:/scratch/example.txt"`,
		"Remove-Item -LiteralPath $target",
		`Remove-Item -LiteralPath 'C:\scratch\example.txt'`,
		"Remove-Item -LiteralPath './example.txt'",
		"Remove-Item -LiteralPath 'C:/scratch/../Windows'",
		"Remove-Item -LiteralPath 'C:/scratch//example.txt'",
		"Remove-Item -LiteralPath 'C:/scratch/example.'",
		"Remove-Item -LiteralPath 'C:/'",
		"Remove-Item -LiteralPath 'C:/Users'",
		"Remove-Item -LiteralPath 'C:/Users/example'",
		"Remove-Item -LiteralPath 'C:/Windows/System32'",
		canonicalRemove + ", 'C:/scratch/other.txt'",
	}
	for _, command := range commands {
		if !blockedWithKey(t, command, "command") {
			t.Errorf("期望拦截不规范删除，实际放行：%s", command)
		}
	}
}

func TestAllowedCommands(t *testing.T) {
	commands := []string{
		"Get-Date", "Get-ChildItem -LiteralPath './hook'",
		"cmd /c dir", `cmd /d /s /c "dir C:/scratch"`,
		`cmd /c "echo hello"`, `cmd /c "echo deleted"`,
		"cmd /c 'echo rmdir-example'", "Write-Output 'del'",
		canonicalRemove, canonicalRemove + " -Force", canonicalRemove + " -Recurse -Force",
		"Remove-Item -LiteralPath 'C:/scratch/.cache' -Recurse",
		"Remove-Item -LiteralPath 'C:/scratch/中文.txt'",
		"Get-Date; " + canonicalRemove, canonicalRemove + "; Get-Date",
		"cmd /c dir; " + canonicalRemove, `cmd /c "dir"; ` + canonicalRemove,
		"cmd /c dir && " + canonicalRemove, "cmd /c dir\n" + canonicalRemove,
		"cmd /c dir; Write-Output 'del'", "$env:ComSpec /c dir",
		"rm_win 'C:/scratch/example.txt'",
		"lpt trash 'C:/scratch/example.txt'",
		"lpt trash -- 'C:/scratch/-example.txt'",
		// 词中含删除关键字子串不应在边界回退时误杀。
		"cmd /c dir; rdel C:/scratch/example.txt",
		"cmd /c dir; delerase C:/scratch/example.txt",
	}
	for _, command := range commands {
		if blockedWithKey(t, command, "command") {
			t.Errorf("期望放行合法命令，实际被拦截：%s", command)
		}
	}
	if blockedWithKey(t, canonicalRemove, "cmd") {
		t.Errorf("期望通过 cmd 键放行规范 Remove-Item")
	}
	if !blockedWithKey(t, `cmd /c "del example.txt"`, "cmd") {
		t.Errorf("期望通过 cmd 键拦截 cmd /c del")
	}
}

func TestDeletionWordsOutsideCommandHead(t *testing.T) {
	commands := []string{
		"git rm --cached a.txt", "git rm -r --cached build", "docker rm -f web",
		"npm rm left-pad", "git commit -m 'fix: rm stale cache'",
		`git commit -m "drop del helper"`, `Write-Output "use del later"`,
		"Select-String -Path a.txt -Pattern 'rm|del'", "git log --format='%h rm %s'",
		"@'\nd = {}\ndel d['k']\n'@ | python3 -",
		"@'\r\nrm -rf /tmp/x\r\n'@ | ssh -T host \"tr -d '\\r' | sh\"",
		"ssh host 'docker rm -f web'", "python3 x.py 2>&1 | Select-Object -Last 3",
		"Remove-Item -LiteralPath 'C:/scratch/a;b (1).txt'",
	}
	for _, command := range commands {
		if blockedWithKey(t, command, "command") {
			t.Errorf("期望放行非命令头删除词，实际被拦截：%s", command)
		}
	}
}

func TestDeletionAtSegmentHead(t *testing.T) {
	commands := []string{
		"ls | rm", "Get-ChildItem | ForEach-Object { rm $_ }",
		"Get-Date; (del C:/scratch/a.txt)", "Write-Output $(rm C:/scratch/a.txt)",
		"& 'rm' C:/scratch/a.txt", "Get-ChildItem | Remove-Item",
		"git status; powershell -Command rm C:/scratch/a.txt",
		"iex 'x'; rm C:/scratch/a.txt",
	}
	for _, command := range commands {
		if !blockedWithKey(t, command, "command") {
			t.Errorf("期望拦截语句头或执行入口内删除，实际放行：%s", command)
		}
	}
}

func TestFailClosed(t *testing.T) {
	payloads := [][]byte{
		[]byte(""),
		[]byte("not-json"),
		{0xff},
		[]byte("{}"),
		[]byte("[]"),
		[]byte(`{"tool_input":{"command":""}}`),
	}
	for _, p := range payloads {
		blocked, _, _ := invokeHook(t, p, Options{ForceWindows: true})
		if !blocked {
			t.Errorf("期望 fail-closed 拦截非法载荷 %q，实际放行", string(p))
		}
	}
}

func TestAgyProtocolAndAutoDetect(t *testing.T) {
	// 显式 --agy 放行
	allowPayload := []byte(`{"toolCall":{"args":{"CommandLine":"Get-Date"}}}`)
	blocked, stdout, _ := invokeHook(t, allowPayload, Options{AgyMode: true, ForceWindows: true})
	if blocked || strings.TrimSpace(stdout) != `{"decision":"allow"}` {
		t.Fatalf("AGY 放行异常：blocked=%v stdout=%q", blocked, stdout)
	}

	// 自动检测 toolCall（不传 AgyMode），拦截含中文路径时确保纯 ASCII 输出
	denyPayload := []byte(`{"toolCall":{"args":{"CommandLine":"Remove-Item -LiteralPath 'C:/中文/..'"}}}`)
	var outBuf, errBuf bytes.Buffer
	RunSafeDeletion(bytes.NewReader(denyPayload), &outBuf, &errBuf, Options{ForceWindows: true})
	var parsed map[string]any
	if err := json.Unmarshal(outBuf.Bytes(), &parsed); err != nil {
		t.Fatalf("自动检测 AGY 输出非 JSON：%v, raw=%q", err, outBuf.String())
	}
	if parsed["decision"] != "deny" || !strings.Contains(parsed["reason"].(string), "中文") {
		t.Fatalf("AGY 拒绝结果不符：%v", parsed)
	}
	for _, b := range outBuf.Bytes() {
		if b > 0x7f {
			t.Fatalf("AGY 输出含非 ASCII 字节：%q", outBuf.String())
		}
	}
}
