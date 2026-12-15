package guard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf16"
)

const toolDeny = "Command uses an unauthorized deletion tool, alias (rd/ri/rm/del/rmdir/erase), or alternate invocation syntax. " +
	"Direct shell deletion is restricted. Prefer using 'lpt trash <path>...', or canonical " +
	"'Remove-Item -LiteralPath <static_path>' for permanent deletion."

var (
	destructiveCoreRe = regexp.MustCompile(
		`(?i)(?P<invocation>` +
			`(?:[a-zA-Z0-9_.]+[\\/])?(?:Remove-Item|rmdir|rm|del|rd|ri|erase)|` +
			`(?:&\s*['"](?:[a-zA-Z0-9_.]+[\\/])?(?:Remove-Item|rmdir|rm|del|rd|ri|erase)['"])` +
			`)(?:\.exe)?`,
	)

	// 检查 CMD /C、/K、/R 内联载荷（含引号、绝对路径及 %ComSpec%/$env:ComSpec）。
	cmdWrapperRe = regexp.MustCompile(
		`(?i)(?:^|[\s;&|('"` + "`" + `])(?:` +
			`(?:[^\s'";&|()]*[\\/])?cmd(?:\.exe)?|\$env:ComSpec|%ComSpec%)['"]?` +
			`\s+(?:/[a-z][a-z0-9:]*(?:\s+))*?/[ckr]\s*`,
	)

	cmdDestructiveCoreRe = regexp.MustCompile(
		`(?i)(?:Remove-Item|rmdir|rm|del|rd|ri|erase)(?:\.exe)?`,
	)

	// 字符串与 Here-String 正文仅作数据，按原字节长度抹掉后不再当作命令名检查。
	stringRe = regexp.MustCompile(
		`@'[^\n]*\n[\s\S]*?\n'@` +
			`|@"[^\n]*\n[\s\S]*?\n"@` +
			`|'(?:[^']|'')*'` +
			`|"(?:[^"` + "`" + `]|` + "`" + `[\s\S])*"`,
	)

	// 能将字符串当作命令执行的入口；出现在字符串外时退回全文严格扫描。
	evalLauncherCoreRe = regexp.MustCompile(
		`(?i)(?:(?:[^\s'";&|(){}=` + "`" + `]*[\\/])?(?:cmd|powershell|pwsh|bash|sh|wsl)(?:\.exe)?` +
			`|\$env:ComSpec|%ComSpec%|iex|Invoke-Expression)`,
	)

	quotedLauncherRe = regexp.MustCompile(
		`(?i)&\s*['"](?:[^'"]*[\\/])?(?:cmd|powershell|pwsh|bash|sh|wsl)(?:\.exe)?['"]`,
	)

	// & 'rm' 这类用调用运算符执行字符串形式的删除命令名。
	callDeletionRe = regexp.MustCompile(
		`(?i)&\s*['"](?:[a-zA-Z0-9_.]+[\\/])?(?:Remove-Item|rmdir|rm|del|rd|ri|erase)(?:\.exe)?['"]`,
	)

	segmentHeadRe = regexp.MustCompile(
		`(?i)^\s*(?P<call>&\s*)?(?P<module>[a-zA-Z0-9_.]+[\\/])?` +
			`(?P<name>Remove-Item|rmdir|rm|del|rd|ri|erase)(?P<exe>\.exe)?`,
	)

	cmdSplitRe       = regexp.MustCompile(`(?:&&|\|\||[;\r\n|])`)
	literalPathRe    = regexp.MustCompile(`(?i)-LiteralPath\b`)
	literalQuotedRe  = regexp.MustCompile(`(?i)-LiteralPath\s+'([^']+)'(?:\s+|$)`)
	winAbsPathRe     = regexp.MustCompile(`^[a-zA-Z]:/`)
	dynamicVarRe     = regexp.MustCompile(`\$[a-zA-Z_]`)
	protectedRootsRe = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^[a-zA-Z]:/?$`),
		regexp.MustCompile(`(?i)^[a-zA-Z]:/Users/?$`),
		regexp.MustCompile(`(?i)^[a-zA-Z]:/Users/[^/]+/?$`),
		regexp.MustCompile(`(?i)^[a-zA-Z]:/Windows(?:/.*)?$`),
		regexp.MustCompile(`^/+$`),
	}
)

// Options 控制安全删除守卫的协议格式与平台启用策略。
type Options struct {
	AgyMode      bool // 使用 Antigravity PreToolUse JSON 协议
	ForceWindows bool // 强制按 Windows PowerShell 规则审查（便于跨平台测试）
}

// Decision 表示一次删除命令审查结果。
type Decision struct {
	Allowed bool
	Reason  string
	AgyMode bool
}

// RunSafeDeletion 读取 stdin Hook 载荷并将纯 ASCII JSON 决策写入 stdout/stderr，始终遵循 fail-closed。
func RunSafeDeletion(stdin io.Reader, stdout, stderr io.Writer, opts Options) (exitCode int) {
	agyMode := opts.AgyMode
	defer func() {
		if r := recover(); r != nil {
			msg := truncate(fmt.Sprintf("Internal guard failure: %v (fail-closed).", r), 140)
			writeDecision(stdout, stderr, Decision{Allowed: false, Reason: msg, AgyMode: agyMode})
			exitCode = 0
		}
	}()

	raw, err := io.ReadAll(stdin)
	if err != nil {
		writeDecision(stdout, stderr, Decision{
			Allowed: false,
			Reason:  fmt.Sprintf("Failed to read standard input: %s (fail-closed).", truncate(err.Error(), 80)),
			AgyMode: agyMode,
		})
		return 0
	}

	decision := EvaluatePayload(raw, opts)
	agyMode = decision.AgyMode
	writeDecision(stdout, stderr, decision)
	return 0
}

// EvaluatePayload 解析 Hook JSON 载荷并判定是否放行；非 Windows 默认放行（除非 ForceWindows）。
func EvaluatePayload(raw []byte, opts Options) Decision {
	agyMode := opts.AgyMode
	active := opts.ForceWindows || runtime.GOOS == "windows"

	if len(raw) == 0 {
		if !active {
			return Decision{Allowed: true, AgyMode: agyMode}
		}
		return Decision{Allowed: false, Reason: "Hook received empty standard input (fail-closed).", AgyMode: agyMode}
	}

	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		if !active {
			return Decision{Allowed: true, AgyMode: agyMode}
		}
		errMsg := "top-level JSON must be an object"
		if err != nil {
			errMsg = truncate(err.Error(), 80)
		}
		return Decision{
			Allowed: false,
			Reason:  fmt.Sprintf("JSON decode/parse failure: %s (fail-closed).", errMsg),
			AgyMode: agyMode,
		}
	}

	if _, ok := data["toolCall"]; ok {
		agyMode = true
	} else if _, ok := data["hookEventName"]; ok {
		agyMode = true
	}

	if !active {
		return Decision{Allowed: true, AgyMode: agyMode}
	}

	cmd := extractCommand(data)
	if strings.TrimSpace(cmd) == "" {
		return Decision{Allowed: false, Reason: "Command string is empty or missing (fail-closed).", AgyMode: agyMode}
	}

	if reason := EvaluateCommand(cmd); reason != "" {
		return Decision{Allowed: false, Reason: reason, AgyMode: agyMode}
	}
	return Decision{Allowed: true, AgyMode: agyMode}
}

// EvaluateCommand 对单条 PowerShell 命令执行严格双通道删除审查，放行返回空字符串，否则返回拒绝原因。
func EvaluateCommand(cmd string) string {
	// 1. 检查 cmd /c、/k、/r 内联载荷。
	for _, loc := range cmdWrapperRe.FindAllStringIndex(cmd, -1) {
		payload := strings.TrimLeftFunc(cmd[loc[1]:], unicode.IsSpace)
		if len(payload) > 0 && (payload[0] == '\'' || payload[0] == '"') {
			q := payload[:1]
			payload = strings.TrimLeft(payload, q)
			if idx := strings.Index(payload, q); idx >= 0 {
				payload = payload[:idx]
			}
		} else if sep := cmdSplitRe.FindStringIndex(payload); sep != nil {
			payload = payload[:sep[0]]
		}
		if hasMatchWithBoundaries(cmdDestructiveCoreRe, payload, isCMDDestructiveLeftBoundary, isCMDDestructiveRightBoundary) {
			return "CMD /C, /K, or /R payload contains a deletion command. Use 'lpt trash <path>...' or direct canonical 'Remove-Item -LiteralPath <static_path>' instead."
		}
	}

	// 2. 存在可执行字符串的入口时全文严格扫描；否则抹掉字符串，仅检查每段开头的命令名。
	masked := maskStrings(cmd)
	var (
		targets []string
		denyMsg string
	)
	if hasMatchWithBoundaries(evalLauncherCoreRe, masked, isEvalLauncherLeftBoundary, isEvalLauncherRightBoundary) || quotedLauncherRe.MatchString(cmd) {
		targets, denyMsg = strictTargets(cmd)
	} else {
		targets, denyMsg = headTargets(cmd, masked)
	}
	if denyMsg != "" {
		return denyMsg
	}

	// 3. 对每个合法开头的 Remove-Item 片段执行规范路径与受保护目录校验。
	for _, sub := range targets {
		if reason := validateRemoveItem(sub); reason != "" {
			return reason
		}
	}
	return ""
}

func extractCommand(data map[string]any) string {
	if ti, ok := data["tool_input"].(map[string]any); ok {
		if s, ok := ti["cmd"].(string); ok && s != "" {
			return s
		}
		if s, ok := ti["command"].(string); ok && s != "" {
			return s
		}
	}
	if tc, ok := data["toolCall"].(map[string]any); ok {
		if args, ok := tc["args"].(map[string]any); ok {
			if s, ok := args["CommandLine"].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// maskStrings 按原字节长度将字符串与 Here-String 正文替换为下划线，保留首尾定界符，确保与原文偏移一致。
func maskStrings(cmd string) string {
	return stringRe.ReplaceAllStringFunc(cmd, func(m string) string {
		if len(m) < 2 {
			return m
		}
		return m[:1] + strings.Repeat("_", len(m)-2) + m[len(m)-1:]
	})
}

func strictTargets(cmd string) ([]string, string) {
	invIdx := destructiveCoreRe.SubexpIndex("invocation")
	for _, m := range findAllWithBoundaries(destructiveCoreRe, cmd, isDestructiveLeftBoundary, isDestructiveRightBoundary) {
		inv := cmd[m[invIdx*2]:m[invIdx*2+1]]
		if !strings.EqualFold(inv, "remove-item") {
			return nil, fmt.Sprintf("Unauthorized deletion invocation '%s'. Use 'lpt trash <path>...' or direct canonical 'Remove-Item -LiteralPath <static_path>' instead.", inv)
		}
	}
	var targets []string
	for _, rawSub := range cmdSplitRe.Split(cmd, -1) {
		sub := strings.TrimSpace(rawSub)
		if sub != "" && hasMatchWithBoundaries(destructiveCoreRe, sub, isDestructiveLeftBoundary, isDestructiveRightBoundary) {
			if !isRemoveItemHead(sub) {
				return nil, toolDeny
			}
			targets = append(targets, sub)
		}
	}
	return targets, ""
}

func headTargets(cmd, masked string) ([]string, string) {
	if call := callDeletionRe.FindString(cmd); call != "" {
		return nil, fmt.Sprintf("Unauthorized deletion invocation '%s'. Use 'lpt trash <path>...' or direct canonical 'Remove-Item -LiteralPath <static_path>' instead.", call)
	}

	callIdx := segmentHeadRe.SubexpIndex("call")
	modIdx := segmentHeadRe.SubexpIndex("module")
	nameIdx := segmentHeadRe.SubexpIndex("name")
	exeIdx := segmentHeadRe.SubexpIndex("exe")

	bounds := splitSegments(masked)
	var targets []string
	start := 0
	for _, b := range bounds {
		seg := masked[start:b[0]]
		if m := segmentHeadRe.FindStringSubmatchIndex(seg); m != nil {
			end := m[1]
			if end == len(seg) || isASCIIWhitespace(seg[end]) {
				call := sliceGroup(seg, m, callIdx)
				mod := sliceGroup(seg, m, modIdx)
				name := sliceGroup(seg, m, nameIdx)
				exe := sliceGroup(seg, m, exeIdx)
				if !strings.EqualFold(name, "remove-item") || call != "" || mod != "" || exe != "" {
					return nil, fmt.Sprintf("Unauthorized deletion invocation '%s'. %s", strings.TrimSpace(seg[m[0]:m[1]]), toolDeny)
				}
				targets = append(targets, strings.TrimSpace(cmd[start:b[0]]))
			}
		}
		start = b[1]
	}
	return targets, ""
}

// splitSegments 按语句分隔符切分（&&、||、;、换行、|、{}、()），并在单个 & 之前做零宽切分以保留 & 在下一段开头。
func splitSegments(s string) [][2]int {
	var bounds [][2]int
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '&':
			if i+1 < len(s) && s[i+1] == '&' {
				bounds = append(bounds, [2]int{i, i + 2})
				i++
			} else {
				// 零宽切分：& 留在下一段开头。
				bounds = append(bounds, [2]int{i, i})
			}
		case '|':
			if i+1 < len(s) && s[i+1] == '|' {
				bounds = append(bounds, [2]int{i, i + 2})
				i++
			} else {
				bounds = append(bounds, [2]int{i, i + 1})
			}
		case ';', '\r', '\n', '{', '}', '(', ')':
			bounds = append(bounds, [2]int{i, i + 1})
		}
	}
	bounds = append(bounds, [2]int{len(s), len(s)})
	return bounds
}

func validateRemoveItem(sub string) string {
	if len(literalPathRe.FindAllStringIndex(sub, -1)) != 1 {
		return "Remove-Item MUST specify exactly one '-LiteralPath'."
	}
	if strings.Contains(sub, ",") {
		return "Multi-target deletion (arrays or comma-separated targets) is strictly forbidden. Delete one explicit target at a time."
	}
	litMatch := literalQuotedRe.FindStringSubmatch(sub)
	if litMatch == nil {
		return "-LiteralPath target MUST be a static single-quoted string. Variables, expressions, arrays, or unquoted paths are forbidden."
	}
	rawTarget := litMatch[1]

	if strings.TrimSpace(rawTarget) != rawTarget {
		return "Leading or trailing whitespace in target path is forbidden."
	}
	if !winAbsPathRe.MatchString(rawTarget) {
		return fmt.Sprintf("Target '%s' is not a standard Windows absolute path (must start with ^[a-zA-Z]:/). Relative, drive-relative (C:foo), or root-relative paths are forbidden.", rawTarget)
	}
	if strings.Contains(sub, `\`) || strings.Contains(rawTarget, `\`) {
		return "Backslashes are forbidden in deletion commands. Paths must strictly use forward slashes '/'."
	}
	if dynamicVarRe.MatchString(sub) {
		return "Dynamic variables in deletion commands are forbidden. Resolve the target path first."
	}
	if strings.Contains(rawTarget, "//") {
		return fmt.Sprintf("Repeated path separators ('//') in target '%s' are forbidden.", rawTarget)
	}

	parts := strings.Split(rawTarget[3:], "/")
	nonEmpty := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	if len(nonEmpty) != len(parts) && (len(parts) <= 1 || parts[len(parts)-1] != "") {
		return fmt.Sprintf("Empty path components in target '%s' are forbidden.", rawTarget)
	}
	for _, p := range nonEmpty {
		if p == "." || p == ".." {
			return fmt.Sprintf("Dot ('.') or parent ('..') path traversal components in target '%s' are forbidden.", rawTarget)
		}
		if strings.HasSuffix(p, ".") || strings.HasSuffix(p, " ") || strings.HasPrefix(p, " ") {
			return fmt.Sprintf("Path components starting or ending with dot or space in target '%s' are forbidden.", rawTarget)
		}
	}

	normTarget := strings.TrimRight(rawTarget, "/")
	for _, prot := range protectedRootsRe {
		if prot.MatchString(normTarget) {
			return fmt.Sprintf("Target '%s' matches protected system or user root ('%s'). Operation refused.", rawTarget, normTarget)
		}
	}
	return ""
}

func isRemoveItemHead(sub string) bool {
	const prefix = "remove-item"
	if len(sub) < len(prefix) || !strings.EqualFold(sub[:len(prefix)], prefix) {
		return false
	}
	return len(sub) == len(prefix) || isASCIIWhitespace(sub[len(prefix)])
}

func findAllWithBoundaries(re *regexp.Regexp, s string, okLeft, okRight func(byte) bool) [][]int {
	var out [][]int
	pos := 0
	for pos <= len(s) {
		m := re.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			break
		}
		shifted := make([]int, len(m))
		for i, v := range m {
			if v >= 0 {
				shifted[i] = v + pos
			} else {
				shifted[i] = -1
			}
		}
		start, end := shifted[0], shifted[1]
		leftOK := start == 0 || okLeft(s[start-1])
		rightOK := end == len(s) || okRight(s[end])
		if leftOK && rightOK {
			out = append(out, shifted)
			if end > pos {
				pos = end
			} else {
				pos++
			}
			continue
		}
		if start >= pos {
			pos = start + 1
		} else {
			pos++
		}
	}
	return out
}

func hasMatchWithBoundaries(re *regexp.Regexp, s string, okLeft, okRight func(byte) bool) bool {
	return len(findAllWithBoundaries(re, s, okLeft, okRight)) > 0
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

func isDestructiveLeftBoundary(b byte) bool {
	return isASCIIWhitespace(b) || b == ';' || b == '&' || b == '|' || b == '(' || b == '`'
}

