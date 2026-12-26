package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
	"github.com/cheng6563/litepowers/internal/netx"
)

const (
	// DefaultScoopInstallURL 是 Scoop 官方安装脚本地址。
	DefaultScoopInstallURL = "https://get.scoop.sh"
	maxInstallScriptBytes  = 5 * 1024 * 1024
)

// ToolSpec 描述一个通过 Scoop 安装的命令行工具及其探测命令。
type ToolSpec struct {
	Package  string   // Scoop main bucket 中的包名
	Commands []string // 用于探测本机是否已安装的命令名
}

// DefaultTools 是 lpt setup 默认补齐的 Windows CLI 工具列表。
var DefaultTools = []ToolSpec{
	{Package: "ripgrep", Commands: []string{"rg"}},
	{Package: "fd", Commands: []string{"fd"}},
	{Package: "jq", Commands: []string{"jq"}},
	{Package: "python", Commands: []string{"python3"}},
}

// Options 控制内置安装器的运行行为。
type Options struct {
	DryRun     bool     // 仅探测现状与安装计划，不下载也不修改配置
	Force      bool     // 即使本机已检测到命令也通过 Scoop 强制安装
	RunAsAdmin bool     // 强制给 Scoop 安装脚本附加 -RunAsAdmin
	SkipAssets bool     // 跳过技能导出与主提示词定位，仅检查/补齐 Windows CLI 工具与 Scoop 代理
	Proxy      string   // 命令行显式指定的代理地址或 direct/none；留空则回退主配置与环境变量
	Packages       []string // 自定义要安装的包列表；留空时使用 DefaultTools
	SkillsDir       string   // 可选覆盖公共技能目录（默认 ~/.agents/skills）
	ExtraSkillsDirs []string // 可选追加扩展技能递归扫描根目录
	PromptLocalDir  string   // 可选覆盖本机追加提示词目录（默认 ~/.config/lpt/prompts）
	RepoDir         string   // 可选显式指定 litepowers 仓库目录
	InstallURL     string   // 可选覆盖安装脚本地址（默认 DefaultScoopInstallURL）
}

// PromptProfileResult 记录单个本机追加提示词档位的合并输出状态。
type PromptProfileResult struct {
	Name       string `json:"name"`        // 档位/工具名（取自 <name>.md 文件名）
	SourcePath string `json:"source_path"` // 本机追加片段文件路径
	OutputPath string `json:"output_path"` // 合并后的提示词输出路径
	Status     string `json:"status"`      // present | planned | written
}

// ToolResult 记录单个依赖工具的探测或安装结果。
type ToolResult struct {
	Package string `json:"package"`          // Scoop 包名
	Command string `json:"command"`          // 对应主命令名
	Status  string `json:"status"`           // present | planned | installed | skipped | failed
	Path    string `json:"path,omitempty"`   // 探测到的可执行路径
	Detail  string `json:"detail,omitempty"` // 补充说明
}

// Result 汇总一次 lpt setup 的工具安装、技能导出与接入指引结果。
type Result struct {
	Platform           string       `json:"platform"`
	DryRun             bool         `json:"dry_run"`
	ProxyUsed          string       `json:"proxy_used,omitempty"`           // 脱敏后的有效代理说明
	ProxyStatus        string       `json:"proxy_status,omitempty"`         // present | planned | updated | skipped
	ScoopStatus        string       `json:"scoop_status"`                   // present | planned | installed | skipped | failed
	ScoopPath          string       `json:"scoop_path,omitempty"`
	Tools              []ToolResult `json:"tools"`
	Missing            []string     `json:"missing,omitempty"`              // 尚未就绪的 Scoop 包名（含 scoop）
	Installed          []string     `json:"installed,omitempty"`            // 本次新安装的 Scoop 包名（含 scoop）
	SkillsDir          string                `json:"skills_dir,omitempty"`           // 公共技能目录（默认 ~/.agents/skills）
	SkillsStatus       string                `json:"skills_status,omitempty"`        // present | planned | exported | managed | skipped | failed
	Skills             []string              `json:"skills,omitempty"`               // 受管通用技能名称列表
	ExtraSkillsDirs    []string              `json:"extra_skills_dirs,omitempty"`    // 命中的扩展技能递归扫描根目录列表
	ExtraSkillsStatus  string                `json:"extra_skills_status,omitempty"`  // present | planned | linked | skipped | failed
	ExtraSkills        []string              `json:"extra_skills,omitempty"`         // 已引入或计划引入的扩展技能名称列表
	PromptPath         string                `json:"prompt_path,omitempty"`          // 基线主提示词绝对路径（不写入 ~/.agents/AGENTS.md）
	PromptSource       string                `json:"prompt_source,omitempty"`        // repo | exported | merged | planned
	PromptLocalDir     string                `json:"prompt_local_dir,omitempty"`     // 本机追加提示词目录（放 local.md 或 <name>.md）
	PromptProfiles     []PromptProfileResult `json:"prompt_profiles,omitempty"`      // 按本机 <name>.md 合并输出的档位提示词列表
	HookCommand        string                `json:"hook_command,omitempty"`         // 标准 PreToolUse 安全删除守卫命令
	HookCommandAgy     string                `json:"hook_command_agy,omitempty"`     // Antigravity 安全删除守卫命令
	ConfigTemplatePath string                `json:"config_template_path,omitempty"` // lpt.toml.example 路径
	Guide              []string              `json:"guide,omitempty"`                // 面向人类与任意 Agent 的手动接入指引
	Notes              []string              `json:"notes,omitempty"`
}

