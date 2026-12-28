package sshx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/cheng6563/litepowers/internal/logx"
)

const (
	// AskpassModeEnv 标记当前 lpt 进程被 OpenSSH 作为 SSH_ASKPASS 程序拉起。
	AskpassModeEnv = "LPT_SSH_ASKPASS_MODE"
	// AskpassVarEnv 指定存放 SSH 密码或私钥口令的环境变量名。
	AskpassVarEnv = "LPT_SSH_ASKPASS_VAR"
)

// knownRootTokens 用于避免 lpt ssh wrap 包装本地脚本时误将正常 lpt 子命令当成 SSH_ASKPASS 提示词。
var knownRootTokens = map[string]bool{
	"trash": true, "tavily": true, "mem": true, "hook": true,
	"setup": true, "worktree": true, "daemon": true, "config": true,
	"ssh": true, "version": true, "help": true,
	"-h": true, "--help": true, "-v": true, "--version": true,
	"--config": true, "--no-daemon": true,
}

// CommonOptions 定义 lpt ssh 各子命令共用的连接与认证选项。
type CommonOptions struct {
	Port          int           // 可选远端 SSH 端口（0 表示沿用 ~/.ssh/config）
	Identity      string        // 可选私钥文件路径（对应 ssh -i）
	PassEnv       string        // 可选密码或私钥口令所在的环境变量名
	StrictHostKey string        // 主机密钥检查策略，默认 accept-new
	SSHOpts       []string      // 追加传给 ssh -o 的原始选项
	Timeout       time.Duration // 可选总超时时间（0 表示不设超时）
	SSHBin        string        // 可选 ssh 可执行文件路径（默认 "ssh"，便于单测注入）
	SelfExe       string        // 可选当前 lpt 可执行文件路径（默认 os.Executable()，便于单测注入）
}

// HandleAskpass 检测当前进程是否处于 SSH_ASKPASS 回调模式；命中时输出密码并返回是否已处理及退出码。
func HandleAskpass(args []string, stdout, stderr io.Writer) (handled bool, exitCode int) {
	if os.Getenv(AskpassModeEnv) != "1" {
		return false, 0
	}
	if len(args) > 0 && knownRootTokens[args[0]] {
		return false, 0
	}

	prompt := ""
	if len(args) > 0 {
		prompt = strings.TrimSpace(args[0])
	}
	lower := strings.ToLower(prompt)
	// 主机指纹确认提示绝不输出密码，防止向 MITM 或未知主机误发凭据。
	if strings.Contains(lower, "yes/no") ||
		strings.Contains(lower, "continue connecting") ||
		strings.Contains(lower, "fingerprint") {
		fmt.Fprintf(stderr, "lpt ssh askpass 拒绝向主机指纹确认提示输出密码：%s\n", prompt)
		return true, 1
	}

	varName := strings.TrimSpace(os.Getenv(AskpassVarEnv))
	if varName == "" {
		fmt.Fprintln(stderr, "lpt ssh askpass 缺少密码环境变量配置")
		return true, 1
	}
	secret, ok := os.LookupEnv(varName)
	if !ok || secret == "" {
		fmt.Fprintf(stderr, "lpt ssh askpass 未找到密码环境变量 %s 或其值为空\n", varName)
		return true, 1
	}
	_, _ = io.WriteString(stdout, secret+"\n")
	return true, 0
}

// validatePassEnv 在拉起子进程前校验密码环境变量已存在且非空，避免 ssh 无意义尝试或卡死。
func validatePassEnv(passEnv string) error {
	name := strings.TrimSpace(passEnv)
	if name == "" {
		return nil
	}
	val, ok := os.LookupEnv(name)
	if !ok || val == "" {
		return fmt.Errorf("未找到密码环境变量 %s 或其值为空", name)
	}
	return nil
}

