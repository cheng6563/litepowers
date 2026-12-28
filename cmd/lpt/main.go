package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/daemon"
	"github.com/cheng6563/litepowers/internal/guard"
	"github.com/cheng6563/litepowers/internal/logx"
	"github.com/cheng6563/litepowers/internal/mem"
	"github.com/cheng6563/litepowers/internal/setup"
	"github.com/cheng6563/litepowers/internal/sshx"
	"github.com/cheng6563/litepowers/internal/tavily"
	"github.com/cheng6563/litepowers/internal/trash"
	"github.com/cheng6563/litepowers/internal/worktree"
)

// Version 在构建时通过 -ldflags "-X main.Version=..." 注入。
var Version = "dev"

type globalOpts struct {
	configPath string
	noDaemon   bool
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func main() {
	os.Exit(runWithStdin(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	return runWithStdin(args, os.Stdin, stdout, stderr)
}

func runWithStdin(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if handled, code := sshx.HandleAskpass(args, stdout, stderr); handled {
		return code
	}
	opts, rest, err := extractGlobalFlags(args)
	if err != nil {
		fmt.Fprintf(stderr, "参数错误：%v\n", err)
		return 2
	}
	if len(rest) == 0 || rest[0] == "-h" || rest[0] == "--help" || rest[0] == "help" {
		printRootUsage(stdout)
		return 0
	}

	sub := rest[0]
	subArgs := rest[1:]
	if sub == "version" || sub == "--version" || sub == "-v" {
		fmt.Fprintf(stdout, "lpt %s\n", Version)
		return 0
	}

	switch sub {
	case "trash":
		return runTrash(subArgs, opts, stdout, stderr)
	case "tavily":
		return runTavily(subArgs, opts, stdout, stderr)
	case "mem":
		return runMem(subArgs, opts, stdout, stderr)
	case "hook":
		return runHook(subArgs, stdin, stdout, stderr)
	case "setup":
		return runSetup(subArgs, opts, stdout, stderr)
	case "worktree":
		return runWorktree(subArgs, opts, stdout, stderr)
	case "ssh":
		return runSSH(subArgs, opts, stdin, stdout, stderr)
	case "daemon":
		return runDaemon(subArgs, opts, stdout, stderr)
	case "config":
		return runConfig(subArgs, opts, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "未知子命令：%s（运行 lpt --help 查看用法）\n", sub)
		return 2
	}
}

// extractGlobalFlags 在 -- 之前提取全局选项（--config、--no-daemon），支持前置或后置写法。
func extractGlobalFlags(args []string) (globalOpts, []string, error) {
	var opts globalOpts
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		switch {
		case a == "--no-daemon":
			opts.noDaemon = true
		case a == "--config":
			if i+1 >= len(args) {
				return opts, nil, errors.New("--config 缺少路径参数")
			}
			opts.configPath = args[i+1]
			i++
		case strings.HasPrefix(a, "--config="):
			opts.configPath = strings.TrimPrefix(a, "--config=")
		default:
			rest = append(rest, a)
		}
	}
	return opts, rest, nil
}

// reorderFlags 允许位置参数与 flag 任意混排，并保留 -- 之后的原样位置参数（如 `-foo` 文件名）。
func reorderFlags(args []string, valueFlags map[string]bool) []string {
	var flags, pos []string
	var afterDoubleDash []string
	hasDoubleDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			hasDoubleDash = true
			afterDoubleDash = append(afterDoubleDash, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			if !strings.Contains(a, "=") {
				name := strings.TrimLeft(a, "-")
				if valueFlags[name] && i+1 < len(args) {
					i++
					flags = append(flags, args[i])
				}
			}
			continue
		}
		pos = append(pos, a)
	}
	out := append(flags, pos...)
	if hasDoubleDash {
		out = append(out, "--")
		out = append(out, afterDoubleDash...)
	}
	return out
}

func hasHelpFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

func loadConfigOrPrint(opts globalOpts, stderr io.Writer) (*config.Config, *logx.Logger, bool) {
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		fmt.Fprintf(stderr, "加载配置失败：%v\n", err)
		return nil, nil, false
	}
	return cfg, logx.New(cfg.Mem.CacheDir), true
}

func writeJSONOut(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return 1
	}
	return 0
}

