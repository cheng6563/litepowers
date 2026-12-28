package sshx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/cheng6563/litepowers/internal/logx"
)

// ExecOptions 定义 lpt ssh exec 的执行参数。
type ExecOptions struct {
	CommonOptions
	Host         string   // 目标 SSH 主机或 ~/.ssh/config 别名
	Command      string   // -c 单行命令；留空时从 ScriptFile 或 Stdin 读取脚本
	ScriptFile   string   // -f 本地脚本文件路径
	Shell        string   // 脚本模式下远端解释器，默认 sh
	Args         []string // 传给远端脚本的位置参数（$1, $2, ...）
	NormalizeLF  bool     // 命令模式下是否也对 stdin 执行去 BOM 与 CRLF→LF 转换
	StdinIsTTY   bool     // 标记调用方 stdin 是否为交互终端，避免无输入时静默卡住
}

// normalizeScriptBytes 剥离可选 UTF-8 BOM 并将 CRLF/CR 规范化为 LF，适配 PowerShell here-string 与 Windows 脚本文件。
func normalizeScriptBytes(raw []byte) []byte {
	// 去除 UTF-8 BOM (EF BB BF)
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	raw = bytes.ReplaceAll(raw, []byte("\r"), []byte("\n"))
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		raw = append(raw, '\n')
	}
	return raw
}

// normalizeLFReader 流式去除可选 UTF-8 BOM 并将 CRLF 转为 LF（兼容跨分片边界的 \r\n）。
type normalizeLFReader struct {
	src        io.Reader
	checkedBOM bool
	pendingCR  bool
	pending    []byte
	eof        bool
}

func newNormalizeLFReader(r io.Reader) io.Reader {
	return &normalizeLFReader{src: r}
}

func (n *normalizeLFReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(n.pending) == 0 {
		if n.eof {
			return 0, io.EOF
		}
		buf := make([]byte, 32*1024)
		nr, err := n.src.Read(buf)
		if nr > 0 {
			chunk := buf[:nr]
			if !n.checkedBOM {
				n.checkedBOM = true
				chunk = bytes.TrimPrefix(chunk, []byte{0xEF, 0xBB, 0xBF})
			}
			if n.pendingCR {
				n.pendingCR = false
				if len(chunk) > 0 && chunk[0] == '\n' {
					// 上一分片结尾的 \r 与当前分片开头的 \n 构成 CRLF，丢弃 \r。
				} else {
					n.pending = append(n.pending, '\r')
				}
			}
			if len(chunk) > 0 && chunk[len(chunk)-1] == '\r' {
				n.pendingCR = true
				chunk = chunk[:len(chunk)-1]
			}
			chunk = bytes.ReplaceAll(chunk, []byte("\r\n"), []byte("\n"))
			n.pending = append(n.pending, chunk...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				n.eof = true
				if n.pendingCR {
					n.pendingCR = false
					n.pending = append(n.pending, '\r')
				}
				if len(n.pending) == 0 {
					return 0, io.EOF
				}
			} else {
				return 0, err
			}
		}
	}
	copied := copy(p, n.pending)
	n.pending = n.pending[copied:]
	return copied, nil
}

// buildRemoteScriptCmd 构造在远端通过 stdin 执行脚本的 shell 命令（支持 --arg 位置参数）。
func buildRemoteScriptCmd(shell string, args []string) string {
	sh := strings.TrimSpace(shell)
	if sh == "" {
		sh = "sh"
	}
	var b strings.Builder
	b.WriteString(shellQuote(sh))
	b.WriteString(" -s")
	if len(args) > 0 {
		b.WriteString(" --")
		for _, a := range args {
			b.WriteByte(' ')
			b.WriteString(shellQuote(a))
		}
	}
	return b.String()
}