// envDeps 封装外部系统调用，便于单元测试隔离。
type envDeps struct {
	goos            string
	homeDir         func() (string, error)
	defaultCacheDir func() string
	exePath         func() (string, error)
	getwd           func() (string, error)
	getenv          func(string) string
	environ         func() []string
	tempDir         func() string
	isAdmin         func() bool
	stat            func(string) (os.FileInfo, error)
	readFile        func(string) ([]byte, error)
	runCmd          func(ctx context.Context, name string, args []string, env []string) (string, error)
	downloadScript  func(ctx context.Context, scriptURL string, netCfg config.NetworkConfig) ([]byte, error)
	assets          fs.FS
}

func defaultDeps() envDeps {
	return envDeps{
		goos:            runtime.GOOS,
		homeDir:         os.UserHomeDir,
		defaultCacheDir: config.DefaultCacheDirOnly,
		exePath:         os.Executable,
		getwd:           os.Getwd,
		getenv:          os.Getenv,
		environ:         os.Environ,
		tempDir:         os.TempDir,
		isAdmin:         isCurrentProcessAdmin,
		stat:            os.Stat,
		readFile:        os.ReadFile,
		runCmd: func(ctx context.Context, name string, args []string, env []string) (string, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			if len(env) > 0 {
				cmd.Env = env
			}
			out, err := cmd.CombinedOutput()
			return strings.TrimSpace(string(out)), err
		},
		downloadScript: defaultDownloadScript,
		assets:         defaultEmbeddedAssets(),
	}
}

type resolvedProxy struct {
	raw          string // 规范化前的代理原始值（可能为空）
	direct       bool   // 是否强制直连
	installURL   string // 传给 install.ps1 -Proxy 与 Go HTTP Client 的完整代理 URL
	scoopConfig  string // 传给 scoop config proxy 的格式（无协议头，或 "none"）
	display      string // 脱敏后的展示值
	hasOverride  bool   // 是否需要显式覆盖 Scoop 代理配置
}

// Run 跨平台导出通用技能并输出接入指引，同时在 Windows 上补齐 Scoop、持久化代理与常用 CLI 工具。
func Run(ctx context.Context, cfg *config.Config, opts Options, logger *logx.Logger) (Result, error) {
	return runWithDeps(ctx, cfg, opts, logger, defaultDeps())
}