func printRootUsage(w io.Writer) {
	fmt.Fprint(w, `lpt - litepowers 跨平台命令行工具箱

用法:
  lpt [--config <lpt.toml>] [--no-daemon] <命令> [参数...]

命令:
  trash <path...>            将文件、目录或符号链接安全移入系统回收站
  tavily search|extract ...  网页搜索与正文抓取（走主配置统一代理与多 Key 轮询）
  mem search|read|sessions|export|status|sync 跨 Agent 历史检索与会话加载（自动懒启动 daemon）
  hook safe-deletion [--agy] PreToolUse 安全删除守卫（读取 stdin JSON 返回决策）
  setup [--dry-run] [--proxy ...] 补齐通用工具（Windows Scoop/CLI）、导出技能到 ~/.agents/skills 并输出接入指引
  worktree locate|create|verify|remove 跨平台 Git worktree 定位、创建、归属校验与安全清理
  ssh exec|cp|sync|wrap ...  SSH 远端执行、流式拷贝、增量同步与密码注入（适配 PowerShell here-string）
  daemon status|stop|run     查看或控制本地懒启动守护进程
  config path|show           查看当前命中的就地 lpt.toml 与脱敏配置
  version                    显示版本号
`)
}

func runTrash(args []string, opts globalOpts, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("lpt trash", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "以 JSON 格式输出结果")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	paths := fs.Args()
	if len(paths) == 0 {
		fmt.Fprintln(stderr, "用法：lpt trash [--json] [--] <path1> [path2 ...]")
		return 2
	}
	// trash 不依赖网络/索引配置；即使 lpt.toml 损坏也降级默认日志目录，确保安全删除始终可用。
	cacheDir := config.DefaultCacheDirOnly()
	if cfg, err := config.Load(opts.configPath); err == nil {
		cacheDir = cfg.Mem.CacheDir
	}
	res := trash.Move(paths, logx.New(cacheDir))
	if *asJSON {
		_ = writeJSONOut(stdout, res)
		return res.ExitCode
	}
	for _, r := range res.Results {
		tag := "[OK]"
		if !r.OK {
			tag = "[FAIL]"
		}
		fmt.Fprintf(stdout, "%s %s: %s\n", tag, r.Path, r.Message)
	}
	return res.ExitCode
}

func runTavily(args []string, opts globalOpts, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, `用法:
  lpt tavily search <query> [--depth basic|advanced] [--max 5] [--topic general|news] [--no-answer] [--raw]
  lpt tavily extract <url1> [url2 ...]
`)
		return 0
	}
	switch args[0] {
	case "search":
		fs := flag.NewFlagSet("lpt tavily search", flag.ContinueOnError)
		fs.SetOutput(stderr)
		depth := fs.String("depth", "basic", "搜索深度：basic 或 advanced")
		maxRes := fs.Int("max", 5, "结果条数（1-10）")
		topic := fs.String("topic", "general", "主题：general 或 news")
		noAnswer := fs.Bool("no-answer", false, "不返回摘要回答")
		raw := fs.Bool("raw", false, "包含原始网页正文")
		if err := fs.Parse(reorderFlags(args[1:], map[string]bool{"depth": true, "max": true, "topic": true})); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		query := strings.TrimSpace(strings.Join(fs.Args(), " "))
		if query == "" {
			fmt.Fprintln(stderr, "用法：lpt tavily search <query> [--depth basic|advanced] [--max 5] [--topic general|news] [--no-answer] [--raw]")
			return 2
		}
		cfg, logger, ok := loadConfigOrPrint(opts, stderr)
		if !ok {
			return 1
		}
		client, err := tavily.NewClient(cfg, logger)
		if err != nil {
			fmt.Fprintf(stderr, "初始化 Tavily 客户端失败：%v\n", err)
			return 1
		}
		res, err := client.Search(context.Background(), tavily.SearchRequest{
			Query:             query,
			SearchDepth:       *depth,
			MaxResults:        *maxRes,
			IncludeAnswer:     !*noAnswer,
			IncludeRawContent: *raw,
			Topic:             *topic,
		})
		if err != nil {
			fmt.Fprintf(stderr, "Tavily 搜索失败：%v\n", err)
			return 1
		}
		return writeJSONOut(stdout, res)

	case "extract":
		fs := flag.NewFlagSet("lpt tavily extract", flag.ContinueOnError)
		fs.SetOutput(stderr)
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		urls := fs.Args()
		if len(urls) == 0 {
			fmt.Fprintln(stderr, "用法：lpt tavily extract <url1> [url2 ...]")
			return 2
		}
		cfg, logger, ok := loadConfigOrPrint(opts, stderr)
		if !ok {
			return 1
		}
		client, err := tavily.NewClient(cfg, logger)
		if err != nil {
			fmt.Fprintf(stderr, "初始化 Tavily 客户端失败：%v\n", err)
			return 1
		}
		res, err := client.Extract(context.Background(), urls)
		if err != nil {
			fmt.Fprintf(stderr, "Tavily 抓取失败：%v\n", err)
			return 1
		}
		return writeJSONOut(stdout, res)

	default:
		fmt.Fprintf(stderr, "未知 tavily 子命令：%s（支持 search、extract）\n", args[0])
		return 2
	}
}