// Exec 在远端 SSH 主机执行命令、本地脚本文件或经 PowerShell here-string 传入的脚本，并透传标准输出与退出码。
func Exec(ctx context.Context, opts ExecOptions, stdin io.Reader, stdout, stderr io.Writer, logger *logx.Logger) (int, error) {
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		return 2, errors.New("缺少远端主机参数")
	}
	hasCmd := strings.TrimSpace(opts.Command) != ""
	hasFile := strings.TrimSpace(opts.ScriptFile) != ""
	if hasCmd && hasFile {
		return 2, errors.New("-c 与 -f 不能同时指定")
	}

	var (
		mode      string
		remoteCmd string
		cmdStdin  io.Reader
	)

	switch {
	case hasCmd:
		mode = "command"
		remoteCmd = opts.Command
		if stdin != nil && !opts.StdinIsTTY {
			if opts.NormalizeLF {
				cmdStdin = newNormalizeLFReader(stdin)
			} else {
				cmdStdin = stdin
			}
		}
	case hasFile:
		mode = "script_file"
		raw, err := os.ReadFile(opts.ScriptFile)
		if err != nil {
			if logger != nil {
				logger.Info("ssh.exec_failed", "读取本地脚本文件失败", map[string]any{
					"host":        host,
					"script_file": opts.ScriptFile,
					"error":       err.Error(),
				})
			}
			return 1, fmt.Errorf("读取脚本文件失败：%w", err)
		}
		remoteCmd = buildRemoteScriptCmd(opts.Shell, opts.Args)
		cmdStdin = bytes.NewReader(normalizeScriptBytes(raw))
	default:
		mode = "stdin_script"
		if stdin == nil || opts.StdinIsTTY {
			return 2, errors.New("未提供 -c 命令或 -f 脚本文件，且标准输入未接入管道（PowerShell 可用 @' ... '@ | lpt ssh exec <host>）")
		}
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return 1, fmt.Errorf("读取标准输入脚本失败：%w", err)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return 2, errors.New("标准输入脚本内容为空")
		}
		remoteCmd = buildRemoteScriptCmd(opts.Shell, opts.Args)
		cmdStdin = bytes.NewReader(normalizeScriptBytes(raw))
	}

	runCtx, cancel := withOptionalTimeout(ctx, opts.Timeout)
	defer cancel()

	cmd, err := buildSSHCommand(runCtx, host, remoteCmd, opts.CommonOptions)
	if err != nil {
		if logger != nil {
			logger.Info("ssh.exec_failed", "构造 SSH 执行命令失败", map[string]any{
				"host":     host,
				"mode":     mode,
				"pass_env": opts.PassEnv,
				"error":    err.Error(),
			})
		}
		return 1, err
	}
	cmd.Stdin = cmdStdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if logger != nil {
		logger.Info("ssh.exec_start", "开始执行远端 SSH 任务", map[string]any{
			"host":        host,
			"mode":        mode,
			"shell":       opts.Shell,
			"script_file": opts.ScriptFile,
			"pass_env":    opts.PassEnv,
			"argc":        len(opts.Args),
		})
	}

	err = cmd.Run()
	code := exitCodeFromErr(err)
	if err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			if logger != nil {
				logger.Info("ssh.exec_timeout", "远端 SSH 执行超时", map[string]any{
					"host":    host,
					"mode":    mode,
					"timeout": opts.Timeout.String(),
				})
			}
			return 124, fmt.Errorf("远端执行超时（%s）", opts.Timeout)
		}
		if logger != nil {
			logger.Info("ssh.exec_exit", "远端 SSH 执行返回非零状态", map[string]any{
				"host":      host,
				"mode":      mode,
				"exit_code": code,
				"error":     err.Error(),
			})
		}
		var exitErr interface{ ExitCode() int }
		if errors.As(err, &exitErr) {
			return code, nil
		}
		return code, err
	}

	if logger != nil {
		logger.Info("ssh.exec_ok", "远端 SSH 执行完成", map[string]any{
			"host": host,
			"mode": mode,
		})
	}
	return 0, nil
}