// resolveSelfExe 解析用于 SSH_ASKPASS 的当前 lpt 绝对路径。
func resolveSelfExe(override string) (string, error) {
	if s := strings.TrimSpace(override); s != "" {
		return s, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("解析当前 lpt 路径失败：%w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		return resolved, nil
	}
	return exe, nil
}

// buildAskpassEnv 基于当前环境追加 SSH_ASKPASS 相关变量，供 OpenSSH 自动完成非交互密码认证。
func buildAskpassEnv(baseEnv []string, passEnv, selfExe string) ([]string, error) {
	if strings.TrimSpace(passEnv) == "" {
		return baseEnv, nil
	}
	if err := validatePassEnv(passEnv); err != nil {
		return nil, err
	}
	exe, err := resolveSelfExe(selfExe)
	if err != nil {
		return nil, err
	}

	overrides := map[string]string{
		"SSH_ASKPASS":         exe,
		"SSH_ASKPASS_REQUIRE": "force",
		"DISPLAY":             "lpt-askpass:0",
		AskpassModeEnv:        "1",
		AskpassVarEnv:         strings.TrimSpace(passEnv),
	}
	return mergeEnv(baseEnv, overrides), nil
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]bool, len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			out = append(out, kv)
			continue
		}
		matchKey := findOverrideKey(k, overrides)
		if matchKey != "" {
			if !seen[matchKey] {
				out = append(out, matchKey+"="+overrides[matchKey])
				seen[matchKey] = true
			}
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		if !seen[k] {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func findOverrideKey(envKey string, overrides map[string]string) string {
	if _, ok := overrides[envKey]; ok {
		return envKey
	}
	if runtime.GOOS == "windows" {
		for k := range overrides {
			if strings.EqualFold(k, envKey) {
				return k
			}
		}
	}
	return ""
}

// buildSSHCommand 构造统一的 OpenSSH 子进程命令（含非交互防卡死参数与可选 SSH_ASKPASS 认证）。
func buildSSHCommand(ctx context.Context, host string, remoteCmd string, opts CommonOptions) (*exec.Cmd, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, errors.New("缺少远端主机目标")
	}
	sshBin := strings.TrimSpace(opts.SSHBin)
	if sshBin == "" {
		sshBin = "ssh"
	}

	args := make([]string, 0, 16)
	// 禁用伪终端，保证标准输入输出流二进制洁净且不被 PTY 改写换行。
	args = append(args, "-T")

	strict := strings.TrimSpace(opts.StrictHostKey)
	if strict == "" {
		strict = "accept-new"
	}
	args = append(args, "-o", "StrictHostKeyChecking="+strict)

	if strings.TrimSpace(opts.PassEnv) != "" {
		args = append(args,
			"-o", "BatchMode=no",
			"-o", "NumberOfPasswordPrompts=1",
		)
	} else {
		args = append(args, "-o", "BatchMode=yes")
	}

	if opts.Port > 0 {
		args = append(args, "-p", strconv.Itoa(opts.Port))
	}
	if id := strings.TrimSpace(opts.Identity); id != "" {
		args = append(args, "-i", id)
	}
	for _, opt := range opts.SSHOpts {
		if s := strings.TrimSpace(opt); s != "" {
			args = append(args, "-o", s)
		}
	}

	args = append(args, "--", host, remoteCmd)

	cmd := exec.CommandContext(ctx, sshBin, args...)
	env, err := buildAskpassEnv(os.Environ(), opts.PassEnv, opts.SelfExe)
	if err != nil {
		return nil, err
	}
	cmd.Env = env
	return cmd, nil
}

// withOptionalTimeout 为操作附加可选超时上下文。
func withOptionalTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if timeout > 0 {
		return context.WithTimeout(parent, timeout)
	}
	return context.WithCancel(parent)
}

// exitCodeFromErr 从进程错误中提取真实退出码。
func exitCodeFromErr(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return 1
}

// wrapTimeoutErr 在上下文超时时返回明确的超时错误提示，避免 Windows 强杀进程后只看到泛化的 exit status 1 或 EOF。
func wrapTimeoutErr(ctx context.Context, timeout time.Duration, err error) error {
	if err != nil && ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("SSH 操作超时（%s）", timeout)
	}
	return err
}

// shellQuote 使用 POSIX 单引号转义字符串，确保远端 sh/bash 原样解析。
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Wrap 在注入 SSH_ASKPASS 密码环境后执行外部命令（如 ssh、scp、sftp、rsync、git），并原样透传标准流与退出码。
func Wrap(ctx context.Context, passEnv, selfExe string, command []string, stdin io.Reader, stdout, stderr io.Writer, logger *logx.Logger) (int, error) {
	if strings.TrimSpace(passEnv) == "" {
		return 2, errors.New("lpt ssh wrap 必须通过 --pass-env 指定密码环境变量名")
	}
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return 2, errors.New("lpt ssh wrap 缺少要执行的外部命令")
	}
	env, err := buildAskpassEnv(os.Environ(), passEnv, selfExe)
	if err != nil {
		if logger != nil {
			logger.Info("ssh.wrap_failed", "构造 SSH_ASKPASS 环境失败", map[string]any{
				"pass_env": passEnv,
				"command":  command[0],
				"error":    err.Error(),
			})
		}
		return 1, err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Env = env
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if logger != nil {
		logger.Info("ssh.wrap_start", "以 SSH_ASKPASS 包装方式启动外部命令", map[string]any{
			"pass_env": passEnv,
			"command":  command[0],
			"argc":     len(command) - 1,
		})
	}
	err = cmd.Run()
	code := exitCodeFromErr(err)
	if err != nil {
		if logger != nil {
			logger.Info("ssh.wrap_exit", "包装外部命令返回非零状态", map[string]any{
				"pass_env":  passEnv,
				"command":   command[0],
				"exit_code": code,
				"error":     err.Error(),
			})
		}
		// 若为子进程正常返回非零退出码，交由上层直接透传退出码而不再重复打印错误。
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return code, nil
		}
		return code, err
	}
	if logger != nil {
		logger.Info("ssh.wrap_ok", "包装外部命令执行成功", map[string]any{
			"pass_env": passEnv,
			"command":  command[0],
		})
	}
	return 0, nil
}