func runMem(args []string, opts globalOpts, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, `用法:
  lpt mem search <query> [--limit 8] [--agent pi|codex|claude|antigravity|dsh] [--kind all|memory|session|tool] [--tool ...] [--project ...] [--session ...] [--after YYYY-MM-DD] [--before YYYY-MM-DD]
  lpt mem read <id> [--query ...] [--offset N] [--around 0-5] [--max-chars 4000] [--no-fold]
  lpt mem sessions [--agent codex|pi|claude|antigravity|dsh] [--project ...] [--limit 20] [--root <dir>]...
  lpt mem export <source> [--agent ...] [--scope latest|segments|full] [--format text|raw] [--output-dir <dir>] [--leaf <id>] [--root <dir>]...
  lpt mem status
  lpt mem sync [--rebuild]
`)
		return 0
	}

	callOrFallback := func(cfg *config.Config, logger *logx.Logger, longOp bool, method, path string, reqBody, out any, local func(*mem.Service) error) error {
		if !opts.noDaemon {
			client := daemon.NewClient(cfg, opts.configPath, logger)
			var err error
			if longOp {
				err = client.CallLong(context.Background(), method, path, reqBody, out)
			} else {
				err = client.Call(context.Background(), method, path, reqBody, out)
			}
			if err == nil {
				return nil
			}
			if !errors.Is(err, daemon.ErrUnavailable) {
				return err
			}
			logger.Info("mem.daemon.fallback", "守护进程不可用，降级为本地直连索引", map[string]any{"error": err.Error()})
		}
		svc, err := mem.OpenService(cfg.Mem, logger)
		if err != nil {
			return err
		}
		defer svc.Close()
		return local(svc)
	}

	switch args[0] {
	case "search":
		fs := flag.NewFlagSet("lpt mem search", flag.ContinueOnError)
		fs.SetOutput(stderr)
		limit := fs.Int("limit", 8, "返回条数上限（1-20）")
		agent := fs.String("agent", "", "限定 Agent")
		kind := fs.String("kind", "all", "类型：all/memory/session/tool")
		tool := fs.String("tool", "", "按工具名过滤")
		project := fs.String("project", "", "按项目路径过滤")
		session := fs.String("session", "", "按会话 ID 过滤")
		after := fs.String("after", "", "最早日期 YYYY-MM-DD")
		before := fs.String("before", "", "最晚日期 YYYY-MM-DD")
		valFlags := map[string]bool{
			"limit": true, "agent": true, "kind": true, "tool": true,
			"project": true, "session": true, "after": true, "before": true,
		}
		if err := fs.Parse(reorderFlags(args[1:], valFlags)); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		query := strings.TrimSpace(strings.Join(fs.Args(), " "))
		if query == "" {
			fmt.Fprintln(stderr, "用法：lpt mem search <query> [--agent ...] [--kind ...] [--limit 8]")
			return 2
		}
		cfg, logger, ok := loadConfigOrPrint(opts, stderr)
		if !ok {
			return 1
		}
		req := mem.SearchOptions{
			Query:   query,
			Limit:   *limit,
			Agent:   *agent,
			Kind:    *kind,
			Tool:    *tool,
			Project: *project,
			Session: *session,
			After:   *after,
			Before:  *before,
		}
		var resp mem.SearchResponse
		err := callOrFallback(cfg, logger, false, http.MethodPost, "/mem/search", req, &resp, func(svc *mem.Service) error {
			r, err := svc.Search(req)
			if err != nil {
				return err
			}
			resp = *r
			return nil
		})
		if err != nil {
			fmt.Fprintf(stderr, "检索失败：%v\n", err)
			return 1
		}
		return writeJSONOut(stdout, resp)

	case "read":
		fs := flag.NewFlagSet("lpt mem read", flag.ContinueOnError)
		fs.SetOutput(stderr)
		query := fs.String("query", "", "在正文内定位关键词")
		offset := fs.Int("offset", -1, "起始字符偏移")
		around := fs.Int("around", 0, "同会话前后相邻片段数（0-5）")
		maxChars := fs.Int("max-chars", 4000, "单页最大字符数（1-12000）")
		noFold := fs.Bool("no-fold", false, "禁用超长代码块折叠，返回原始内容")
		valFlags := map[string]bool{"query": true, "offset": true, "around": true, "max-chars": true}
		if err := fs.Parse(reorderFlags(args[1:], valFlags)); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if fs.NArg() != 1 {
			fmt.Fprintln(stderr, "用法：lpt mem read <id> [--query ...] [--offset N] [--around 0-5] [--max-chars 4000] [--no-fold]")
			return 2
		}
		cfg, logger, ok := loadConfigOrPrint(opts, stderr)
		if !ok {
			return 1
		}
		foldCode := !*noFold
		req := mem.ReadOptions{
			ID:       fs.Arg(0),
			Query:    *query,
			Around:   *around,
			MaxChars: *maxChars,
			FoldCode: &foldCode,
		}
		if *offset >= 0 {
			v := *offset
			req.Offset = &v
		}
		var resp mem.ReadResult
		err := callOrFallback(cfg, logger, false, http.MethodPost, "/mem/read", req, &resp, func(svc *mem.Service) error {
			r, err := svc.Read(req)
			if err != nil {
				return err
			}
			resp = *r
			return nil
		})
		if err != nil {
			fmt.Fprintf(stderr, "读取失败：%v\n", err)
			return 1
		}
		return writeJSONOut(stdout, resp)

	case "sessions":
		fs := flag.NewFlagSet("lpt mem sessions", flag.ContinueOnError)
		fs.SetOutput(stderr)
		agent := fs.String("agent", "", "限定 Agent：codex/pi/claude/antigravity/dsh")
		project := fs.String("project", "", "项目路径子串过滤（忽略大小写）")
		limit := fs.Int("limit", 20, "返回条数上限（必须为正数）")
		var roots stringSliceFlag
		fs.Var(&roots, "root", "覆盖默认会话根目录（可重复指定）")
		valFlags := map[string]bool{"agent": true, "project": true, "limit": true, "root": true}
		if err := fs.Parse(reorderFlags(args[1:], valFlags)); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if *limit < 1 {
			fmt.Fprintln(stderr, "参数错误：--limit 必须大于 0")
			return 2
		}
		configured, logger, ok := loadSessionContext(opts, stderr)
		if !ok {
			return 1
		}
		res, err := mem.ListSessions(mem.ListSessionsOptions{
			Agent:   *agent,
			Project: *project,
			Limit:   *limit,
			Roots:   roots,
		}, configured, logger)
		if err != nil {
			fmt.Fprintf(stderr, "列举会话失败：%v\n", err)
			return 1
		}
		return writeJSONOut(stdout, res)

	case "export":
		fs := flag.NewFlagSet("lpt mem export", flag.ContinueOnError)
		fs.SetOutput(stderr)
		agent := fs.String("agent", "", "限定 Agent：codex/pi/claude/antigravity/dsh")
		scope := fs.String("scope", "latest", "导出范围：latest（最新压缩后上下文）、segments（当前分支历次压缩段）或 full（完整文件，Codex 回滚需用）")
		format := fs.String("format", "text", "导出格式：text 或 raw")
		outputDir := fs.String("output-dir", "", "导出目录的父目录（默认系统临时目录）")
		leaf := fs.String("leaf", "", "指定 Pi entry ID 或 Claude UUID 分支叶子")
		var roots stringSliceFlag
		fs.Var(&roots, "root", "覆盖默认会话根目录（可重复指定）")
		valFlags := map[string]bool{
			"agent": true, "scope": true, "format": true,
			"output-dir": true, "leaf": true, "root": true,
		}
		if err := fs.Parse(reorderFlags(args[1:], valFlags)); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if fs.NArg() != 1 {
			fmt.Fprintln(stderr, "用法：lpt mem export <路径|ID|codex://threads/ID|conversation://ID> [--agent ...] [--scope latest|segments|full] [--format text|raw] [--output-dir <dir>] [--leaf <id>] [--root <dir>]...")
			return 2
		}
		configured, logger, ok := loadSessionContext(opts, stderr)
		if !ok {
			return 1
		}
		res, err := mem.ExportSession(mem.ExportOptions{
			Source:    fs.Arg(0),
			Agent:     *agent,
			Scope:     *scope,
			Format:    *format,
			OutputDir: *outputDir,
			Leaf:      *leaf,
			Roots:     roots,
		}, configured, logger)
		if err != nil {
			fmt.Fprintf(stderr, "导出会话失败：%v\n", err)
			return 1
		}
		return writeJSONOut(stdout, res)

	case "status":
		if hasHelpFlag(args[1:]) {
			fmt.Fprintln(stdout, "用法：lpt mem status（查看跨 Agent 历史索引库与扫描进度）")
			return 0
		}
		cfg, logger, ok := loadConfigOrPrint(opts, stderr)
		if !ok {
			return 1
		}
		var resp mem.ServiceStatus
		err := callOrFallback(cfg, logger, false, http.MethodGet, "/mem/status", nil, &resp, func(svc *mem.Service) error {
			r, err := svc.Status()
			if err != nil {
				return err
			}
			resp = *r
			return nil
		})
		if err != nil {
			fmt.Fprintf(stderr, "查询状态失败：%v\n", err)
			return 1
		}
		return writeJSONOut(stdout, resp)

	case "sync":
		fs := flag.NewFlagSet("lpt mem sync", flag.ContinueOnError)
		fs.SetOutput(stderr)
		rebuild := fs.Bool("rebuild", false, "清空索引库后全量重建")
		if err := fs.Parse(reorderFlags(args[1:], nil)); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		cfg, logger, ok := loadConfigOrPrint(opts, stderr)
		if !ok {
			return 1
		}
		var resp mem.ServiceStatus
		req := map[string]bool{"rebuild": *rebuild}
		err := callOrFallback(cfg, logger, true, http.MethodPost, "/mem/sync", req, &resp, func(svc *mem.Service) error {
			r, err := svc.SyncNow(*rebuild)
			if err != nil {
				return err
			}
			resp = *r
			return nil
		})
		if err != nil {
			fmt.Fprintf(stderr, "同步索引失败：%v\n", err)
			return 1
		}
		return writeJSONOut(stdout, resp)

	default:
		fmt.Fprintf(stderr, "未知 mem 子命令：%s（支持 search、read、sessions、export、status、sync）\n", args[0])
		return 2
	}
}

