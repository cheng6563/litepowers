package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
	"github.com/cheng6563/litepowers/internal/sshx"
)

func runSSH(args []string, opts globalOpts, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printSSHUsage(stdout)
		return 0
	}

	// ssh 工具不依赖网络代理/索引配置；lpt.toml 损坏时降级默认日志目录，确保始终可用。
	cacheDir := config.DefaultCacheDirOnly()
	if cfg, err := config.Load(opts.configPath); err == nil {
		cacheDir = cfg.Mem.CacheDir
	}
	logger := logx.New(cacheDir)

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "exec":
		return runSSHExec(rest, stdin, stdout, stderr, logger)
	case "cp":
		return runSSHCp(rest, stdout, stderr, logger)
	case "sync":
		return runSSHSync(rest, stdout, stderr, logger)
	case "wrap":
		return runSSHWrap(rest, stdin, stdout, stderr, logger)
	default:
		fmt.Fprintf(stderr, "未知 ssh 子命令：%s（期望 exec|cp|sync|wrap）\n", sub)
		return 2
	}
}

func printSSHUsage(w io.Writer) {
	fmt.Fprint(w, `用法:
  lpt ssh exec [选项] <host> [-c '<cmd>' | -f <script> | <stdin>]
  lpt ssh cp   [选项] <src> <dst>
  lpt ssh sync [选项] <src> <dst>
  lpt ssh wrap --pass-env <VAR> [--] <command> [args...]

说明:
  复用本机 OpenSSH（自动继承 ~/.ssh/config、别名与 ProxyJump），支持非交互密码注入、
  PowerShell here-string 管道自动去 BOM 与 CRLF→LF、以及无远端 rsync 依赖的流式拷贝与增量同步。

PowerShell 示例:
  # 1. 多行脚本直接用单引号 here-string 管道喂入（零转义、自动 CRLF→LF）
  @'
  set -euo pipefail
  hostname && uptime
  '@ | lpt ssh exec myhost

  # 2. 结合 secret-loader 密码环境变量执行
  @'
  systemctl status nginx --no-pager
  '@ | & "$HOME/.agents/skills/secret-loader/bin/secret-loader.exe" --file '<secret.slenv>' '--' lpt ssh exec --pass-env YJH_ROOT_PASSWORD yjh

  # 3. 单行短命令用 -c 避开 PowerShell 吞 -- 问题
  lpt ssh exec myhost -c 'ls -la /var/log'

  # 4. 流式拷贝与增量同步（远端无需 rsync）
  lpt ssh cp --exclude .git --exclude node_modules ./dist myhost:/srv/app
  lpt ssh sync --dry-run --delete --exclude .git ./dist myhost:/srv/app
`)
}

type commonSSHFlags struct {
	port          *int
	portShort     *int
	identity      *string
	identityShort *string
	passEnv       *string
	strictHostKey *string
	sshOpts       stringSliceFlag
	timeout       *string
}

func registerCommonSSHFlags(fs *flag.FlagSet) *commonSSHFlags {
	cf := &commonSSHFlags{
		port:          fs.Int("port", 0, "远端 SSH 端口（0 表示沿用 ~/.ssh/config）"),
		portShort:     fs.Int("p", 0, "远端 SSH 端口（同 --port）"),
		identity:      fs.String("identity", "", "私钥文件路径（对应 ssh -i）"),
		identityShort: fs.String("i", "", "私钥文件路径（同 --identity）"),
		passEnv:       fs.String("pass-env", "", "密码或私钥口令所在的环境变量名（经 SSH_ASKPASS 注入）"),
		strictHostKey: fs.String("strict-host-key", "accept-new", "StrictHostKeyChecking 策略（默认 accept-new）"),
		timeout:       fs.String("timeout", "", "可选执行超时时间（如 60s、5m）"),
	}
	fs.Var(&cf.sshOpts, "ssh-opt", "额外传给 ssh -o 的选项（可重复）")
	return cf
}