func runWithDeps(ctx context.Context, cfg *config.Config, opts Options, logger *logx.Logger, deps envDeps) (res Result, retErr error) {
	res = Result{
		Platform: deps.goos,
		DryRun:   opts.DryRun,
	}
	if deps.assets == nil {
		deps.assets = defaultEmbeddedAssets()
	}
	if deps.getenv == nil {
		deps.getenv = func(string) string { return "" }
	}

	// 前置完成跨平台参数校验（在任何磁盘写入之前），避免非法参数半途污染目录或跨平台行为不一致。
	specs, err := resolveToolSpecs(opts.Packages)
	if err != nil {
		return res, err
	}
	netCfg := config.NetworkConfig{TimeoutSec: 60}
	if cfg != nil {
		netCfg = cfg.Network
	}
	var proxyInfo resolvedProxy
	if deps.goos == "windows" || strings.TrimSpace(opts.Proxy) != "" {
		proxyInfo, err = resolveProxy(opts.Proxy, netCfg, deps.getenv)
		if err != nil {
			return res, err
		}
		res.ProxyUsed = proxyInfo.display
	}

	home := ""
	if deps.homeDir != nil {
		var hErr error
		home, hErr = deps.homeDir()
		if hErr != nil {
			return res, fmt.Errorf("获取用户主目录失败: %w", hErr)
		}
	}
	exePath := ""
	if deps.exePath != nil {
		if p, err := deps.exePath(); err == nil {
			exePath = p
		}
	}
	cwd := ""
	if deps.getwd != nil {
		if d, err := deps.getwd(); err == nil {
			cwd = d
		}
	}
	res.HookCommand = formatHookCommand(exePath, false)
	res.HookCommandAgy = formatHookCommand(exePath, true)

	cacheDir := ""
	if cfg != nil && strings.TrimSpace(cfg.Mem.CacheDir) != "" {
		cacheDir = cfg.Mem.CacheDir
	} else if deps.defaultCacheDir != nil {
		cacheDir = deps.defaultCacheDir()
	} else if home != "" {
		cacheDir = filepath.Join(home, ".cache", "lpt")
	}

	// 先完成通用资产部署与主提示词位置定位（全平台适用；--no-assets 时跳过）。
	if opts.SkipAssets {
		res.SkillsStatus = "skipped"
		res.ExtraSkillsStatus = "skipped"
	} else {
		skillsDir := strings.TrimSpace(opts.SkillsDir)
		if skillsDir == "" && home != "" {
			skillsDir = filepath.Join(home, ".agents", "skills")
		}
		res.SkillsDir = skillsDir
		if skillsDir != "" {
			st, skillNames, skillNotes, sErr := syncSkills(skillsDir, opts.DryRun, deps.assets, logger)
			res.SkillsStatus = st
			res.Skills = skillNames
			res.Notes = append(res.Notes, skillNotes...)
			if sErr != nil {
				return res, sErr
			}

			detectedRepo := detectLitepowersRepo(opts.RepoDir, exePath, cwd)
			extraRoots := resolveExtraSkillsDirs(opts.ExtraSkillsDirs, cfg, detectedRepo, home)
			if len(extraRoots) > 0 {
				res.ExtraSkillsDirs = make([]string, 0, len(extraRoots))
				for _, r := range extraRoots {
					res.ExtraSkillsDirs = append(res.ExtraSkillsDirs, filepath.ToSlash(r))
				}
				est, extraNames, extraNotes, eErr := syncExtraSkills(skillsDir, extraRoots, skillNames, opts.DryRun, logger)
				res.ExtraSkillsStatus = est
				res.ExtraSkills = extraNames
				res.Notes = append(res.Notes, extraNotes...)
				if eErr != nil {
					return res, eErr
				}
			} else {
				res.ExtraSkillsStatus = "skipped"
			}
		} else {
			res.SkillsStatus = "skipped"
			res.ExtraSkillsStatus = "skipped"
		}

		promptLocalDir := resolvePromptLocalDir(opts.PromptLocalDir, cfg, home, deps.getenv)
		promptOut, pErr := resolvePrompts(opts.RepoDir, cacheDir, promptLocalDir, opts.DryRun, deps.assets, exePath, cwd, logger)
		if pErr != nil {
			return res, pErr
		}
		res.PromptPath = promptOut.PromptPath
		res.PromptSource = promptOut.PromptSource
		res.PromptLocalDir = promptOut.PromptLocalDir
		res.PromptProfiles = promptOut.PromptProfiles
		res.ConfigTemplatePath = promptOut.ConfigTemplatePath
		res.Notes = append(res.Notes, promptOut.Notes...)
	}

	if deps.goos != "windows" {
		res.ScoopStatus = "skipped"
		res.ProxyStatus = "skipped"
		res.Notes = append(res.Notes, "Scoop 自动安装仅适用于 Windows；Linux/macOS 请使用系统包管理器安装 rg、fd、jq 与 python3。")
		if !opts.SkipAssets {
			res.Guide = buildIntegrationGuide(res)
		}
		if logger != nil {
			logger.Info("setup", "完成非 Windows 环境通用资产与接入指引检查", map[string]any{
				"platform":      deps.goos,
				"skills_status": res.SkillsStatus,
				"prompt_path":   res.PromptPath,
			})
		}
		return res, nil
	}

	if logger != nil {
		logger.Info("setup", "开始检查 Windows Scoop 与 CLI 工具依赖", map[string]any{
			"dry_run":  opts.DryRun,
			"force":    opts.Force,
			"proxy":    proxyInfo.display,
			"packages": packageNames(specs),
		})
	}

	scoopShims := resolveScoopShimsDir(home, deps.getenv)
	scoopPath := findScoopExecutable(ctx, scoopShims, deps)
	cfgPath := scoopConfigPath(home, deps.getenv)

	if scoopPath != "" {
		res.ScoopStatus = "present"
		res.ScoopPath = scoopPath
	} else {
		res.Missing = append(res.Missing, "scoop")
		if opts.DryRun {
			res.ScoopStatus = "planned"
		}
	}

	// 探测 Scoop 持久化代理是否已与目标代理一致。
	needProxySync := false
	if !proxyInfo.hasOverride {
		res.ProxyStatus = "skipped"
	} else {
		curExists, curVal, readErr := readScoopConfigProxy(cfgPath, deps.readFile)
		if readErr != nil {
			return res, fmt.Errorf("读取 Scoop 代理配置失败: %w", readErr)
		}
		if curExists && curVal == proxyInfo.scoopConfig {
			res.ProxyStatus = "present"
		} else {
			needProxySync = true
			if opts.DryRun {
				res.ProxyStatus = "planned"
			}
		}
	}

	// 探测每个目标 CLI 工具。
	var missingPackages []string
	toolIndex := make(map[string]int, len(specs))
	for _, spec := range specs {
		cmdName := spec.Package
		if len(spec.Commands) > 0 {
			cmdName = spec.Commands[0]
		}
		foundPath := ""
		if !opts.Force {
			foundPath = findToolExecutable(ctx, spec.Commands, scoopShims, deps)
		}
		tr := ToolResult{
			Package: spec.Package,
			Command: cmdName,
		}
		if foundPath != "" {
			tr.Status = "present"
			tr.Path = foundPath
		} else {
			missingPackages = append(missingPackages, spec.Package)
			res.Missing = append(res.Missing, spec.Package)
			if opts.DryRun {
				tr.Status = "planned"
			}
		}
		toolIndex[spec.Package] = len(res.Tools)
		res.Tools = append(res.Tools, tr)
	}

	if opts.DryRun {
		if len(res.Missing) == 0 && !needProxySync {
			res.Notes = append(res.Notes, "Scoop、代理配置与全部目标 CLI 工具均已就绪。")
		} else {
			if len(res.Missing) > 0 {
				res.Notes = append(res.Notes, fmt.Sprintf("检测到缺失依赖：%s（去掉 --dry-run 执行自动安装）。", strings.Join(res.Missing, ", ")))
			}
			if needProxySync {
				res.Notes = append(res.Notes, fmt.Sprintf("待持久化写入 Scoop 代理配置：%s。", maskScoopProxy(proxyInfo.scoopConfig)))
			}
		}
		if !opts.SkipAssets {
			res.Guide = buildIntegrationGuide(res)
		}
		return res, nil
	}

	// 步骤 1：如缺少 Scoop，通过代理下载官方脚本并安装。
	if scoopPath == "" {
		installURL := strings.TrimSpace(opts.InstallURL)
		if installURL == "" {
			installURL = DefaultScoopInstallURL
		}
		installedPath, installErr := installScoop(ctx, installURL, proxyInfo, netCfg, opts.RunAsAdmin, scoopShims, logger, deps)
		if installErr != nil {
			res.ScoopStatus = "failed"
			if logger != nil {
				logger.Info("setup.scoop_failed", "Scoop 自动安装失败", map[string]any{"error": installErr.Error(), "proxy": proxyInfo.display})
			}
			return res, installErr
		}
		scoopPath = installedPath
		res.ScoopStatus = "installed"
		res.ScoopPath = scoopPath
		res.Installed = append(res.Installed, "scoop")
		res.Missing = removeItem(res.Missing, "scoop")
		res.Notes = append(res.Notes, "已自动安装 Scoop；若新开终端前无法直接调用新命令，请重新打开终端以刷新 PATH。")
	}

	childEnv := buildChildEnv(deps.environ(), scoopShims, proxyInfo)

	// 步骤 2：持久化写入与 lpt 同款的 Scoop 代理配置（已一致时幂等跳过）。
	if proxyInfo.hasOverride {
		curExists, curVal, readErr := readScoopConfigProxy(cfgPath, deps.readFile)
		if readErr != nil {
			return res, fmt.Errorf("读取 Scoop 代理配置失败: %w", readErr)
		}
		if curExists && curVal == proxyInfo.scoopConfig {
			res.ProxyStatus = "present"
		} else {
			if logger != nil {
				logger.Info("setup", "持久化写入 Scoop 代理配置", map[string]any{
					"config_path": cfgPath,
					"target":      maskScoopProxy(proxyInfo.scoopConfig),
				})
			}
			if out, setErr := runScoop(ctx, scoopPath, []string{"config", "proxy", proxyInfo.scoopConfig}, childEnv, deps); setErr != nil {
				if logger != nil {
					logger.Info("setup.proxy_failed", "持久化写入 Scoop 代理配置失败", map[string]any{
						"target": maskScoopProxy(proxyInfo.scoopConfig),
						"error":  setErr.Error(),
						"output": trimOutput(out),
					})
				}
				return res, fmt.Errorf("写入 Scoop 代理配置失败: %w（输出：%s）", setErr, trimOutput(out))
			}
			res.ProxyStatus = "updated"
			res.Notes = append(res.Notes, fmt.Sprintf("已将 Scoop 代理持久化配置为 %s。", maskScoopProxy(proxyInfo.scoopConfig)))
		}
	}

	if len(missingPackages) == 0 {
		if !opts.SkipAssets {
			res.Guide = buildIntegrationGuide(res)
		}
		if logger != nil {
			logger.Info("setup", "全部 CLI 工具均已安装，无需调用 scoop install", map[string]any{
				"scoop":        scoopPath,
				"proxy_status": res.ProxyStatus,
			})
		}
		return res, nil
	}

	// 步骤 3：批量执行 scoop install。
	installArgs := append([]string{"install"}, missingPackages...)
	if logger != nil {
		logger.Info("setup", "开始通过 Scoop 安装缺失 CLI 工具", map[string]any{
			"scoop":    scoopPath,
			"packages": missingPackages,
			"proxy":    proxyInfo.display,
		})
	}
	out, installErr := runScoop(ctx, scoopPath, installArgs, childEnv, deps)
	if installErr != nil {
		for _, pkg := range missingPackages {
			idx := toolIndex[pkg]
			res.Tools[idx].Status = "failed"
			res.Tools[idx].Detail = trimOutput(out)
		}
		if logger != nil {
			logger.Info("setup.install_failed", "Scoop 批量安装工具失败", map[string]any{
				"packages": missingPackages,
				"error":    installErr.Error(),
				"output":   trimOutput(out),
			})
		}
		return res, fmt.Errorf("执行 scoop install %s 失败: %w（输出：%s）", strings.Join(missingPackages, " "), installErr, trimOutput(out))
	}

	// 步骤 4：回查每个新装包的可执行路径，并更新 Installed / Missing。
	for _, pkg := range missingPackages {
		idx := toolIndex[pkg]
		spec := specs[idx]
		found := findToolExecutable(ctx, spec.Commands, scoopShims, deps)
		res.Tools[idx].Status = "installed"
		res.Tools[idx].Path = found
		if found == "" {
			res.Tools[idx].Detail = "已安装；若当前会话尚未刷新 PATH，请重开终端后使用"
		}
		res.Installed = append(res.Installed, pkg)
		res.Missing = removeItem(res.Missing, pkg)
	}
	res.Notes = append(res.Notes, fmt.Sprintf("已通过 Scoop 安装：%s。", strings.Join(missingPackages, ", ")))
	if !opts.SkipAssets {
		res.Guide = buildIntegrationGuide(res)
	}
	if logger != nil {
		logger.Info("setup", "Scoop 依赖安装完成", map[string]any{
			"installed":    missingPackages,
			"proxy":        proxyInfo.display,
			"proxy_status": res.ProxyStatus,
		})
	}
	return res, nil
}