// loadSessionContext 加载会话列举/导出所需根目录与日志器；未显式指定 --config 或 LPT_CONFIG 时配置损坏自动降级默认根目录。
func loadSessionContext(opts globalOpts, stderr io.Writer) ([]config.RootSpec, *logx.Logger, bool) {
	if opts.configPath != "" || strings.TrimSpace(os.Getenv("LPT_CONFIG")) != "" {
		cfg, logger, ok := loadConfigOrPrint(opts, stderr)
		if !ok {
			return nil, nil, false
		}
		return cfg.Mem.Roots, logger, true
	}
	if cfg, err := config.Load(""); err == nil {
		return cfg.Mem.Roots, logx.New(cfg.Mem.CacheDir), true
	}
	return nil, logx.New(config.DefaultCacheDirOnly()), true
}

func runHook(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, `用法:
  lpt hook safe-deletion [--agy] [--windows]
`)
		return 0
	}
	switch args[0] {
	case "safe-deletion":
		fs := flag.NewFlagSet("lpt hook safe-deletion", flag.ContinueOnError)
		fs.SetOutput(stderr)
		agy := fs.Bool("agy", false, "使用 Antigravity PreToolUse JSON 协议")
		forceWin := fs.Bool("windows", false, "在非 Windows 平台上也强制启用 Windows PowerShell 守卫规则")
		if err := fs.Parse(reorderFlags(args[1:], nil)); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		return guard.RunSafeDeletion(stdin, stdout, stderr, guard.Options{
			AgyMode:      *agy,
			ForceWindows: *forceWin,
		})
	default:
		fmt.Fprintf(stderr, "未知 hook 子命令：%s（支持 safe-deletion）\n", args[0])
		return 2
	}
}