func (cf *commonSSHFlags) toCommonOptions() (sshx.CommonOptions, error) {
	port := *cf.port
	if port == 0 && *cf.portShort != 0 {
		port = *cf.portShort
	}
	identity := strings.TrimSpace(*cf.identity)
	if identity == "" {
		identity = strings.TrimSpace(*cf.identityShort)
	}
	var timeout time.Duration
	if raw := strings.TrimSpace(*cf.timeout); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return sshx.CommonOptions{}, fmt.Errorf("非法 --timeout 参数：%q（示例：60s、5m）", raw)
		}
		timeout = d
	}
	return sshx.CommonOptions{
		Port:          port,
		Identity:      identity,
		PassEnv:       strings.TrimSpace(*cf.passEnv),
		StrictHostKey: strings.TrimSpace(*cf.strictHostKey),
		SSHOpts:       []string(cf.sshOpts),
		Timeout:       timeout,
	}, nil
}

func commonSSHValueFlags() map[string]bool {
	return map[string]bool{
		"port":            true,
		"p":               true,
		"identity":        true,
		"i":               true,
		"pass-env":        true,
		"strict-host-key": true,
		"ssh-opt":         true,
		"timeout":         true,
	}
}

func isReaderTTY(r io.Reader) bool {
	if r != os.Stdin {
		return false
	}
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func runSSHExec(args []string, stdin io.Reader, stdout, stderr io.Writer, logger *logx.Logger) int {
	if hasHelpFlag(args) {
		fmt.Fprint(stdout, `用法:
  lpt ssh exec [选项] <host> [-c '<cmd>' | -f <script>]

选项:
  -c <cmd>                 远端执行单行命令（stdin 默认二进制原样透传；加 --lf 可转 LF）
  -f <file>                读取本地脚本文件（自动去 BOM 与 CRLF→LF）经远端 shell -s 执行
  --shell <sh|bash>        脚本模式远端解释器（默认 sh）
  --arg <val>              传给远端脚本的位置参数 $1, $2...（可重复）
  --lf                     在 -c 模式下也对管道 stdin 执行去 BOM 与 CRLF→LF
  --pass-env <VAR>         密码或私钥口令所在环境变量名
  -p, --port <port>        远端 SSH 端口
  -i, --identity <file>    私钥路径
  --strict-host-key <val>  主机指纹策略（默认 accept-new）
  --ssh-opt <k=v>          追加 ssh -o 选项（可重复）
  --timeout <dur>          超时时间（如 60s、5m）

说明:
  不传 -c 与 -f 时，从标准输入管道读取脚本（适合 PowerShell @' ... '@ | lpt ssh exec <host>），
  自动去除 UTF-8 BOM 并将 CRLF 转为 LF 后交给远端 shell -s 执行。
`)
		return 0
	}

	fs := flag.NewFlagSet("lpt ssh exec", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerCommonSSHFlags(fs)
	cmdStr := fs.String("c", "", "远端单行命令")
	scriptFile := fs.String("f", "", "本地脚本文件路径")
	shellName := fs.String("shell", "sh", "脚本模式远端解释器（默认 sh）")
	normalizeLF := fs.Bool("lf", false, "命令模式下对 stdin 也执行 CRLF→LF")
	var scriptArgs stringSliceFlag
	fs.Var(&scriptArgs, "arg", "传给远端脚本的位置参数（可重复）")

	vf := commonSSHValueFlags()
	vf["c"] = true
	vf["f"] = true
	vf["shell"] = true
	vf["arg"] = true

	if err := fs.Parse(reorderFlags(args, vf)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	pos := fs.Args()
	if len(pos) != 1 {
		fmt.Fprintln(stderr, "用法：lpt ssh exec [选项] <host> [-c '<cmd>' | -f <script>]")
		return 2
	}

	common, err := cf.toCommonOptions()
	if err != nil {
		fmt.Fprintf(stderr, "参数错误：%v\n", err)
		return 2
	}

	code, err := sshx.Exec(context.Background(), sshx.ExecOptions{
		CommonOptions: common,
		Host:          pos[0],
		Command:       *cmdStr,
		ScriptFile:    *scriptFile,
		Shell:         *shellName,
		Args:          []string(scriptArgs),
		NormalizeLF:   *normalizeLF,
		StdinIsTTY:    isReaderTTY(stdin),
	}, stdin, stdout, stderr, logger)
	if err != nil {
		fmt.Fprintf(stderr, "执行失败：%v\n", err)
	}
	return code
}

func runSSHCp(args []string, stdout, stderr io.Writer, logger *logx.Logger) int {
	if hasHelpFlag(args) {
		fmt.Fprint(stdout, `用法:
  lpt ssh cp [选项] <src> <dst>

选项:
  --exclude <pattern>      排除文件或目录模式（可重复，如 .git、node_modules、*.log）
  --json                   以 JSON 格式输出传输摘要
  --pass-env <VAR>         密码或私钥口令所在环境变量名
  -p, --port <port>        远端 SSH 端口
  -i, --identity <file>    私钥路径
  --strict-host-key <val>  主机指纹策略（默认 accept-new）
  --ssh-opt <k=v>          追加 ssh -o 选项（可重复）
  --timeout <dur>          超时时间（如 5m）

说明:
  源与目标须一端为本地路径、另一端为 host:/remote/path。
  上传目录时，将源目录内容直接流式写入目标目录（例：lpt ssh cp ./dist host:/srv/app）。
`)
		return 0
	}

	fs := flag.NewFlagSet("lpt ssh cp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerCommonSSHFlags(fs)
	var excludes stringSliceFlag
	fs.Var(&excludes, "exclude", "排除规则（可重复）")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出结果")

	vf := commonSSHValueFlags()
	vf["exclude"] = true

	if err := fs.Parse(reorderFlags(args, vf)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	pos := fs.Args()
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "用法：lpt ssh cp [选项] <src> <dst>")
		return 2
	}

	common, err := cf.toCommonOptions()
	if err != nil {
		fmt.Fprintf(stderr, "参数错误：%v\n", err)
		return 2
	}

	res, err := sshx.Copy(context.Background(), sshx.CopyOptions{
		CommonOptions: common,
		Source:        pos[0],
		Dest:          pos[1],
		Excludes:      []string(excludes),
	}, logger)
	if err != nil {
		fmt.Fprintf(stderr, "传输失败：%v\n", err)
		return 1
	}
	if *asJSON {
		return writeJSONOut(stdout, res)
	}
	fmt.Fprintf(stdout, "[OK] %s %s -> %s（文件数：%d，字节数：%d）\n", res.Direction, res.Source, res.Dest, res.Files, res.Bytes)
	return 0
}

func runSSHSync(args []string, stdout, stderr io.Writer, logger *logx.Logger) int {
	if hasHelpFlag(args) {
		fmt.Fprint(stdout, `用法:
  lpt ssh sync [选项] <src> <dst>

选项:
  --exclude <pattern>      排除文件或目录模式（同步与 --delete 均遵守，可重复）
  --dry-run                仅预览差异计划，不写入或删除文件
  --delete                 删除目标目录中源端不存在的多余文件（不删除命中 --exclude 的文件）
  --checksum               按 SHA-256 比对内容差异（默认比对大小与修改时间）
  --json                   以 JSON 格式输出同步摘要
  --pass-env <VAR>         密码或私钥口令所在环境变量名
  -p, --port <port>        远端 SSH 端口
  -i, --identity <file>    私钥路径
  --strict-host-key <val>  主机指纹策略（默认 accept-new）
  --ssh-opt <k=v>          追加 ssh -o 选项（可重复）
  --timeout <dur>          超时时间（如 10m）

说明:
  仅扫描并流式传输差异文件，无需在 Windows 或远端安装 rsync。
`)
		return 0
	}

	fs := flag.NewFlagSet("lpt ssh sync", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cf := registerCommonSSHFlags(fs)
	var excludes stringSliceFlag
	fs.Var(&excludes, "exclude", "排除规则（可重复）")
	dryRun := fs.Bool("dry-run", false, "仅预览差异不写入")
	doDelete := fs.Bool("delete", false, "删除目标端多余文件")
	checksum := fs.Bool("checksum", false, "按 SHA-256 校验内容差异")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出结果")

	vf := commonSSHValueFlags()
	vf["exclude"] = true

	if err := fs.Parse(reorderFlags(args, vf)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	pos := fs.Args()
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "用法：lpt ssh sync [选项] <src> <dst>")
		return 2
	}

	common, err := cf.toCommonOptions()
	if err != nil {
		fmt.Fprintf(stderr, "参数错误：%v\n", err)
		return 2
	}

	res, err := sshx.Sync(context.Background(), sshx.SyncOptions{
		CommonOptions: common,
		Source:        pos[0],
		Dest:          pos[1],
		Excludes:      []string(excludes),
		DryRun:        *dryRun,
		Delete:        *doDelete,
		Checksum:      *checksum,
	}, logger)
	if err != nil {
		fmt.Fprintf(stderr, "同步失败：%v\n", err)
		return 1
	}
	if *asJSON {
		return writeJSONOut(stdout, res)
	}
	tag := "[OK]"
	if res.DryRun {
		tag = "[DRY-RUN]"
	}
	fmt.Fprintf(stdout, "%s %s %s -> %s（传输：%d，删除：%d，未变：%d，字节数：%d）\n",
		tag, res.Direction, res.Source, res.Dest, len(res.Transferred), len(res.Deleted), res.Unchanged, res.Bytes)
	for _, p := range res.Transferred {
		fmt.Fprintf(stdout, "  + %s\n", p)
	}
	for _, p := range res.Deleted {
		fmt.Fprintf(stdout, "  - %s\n", p)
	}
	return 0
}

func runSSHWrap(args []string, stdin io.Reader, stdout, stderr io.Writer, logger *logx.Logger) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, `用法:
  lpt ssh wrap --pass-env <VAR> [--] <command> [args...]

说明:
  为任意支持 OpenSSH SSH_ASKPASS 的外部命令（ssh、scp、sftp、rsync、git 等）注入密码认证环境，
  首条非选项参数起的所有参数原样透传给外部命令（PowerShell 下无需手写 '--'）。
`)
		return 0
	}

	// 只解析 wrap 自身前置选项，遇到第一个外部命令名即停止，避免截走被包装命令的 -p/-i 等参数。
	var passEnv string
	idx := 0
	for idx < len(args) {
		a := args[idx]
		if a == "--" {
			idx++
			break
		}
		if a == "-h" || a == "--help" {
			return runSSHWrap(nil, stdin, stdout, stderr, logger)
		}
		if a == "--pass-env" {
			if idx+1 >= len(args) {
				fmt.Fprintln(stderr, "参数错误：--pass-env 缺少环境变量名")
				return 2
			}
			passEnv = args[idx+1]
			idx += 2
			continue
		}
		if strings.HasPrefix(a, "--pass-env=") {
			passEnv = strings.TrimPrefix(a, "--pass-env=")
			idx++
			continue
		}
		if strings.HasPrefix(a, "-") {
			fmt.Fprintf(stderr, "未知 lpt ssh wrap 选项：%s\n", a)
			return 2
		}
		break
	}

	command := args[idx:]
	code, err := sshx.Wrap(context.Background(), passEnv, "", command, stdin, stdout, stderr, logger)
	if err != nil {
		fmt.Fprintf(stderr, "执行失败：%v\n", err)
	}
	return code
}