func isDestructiveRightBoundary(b byte) bool {
	return isASCIIWhitespace(b) || b == ';' || b == '&' || b == '|' || b == '`' || b == ')' || b == '\'' || b == '"'
}

func isCMDDestructiveLeftBoundary(b byte) bool {
	return isASCIIWhitespace(b) || b == ';' || b == '&' || b == '|' || b == '(' || b == '@' || b == '\'' || b == '"' || b == '`'
}

func isCMDDestructiveRightBoundary(b byte) bool {
	return isASCIIWhitespace(b) || b == ';' || b == '&' || b == '|' || b == ')' || b == '\'' || b == '"' || b == '`'
}

func isEvalLauncherLeftBoundary(b byte) bool {
	return isASCIIWhitespace(b) || b == ';' || b == '&' || b == '|' || b == '(' || b == ')' || b == '{' || b == '}' || b == '=' || b == '`'
}

func isEvalLauncherRightBoundary(b byte) bool {
	return isASCIIWhitespace(b) || b == ';' || b == '&' || b == '|' || b == '(' || b == ')' || b == '{' || b == '}' || b == '\'' || b == '"' || b == '`'
}

func sliceGroup(s string, m []int, idx int) string {
	if idx < 0 || idx*2+1 >= len(m) || m[idx*2] < 0 {
		return ""
	}
	return s[m[idx*2]:m[idx*2+1]]
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

func writeDecision(stdout, stderr io.Writer, d Decision) {
	if d.Allowed {
		if d.AgyMode {
			_, _ = stdout.Write(marshalASCIIJSON(map[string]string{"decision": "allow"}))
		}
		return
	}

	logLine := marshalASCIIJSON(map[string]string{
		"event":  "safe_deletion_guard.denied",
		"reason": d.Reason,
	})
	_, _ = stderr.Write(append(logLine, '\n'))

	if d.AgyMode {
		out := map[string]string{
			"decision": "deny",
			"reason":   "[Security Guard Block] " + d.Reason,
		}
		_, _ = stdout.Write(marshalASCIIJSON(out))
		return
	}

	out := map[string]any{
		"hookSpecificOutput": map[string]string{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "deny",
			"permissionDecisionReason": "[Security Guard Block] " + d.Reason,
		},
	}
	_, _ = stdout.Write(marshalASCIIJSON(out))
}

// marshalASCIIJSON 输出纯 ASCII JSON，将所有非 ASCII 字符转义为 \uXXXX，避免旧终端/宿主编码差异。
func marshalASCIIJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"[Security Guard Block] JSON encode failure."}}`)
	}
	var buf bytes.Buffer
	buf.Grow(len(raw))
	for _, r := range string(raw) {
		if r <= 0x7f {
			buf.WriteByte(byte(r))
			continue
		}
		if r <= 0xffff {
			fmt.Fprintf(&buf, `\u%04x`, r)
		} else {
			r1, r2 := utf16.EncodeRune(r)
			fmt.Fprintf(&buf, `\u%04x\u%04x`, r1, r2)
		}
	}
	return buf.Bytes()
}