func runDaemon(args []string, opts globalOpts, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, "用法：lpt daemon status | stop | run\n")
		return 0
	}
	if hasHelpFlag(args[1:]) {
		fmt.Fprintf(stdout, "用法：lpt daemon %s\n", args[0])
		return 0
	}
	cfg, logger, ok := loadConfigOrPrint(opts, stderr)
	if !ok {
		return 1
	}
	client := daemon.NewClient(cfg, opts.configPath, logger)
	switch args[0] {
	case "run":
		if err := daemon.Run(cfg, logger); err != nil {
			fmt.Fprintf(stderr, "守护进程运行失败：%v\n", err)
			return 1
		}
		return 0
	case "status":
		info, err := client.Health(context.Background())
		if err != nil {
			return writeJSONOut(stdout, daemon.HealthInfo{
				Running:    false,
				Endpoint:   daemon.Endpoint(cfg),
				ConfigPath: cfg.Path,
			})
		}
		return writeJSONOut(stdout, info)
	case "stop":
		stopped, err := client.Stop(context.Background())
		if err != nil {
			fmt.Fprintf(stderr, "停止守护进程失败：%v\n", err)
			return 1
		}
		return writeJSONOut(stdout, map[string]any{"stopped": stopped, "endpoint": daemon.Endpoint(cfg)})
	default:
		fmt.Fprintf(stderr, "未知 daemon 子命令：%s（支持 status、stop、run）\n", args[0])
		return 2
	}
}