// installScoop 下载并执行官方 Scoop 安装脚本。
func installScoop(
	ctx context.Context,
	installURL string,
	proxyInfo resolvedProxy,
	baseNetCfg config.NetworkConfig,
	forceRunAsAdmin bool,
	scoopShims string,
	logger *logx.Logger,
	deps envDeps,
) (string, error) {
	dlCfg := baseNetCfg
	if dlCfg.TimeoutSec < 60 {
		dlCfg.TimeoutSec = 60
	}
	if proxyInfo.direct {
		dlCfg.Direct = true
		dlCfg.Proxy = ""
	} else if proxyInfo.installURL != "" {
		dlCfg.Direct = false
		dlCfg.Proxy = proxyInfo.installURL
	}

	if logger != nil {
		logger.Info("setup", "开始下载 Scoop 官方安装脚本", map[string]any{
			"url":   installURL,
			"proxy": proxyInfo.display,
		})
	}
	scriptBytes, err := deps.downloadScript(ctx, installURL, dlCfg)
	if err != nil {
		return "", fmt.Errorf("下载 Scoop 安装脚本失败（%s）: %w", installURL, err)
	}
	if len(strings.TrimSpace(string(scriptBytes))) == 0 {
		return "", fmt.Errorf("下载的 Scoop 安装脚本为空（%s）", installURL)
	}

	tmpDir := deps.tempDir()
	tmpFile, err := os.CreateTemp(tmpDir, "lpt-scoop-install-*.ps1")
	if err != nil {
		return "", fmt.Errorf("创建临时 Scoop 安装脚本失败: %w", err)
	}
	scriptPath := tmpFile.Name()
	defer os.Remove(scriptPath)
	if _, err := tmpFile.Write(scriptBytes); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("写入临时 Scoop 安装脚本失败: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("关闭临时 Scoop 安装脚本失败: %w", err)
	}

	shellPath := findPowerShellExecutable(ctx, deps)
	if shellPath == "" {
		return "", errors.New("未找到 pwsh 或 powershell.exe，无法执行 Scoop 安装脚本")
	}

	psArgs := []string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath}
	if proxyInfo.direct {
		psArgs = append(psArgs, "-NoProxy")
	} else if proxyInfo.installURL != "" {
		psArgs = append(psArgs, "-Proxy", proxyInfo.installURL)
	}
	if forceRunAsAdmin || deps.isAdmin() {
		psArgs = append(psArgs, "-RunAsAdmin")
	}

	childEnv := buildChildEnv(deps.environ(), scoopShims, proxyInfo)
	if logger != nil {
		logger.Info("setup", "执行 Scoop 安装脚本", map[string]any{
			"shell":        shellPath,
			"run_as_admin": forceRunAsAdmin || deps.isAdmin(),
			"proxy":        proxyInfo.display,
		})
	}
	out, err := deps.runCmd(ctx, shellPath, psArgs, childEnv)
	if err != nil {
		return "", fmt.Errorf("执行 Scoop 安装脚本失败: %w（输出：%s）", err, trimOutput(out))
	}

	scoopPath := findScoopExecutable(ctx, scoopShims, deps)
	if scoopPath == "" {
		return "", fmt.Errorf("Scoop 安装脚本执行完成但未找到 scoop 可执行文件（检查 %s）", scoopShims)
	}
	return scoopPath, nil
}

func defaultDownloadScript(ctx context.Context, scriptURL string, netCfg config.NetworkConfig) ([]byte, error) {
	client, err := netx.NewHTTPClient(netCfg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scriptURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "lpt-setup/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxInstallScriptBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxInstallScriptBytes {
		return nil, fmt.Errorf("安装脚本超过大小上限（%d 字节）", maxInstallScriptBytes)
	}
	return data, nil
}

// resolveProxy 按 命令行 > 主配置 > 环境变量 的顺序解析并校验代理配置。
func resolveProxy(cliProxy string, netCfg config.NetworkConfig, getenv func(string) string) (resolvedProxy, error) {
	raw := strings.TrimSpace(cliProxy)
	direct := false
	hasOverride := false

	switch {
	case raw != "":
		hasOverride = true
		if isDirectValue(raw) {
			direct = true
			raw = ""
		}
	case netCfg.Direct:
		direct = true
		hasOverride = true
	case strings.TrimSpace(netCfg.Proxy) != "":
		raw = strings.TrimSpace(netCfg.Proxy)
		hasOverride = true
		if isDirectValue(raw) {
			direct = true
			raw = ""
		}
	default:
		for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
			if v := strings.TrimSpace(getenv(k)); v != "" {
				raw = v
				hasOverride = true
				break
			}
		}
	}

	if direct {
		return resolvedProxy{
			direct:      true,
			scoopConfig: "none",
			display:     "direct",
			hasOverride: true,
		}, nil
	}
	if raw == "" {
		return resolvedProxy{display: "system"}, nil
	}

	installURL, err := FormatInstallProxy(raw)
	if err != nil {
		return resolvedProxy{}, err
	}
	scoopVal, err := FormatScoopConfigProxy(raw)
	if err != nil {
		return resolvedProxy{}, err
	}
	return resolvedProxy{
		raw:         raw,
		installURL:  installURL,
		scoopConfig: scoopVal,
		display:     maskProxyURL(installURL),
		hasOverride: hasOverride,
	}, nil
}