func runConfig(args []string, opts globalOpts, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, "用法：lpt config path | show\n")
		return 0
	}
	if hasHelpFlag(args[1:]) {
		fmt.Fprintf(stdout, "用法：lpt config %s\n", args[0])
		return 0
	}
	cfg, _, ok := loadConfigOrPrint(opts, stderr)
	if !ok {
		return 1
	}
	switch args[0] {
	case "path":
		if cfg.Loaded {
			fmt.Fprintln(stdout, cfg.Path)
		} else {
			fmt.Fprintln(stdout, "(未加载 lpt.toml，当前使用默认值；可复制 lpt.toml.example 为 lpt.toml)")
		}
		return 0
	case "show":
		return writeJSONOut(stdout, cfg.Sanitized())
	default:
		fmt.Fprintf(stderr, "未知 config 子命令：%s（支持 path、show）\n", args[0])
		return 2
	}
}

func runSetup(args []string, opts globalOpts, stdout, stderr io.Writer) int {
	if hasHelpFlag(args) {
		fmt.Fprint(stdout, `用法:
  lpt setup [--dry-run] [--json] [--no-assets] [--skills-dir <dir>] [--prompt-local-dir <dir>] [--proxy <url|direct>] [--packages <pkg1,pkg2>] [--force] [--run-as-admin]

说明:
  1. Windows 下通过代理补齐 Scoop 与常用 CLI 工具（默认：ripgrep、fd、jq、python），并将同款代理持久化写入 scoop config proxy。
  2. 将 5 个通用技能部署到 ~/.agents/skills（若检测到已由嵌套技能包托管则自动跳过）。
  3. 定位主提示词并按需合并本机追加片段目录（默认 ~/.config/lpt/prompts 下的 local.md 与 <工具名>.md），输出路径与安全删除守卫 Hook 指引。
  代理优先顺序：--proxy > lpt.toml [network].proxy > HTTP_PROXY/HTTPS_PROXY。
`)
		return 0
	}
	fs := flag.NewFlagSet("lpt setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dryRun := fs.Bool("dry-run", false, "仅检测缺失依赖、技能状态与代理配置，不执行写入或安装")
	asJSON := fs.Bool("json", false, "以 JSON 格式输出结果")
	noAssets := fs.Bool("no-assets", false, "跳过 ~/.agents/skills 导出与接入指引，仅处理 Windows CLI 工具与代理")
	skillsDir := fs.String("skills-dir", "", "覆盖公共技能导出目录（默认 ~/.agents/skills）")
	promptLocalDir := fs.String("prompt-local-dir", "", "覆盖本机追加提示词目录（默认 ~/.config/lpt/prompts）")
	force := fs.Bool("force", false, "即使本机已检测到命令也通过 Scoop 强制安装")
	runAsAdmin := fs.Bool("run-as-admin", false, "强制为 Scoop 安装脚本附加 -RunAsAdmin")
	proxy := fs.String("proxy", "", "临时覆盖代理地址（示例：http://127.0.0.1:30808 或 direct）")
	var packages stringSliceFlag
	fs.Var(&packages, "packages", "指定要安装的 Scoop 包名，支持逗号分隔或重复传入（默认 ripgrep,fd,jq,python）")

	valueFlags := map[string]bool{"proxy": true, "packages": true, "skills-dir": true, "prompt-local-dir": true}
	if err := fs.Parse(reorderFlags(args, valueFlags)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if len(fs.Args()) > 0 {
		fmt.Fprintf(stderr, "不支持的位置参数：%s（请使用 --packages 指定包名）\n", strings.Join(fs.Args(), " "))
		return 2
	}

	cfg, logger, ok := loadConfigOrPrint(opts, stderr)
	if !ok {
		return 1
	}

	res, err := setup.Run(context.Background(), cfg, setup.Options{
		DryRun:         *dryRun,
		Force:          *force,
		RunAsAdmin:     *runAsAdmin,
		SkipAssets:     *noAssets,
		SkillsDir:      *skillsDir,
		PromptLocalDir: *promptLocalDir,
		Proxy:          *proxy,
		Packages:       packages,
	}, logger)
	if *asJSON {
		out := struct {
			setup.Result
			Error string `json:"error,omitempty"`
		}{Result: res}
		if err != nil {
			out.Error = err.Error()
		}
		_ = writeJSONOut(stdout, out)
		if err != nil {
			return 1
		}
		return 0
	}

	if err != nil && res.ScoopStatus == "" && res.SkillsStatus == "" {
		fmt.Fprintf(stderr, "安装失败：%v\n", err)
		return 1
	}

	proxyPart := ""
	if res.ProxyUsed != "" {
		if res.ProxyStatus != "" {
			proxyPart = fmt.Sprintf(" | 代理：%s (%s)", res.ProxyUsed, res.ProxyStatus)
		} else {
			proxyPart = fmt.Sprintf(" | 代理：%s", res.ProxyUsed)
		}
	}
	fmt.Fprintf(stdout, "平台：%s%s | Scoop：%s", res.Platform, proxyPart, res.ScoopStatus)
	if res.ScoopPath != "" {
		fmt.Fprintf(stdout, " (%s)", res.ScoopPath)
	}
	fmt.Fprintln(stdout)
	for _, t := range res.Tools {
		line := fmt.Sprintf("  - %-8s (%-7s): %s", t.Package, t.Command, t.Status)
		if t.Path != "" {
			line += " [" + t.Path + "]"
		}
		fmt.Fprintln(stdout, line)
	}
	if res.SkillsStatus != "" && res.SkillsStatus != "skipped" {
		fmt.Fprintf(stdout, "通用技能：%s (%s) -> [%s]\n", res.SkillsStatus, res.SkillsDir, strings.Join(res.Skills, ", "))
	}
	if res.ExtraSkillsStatus != "" && res.ExtraSkillsStatus != "skipped" {
		fmt.Fprintf(stdout, "扩展技能：%s (%s) -> [%s]\n", res.ExtraSkillsStatus, strings.Join(res.ExtraSkillsDirs, ", "), strings.Join(res.ExtraSkills, ", "))
	}
	if res.PromptPath != "" {
		fmt.Fprintf(stdout, "主提示词：%s (%s)\n", res.PromptPath, res.PromptSource)
	}
	if res.PromptLocalDir != "" {
		fmt.Fprintf(stdout, "本机追加提示词目录：%s\n", res.PromptLocalDir)
	}
	for _, pf := range res.PromptProfiles {
		fmt.Fprintf(stdout, "  - 提示词档位 %-12s (%s): %s\n", pf.Name, pf.Status, pf.OutputPath)
	}
	for _, note := range res.Notes {
		fmt.Fprintf(stdout, "提示：%s\n", note)
	}
	if len(res.Guide) > 0 {
		fmt.Fprintln(stdout, "\n后续接入指引（需按当前 Agent 工具手动配置或交给 Agent 按以下说明执行）：")
		for _, step := range res.Guide {
			fmt.Fprintf(stdout, "  %s\n", step)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "安装失败：%v\n", err)
		return 1
	}
	return 0
}

func runWorktree(args []string, opts globalOpts, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, `用法:
  lpt worktree locate <code-path>
  lpt worktree create <code-path> <branch> [--base <ref>] [--parent <dir>] [--no-fetch]
  lpt worktree verify <worktree> <code-path>
  lpt worktree remove <worktree> <code-path> [--force]

说明:
  跨平台 Git worktree 定位、创建、归属校验与清理。
  输出为 key=value 行；业务错误写 stderr（error=...）并返回退出码 1；
  remove 已注销但目录存在残留文件时返回退出码 3（status=removed_with_residue）。
`)
		return 0
	}

	// worktree 不依赖网络/索引配置；即使 lpt.toml 损坏也降级默认日志目录，确保始终可用。
	cacheDir := config.DefaultCacheDirOnly()
	if cfg, err := config.Load(opts.configPath); err == nil {
		cacheDir = cfg.Mem.CacheDir
	}
	logger := logx.New(cacheDir)

	emit := func(out worktree.Output) int {
		if out.ErrMsg != "" {
			fmt.Fprintf(stderr, "error=%s\n", out.ErrMsg)
			return out.ExitCode
		}
		out.WriteKV(stdout)
		return out.ExitCode
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "locate":
		if hasHelpFlag(rest) {
			fmt.Fprintln(stdout, "用法：lpt worktree locate <code-path>")
			return 0
		}
		if len(rest) != 1 {
			fmt.Fprintln(stderr, "error=usage: lpt worktree locate <code-path>")
			return 2
		}
		return emit(worktree.Locate(rest[0], logger))

	case "verify":
		if hasHelpFlag(rest) {
			fmt.Fprintln(stdout, "用法：lpt worktree verify <worktree> <code-path>")
			return 0
		}
		if len(rest) != 2 {
			fmt.Fprintln(stderr, "error=usage: lpt worktree verify <worktree> <code-path>")
			return 2
		}
		return emit(worktree.Verify(rest[0], rest[1], logger))

	case "create":
		if hasHelpFlag(rest) {
			fmt.Fprintln(stdout, "用法：lpt worktree create <code-path> <branch> [--base <ref>] [--parent <dir>] [--no-fetch]")
			return 0
		}
		fs := flag.NewFlagSet("lpt worktree create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		base := fs.String("base", "", "基线引用（默认 origin/master，无则 origin/main）")
		parent := fs.String("parent", "", "显式指定创建父目录")
		noFetch := fs.Bool("no-fetch", false, "跳过远端 fetch")
		valueFlags := map[string]bool{"base": true, "parent": true}
		if err := fs.Parse(reorderFlags(rest, valueFlags)); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		pos := fs.Args()
		if len(pos) != 2 {
			fmt.Fprintln(stderr, "error=usage: lpt worktree create <code-path> <branch> [--base <ref>] [--parent <dir>] [--no-fetch]")
			return 2
		}
		return emit(worktree.Create(pos[0], pos[1], worktree.CreateOptions{
			Base:    *base,
			Parent:  *parent,
			NoFetch: *noFetch,
		}, stderr, logger))

	case "remove":
		if hasHelpFlag(rest) {
			fmt.Fprintln(stdout, "用法：lpt worktree remove <worktree> <code-path> [--force]")
			return 0
		}
		fs := flag.NewFlagSet("lpt worktree remove", flag.ContinueOnError)
		fs.SetOutput(stderr)
		force := fs.Bool("force", false, "强制删除存在未提交改动的 worktree")
		if err := fs.Parse(reorderFlags(rest, nil)); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		pos := fs.Args()
		if len(pos) != 2 {
			fmt.Fprintln(stderr, "error=usage: lpt worktree remove <worktree> <code-path> [--force]")
			return 2
		}
		return emit(worktree.Remove(pos[0], pos[1], worktree.RemoveOptions{
			Force: *force,
		}, stderr, logger))

	default:
		fmt.Fprintf(stderr, "error=unknown worktree subcommand: %s (expected locate|create|verify|remove)\n", sub)
		return 2
	}
}