func isDirectValue(v string) bool {
	s := strings.ToLower(strings.TrimSpace(v))
	return s == "direct" || s == "none" || s == "off"
}

// FormatInstallProxy 将代理字符串规范化为 Scoop install.ps1 -Proxy 支持的 HTTP/HTTPS URL。
func FormatInstallProxy(raw string) (string, error) {
	u, err := parseHTTPProxy(raw)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// FormatScoopConfigProxy 将代理字符串转换为 scoop config proxy 要求的 [user:pass@]host:port 格式。
func FormatScoopConfigProxy(raw string) (string, error) {
	if isDirectValue(raw) {
		return "none", nil
	}
	u, err := parseHTTPProxy(raw)
	if err != nil {
		return "", err
	}
	host := u.Host
	if u.User == nil {
		return host, nil
	}
	user := escapeScoopCredential(u.User.Username())
	if pass, hasPass := u.User.Password(); hasPass {
		return fmt.Sprintf("%s:%s@%s", user, escapeScoopCredential(pass), host), nil
	}
	return fmt.Sprintf("%s@%s", user, host), nil
}

func parseHTTPProxy(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("代理地址为空")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("无效代理地址 %q（示例：http://127.0.0.1:30808）", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("Scoop 仅支持 http/https 代理，不支持 %q（%q）", u.Scheme, raw)
	}
	u.Scheme = scheme
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u, nil
}

func escapeScoopCredential(s string) string {
	s = strings.ReplaceAll(s, "@", `\@`)
	s = strings.ReplaceAll(s, ":", `\:`)
	return s
}

func maskProxyURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	user := u.User.Username()
	if _, hasPass := u.User.Password(); hasPass {
		return fmt.Sprintf("%s://%s:***@%s", u.Scheme, user, u.Host)
	}
	return fmt.Sprintf("%s://%s@%s", u.Scheme, user, u.Host)
}

func maskScoopProxy(v string) string {
	idx := strings.LastIndex(v, "@")
	if idx < 0 {
		return v
	}
	cred := v[:idx]
	host := v[idx+1:]
	if colon := strings.Index(cred, ":"); colon >= 0 {
		return cred[:colon] + ":***@" + host
	}
	return cred + "@" + host
}

func resolveToolSpecs(custom []string) ([]ToolSpec, error) {
	if len(custom) == 0 {
		out := make([]ToolSpec, len(DefaultTools))
		copy(out, DefaultTools)
		return out, nil
	}
	known := make(map[string]ToolSpec, len(DefaultTools))
	for _, spec := range DefaultTools {
		known[strings.ToLower(spec.Package)] = spec
	}
	seen := make(map[string]bool)
	var out []ToolSpec
	for _, item := range custom {
		for _, part := range strings.Split(item, ",") {
			pkg := strings.TrimSpace(part)
			if pkg == "" {
				continue
			}
			key := strings.ToLower(pkg)
			if seen[key] {
				continue
			}
			seen[key] = true
			if spec, ok := known[key]; ok {
				out = append(out, spec)
			} else {
				out = append(out, ToolSpec{Package: pkg, Commands: []string{pkg}})
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("未指定任何有效包名")
	}
	return out, nil
}

func packageNames(specs []ToolSpec) []string {
	names := make([]string, 0, len(specs))
	for _, s := range specs {
		names = append(names, s.Package)
	}
	return names
}

func resolveScoopShimsDir(home string, getenv func(string) string) string {
	if root := strings.TrimSpace(getenv("SCOOP")); root != "" {
		return filepath.Join(root, "shims")
	}
	return filepath.Join(home, "scoop", "shims")
}

func scoopConfigPath(home string, getenv func(string) string) string {
	if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "scoop", "config.json")
	}
	return filepath.Join(home, ".config", "scoop", "config.json")
}

func readScoopConfigProxy(path string, readFile func(string) ([]byte, error)) (exists bool, value string, err error) {
	data, err := readFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, "", nil
		}
		return false, "", err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return false, "", nil
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return false, "", fmt.Errorf("解析 %s 失败: %w", path, err)
	}
	raw, ok := obj["proxy"]
	if !ok || raw == nil {
		return false, "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return false, "", fmt.Errorf("%s 中的 proxy 字段不是字符串", path)
	}
	return true, s, nil
}

func runScoop(ctx context.Context, scoopPath string, scoopArgs []string, env []string, deps envDeps) (string, error) {
	ext := strings.ToLower(filepath.Ext(scoopPath))
	// 若命中 .cmd/.bat 但同目录存在同名 .ps1（Scoop 标准 shims 布局），优先改走 PowerShell 参数数组以避免 cmd.exe 元字符解析与路径空格引号坑。
	if ext == ".cmd" || ext == ".bat" {
		ps1Candidate := strings.TrimSuffix(scoopPath, filepath.Ext(scoopPath)) + ".ps1"
		if deps.stat != nil {
			if info, err := deps.stat(ps1Candidate); err == nil && !info.IsDir() {
				scoopPath = ps1Candidate
				ext = ".ps1"
			}
		}
	}
	if ext == ".ps1" {
		shell := findPowerShellExecutable(ctx, deps)
		if shell == "" {
			return "", errors.New("未找到 PowerShell，无法执行 scoop.ps1")
		}
		args := append([]string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scoopPath}, scoopArgs...)
		return deps.runCmd(ctx, shell, args, env)
	}
	if ext == ".cmd" || ext == ".bat" {
		args := append([]string{"/d", "/c", scoopPath}, scoopArgs...)
		return deps.runCmd(ctx, "cmd.exe", args, env)
	}
	return deps.runCmd(ctx, scoopPath, scoopArgs, env)
}

func findScoopExecutable(ctx context.Context, scoopShims string, deps envDeps) string {
	return findCommandInSearchDirs(ctx, []string{"scoop"}, []string{".ps1", ".cmd", ".exe", ".bat"}, scoopShims, deps)
}

func removeItem(list []string, target string) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		if item != target {
			out = append(out, item)
		}
	}
	return out
}

func findPowerShellExecutable(ctx context.Context, deps envDeps) string {
	return findCommandInSearchDirs(ctx, []string{"pwsh", "powershell"}, []string{".exe"}, "", deps)
}

func findToolExecutable(ctx context.Context, commands []string, scoopShims string, deps envDeps) string {
	return findCommandInSearchDirs(ctx, commands, []string{".exe", ".cmd", ".bat", ".ps1"}, scoopShims, deps)
}

func findCommandInSearchDirs(ctx context.Context, names []string, exts []string, extraDir string, deps envDeps) string {
	var dirs []string
	seenDir := make(map[string]bool)
	addDir := func(d string) {
		d = strings.TrimSpace(strings.Trim(d, `"`))
		if d == "" {
			return
		}
		key := strings.ToLower(filepath.Clean(d))
		if seenDir[key] {
			return
		}
		seenDir[key] = true
		dirs = append(dirs, d)
	}
	for _, entry := range strings.Split(deps.getenv("PATH"), ";") {
		addDir(entry)
	}
	addDir(extraDir)

	for _, name := range names {
		for _, dir := range dirs {
			for _, ext := range exts {
				candidate := filepath.Join(dir, name+ext)
				info, err := deps.stat(candidate)
				if err != nil || info.IsDir() {
					continue
				}
				if isWindowsAppsAlias(candidate) {
					if !verifyAliasExecutable(ctx, candidate, deps) {
						continue
					}
				}
				return candidate
			}
		}
	}
	return ""
}

func isWindowsAppsAlias(path string) bool {
	norm := strings.ToLower(strings.ReplaceAll(path, "/", `\`))
	return strings.Contains(norm, `\microsoft\windowsapps\`)
}

func verifyAliasExecutable(ctx context.Context, candidate string, deps envDeps) bool {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := deps.runCmd(checkCtx, candidate, []string{"--version"}, nil)
	return err == nil
}

func buildChildEnv(base []string, scoopShims string, proxyInfo resolvedProxy) []string {
	filtered := make([]string, 0, len(base)+4)
	var currentPath string
	pathKey := "PATH"

	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		if upper == "PATH" {
			pathKey = k
			currentPath = v
			continue
		}
		if proxyInfo.hasOverride && (upper == "HTTP_PROXY" || upper == "HTTPS_PROXY" || upper == "ALL_PROXY") {
			continue
		}
		filtered = append(filtered, kv)
	}

	if scoopShims != "" {
		if currentPath == "" {
			currentPath = scoopShims
		} else if !pathContainsDir(currentPath, scoopShims) {
			currentPath = scoopShims + ";" + currentPath
		}
	}
	if currentPath != "" {
		filtered = append(filtered, pathKey+"="+currentPath)
	}
	if proxyInfo.hasOverride && !proxyInfo.direct && proxyInfo.installURL != "" {
		filtered = append(filtered,
			"HTTP_PROXY="+proxyInfo.installURL,
			"HTTPS_PROXY="+proxyInfo.installURL,
		)
	}
	return filtered
}

func pathContainsDir(pathEnv, dir string) bool {
	target := strings.ToLower(filepath.Clean(dir))
	for _, entry := range strings.Split(pathEnv, ";") {
		entry = strings.TrimSpace(strings.Trim(entry, `"`))
		if entry == "" {
			continue
		}
		if strings.ToLower(filepath.Clean(entry)) == target {
			return true
		}
	}
	return false
}

func trimOutput(s string) string {
	s = strings.TrimSpace(s)
	const limit = 1500
	runes := []rune(s)
	if len(runes) > limit {
		return string(runes[len(runes)-limit:])
	}
	return s
}
