package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/cheng6563/litepowers/internal/logx"
)

const (
	// FileName 是就地主配置文件名。
	FileName = "lpt.toml"
)

// RootSpec 描述一个需要被 mem 扫描的历史来源目录。
type RootSpec struct {
	Agent  string `toml:"agent" json:"agent"`             // 所属 Agent（pi/codex/claude/antigravity/dsh）
	Dir    string `toml:"dir" json:"dir"`                 // 扫描目录绝对路径
	Memory bool   `toml:"memory" json:"memory,omitempty"` // 为 true 时目录下所有 md 文件按记忆索引
}

// NetworkConfig 定义对外请求的代理与超时参数。
type NetworkConfig struct {
	Proxy      string `toml:"proxy" json:"proxy"`             // 统一代理地址；留空时回退系统代理，填 direct/none/off 强制直连
	Direct     bool   `toml:"-" json:"direct,omitempty"`      // 为 true 时强制直连并忽略系统代理环境变量
	TimeoutSec int    `toml:"timeout_sec" json:"timeout_sec"` // 默认请求超时（秒）
}

// TavilyConfig 定义 Tavily 检索 API 密钥池。
type TavilyConfig struct {
	Keys []string `toml:"keys" json:"keys"` // API Key 列表，支持多 Key 轮询与故障切换
}

// MemConfig 定义跨 Agent 历史索引参数。
type MemConfig struct {
	CacheDir         string     `toml:"cache_dir" json:"cache_dir"`                   // SQLite 索引与日志缓存目录
	ScanIntervalSec  int        `toml:"scan_interval_sec" json:"scan_interval_sec"`   // 自动增量扫描节流间隔（秒）
	FirstScanWaitSec int        `toml:"first_scan_wait_sec" json:"first_scan_wait_sec"` // 空库首次查询最大等待秒数
	Roots            []RootSpec `toml:"roots" json:"roots,omitempty"`                 // 自定义扫描目录列表
}

// DaemonConfig 定义懒启动守护进程参数。
type DaemonConfig struct {
	IdleTimeoutSec int    `toml:"idle_timeout_sec" json:"idle_timeout_sec"` // 无请求自动退出时间（秒）
	Socket         string `toml:"socket" json:"socket,omitempty"`           // 自定义 Named Pipe 或 Unix Socket 地址
}

// PromptConfig 定义本机主提示词追加片段目录。
type PromptConfig struct {
	LocalDir string `toml:"local_dir" json:"local_dir"` // 本机追加提示词目录（默认 ~/.config/lpt/prompts）
}

// SkillsConfig 定义扩展技能扫描目录配置。
type SkillsConfig struct {
	ExtraDirs []string `toml:"extra_dirs" json:"extra_dirs,omitempty"` // 额外递归扫描技能的根目录列表
}

// Config 表示完整的 lpt 运行时配置。
type Config struct {
	Path    string        `toml:"-" json:"config_path"`   // 实际命中的主配置文件路径；为空表示未加载实体文件
	Loaded  bool          `toml:"-" json:"config_loaded"` // 是否从磁盘加载了 lpt.toml
	Network NetworkConfig `toml:"network" json:"network"` // 网络与代理配置
	Tavily  TavilyConfig  `toml:"tavily" json:"tavily"`   // Tavily 检索配置
	Mem     MemConfig     `toml:"mem" json:"mem"`         // 跨 Agent 历史索引配置
	Daemon  DaemonConfig  `toml:"daemon" json:"daemon"`   // 守护进程配置
	Prompt  PromptConfig  `toml:"prompt" json:"prompt"`   // 本机提示词追加配置
	Skills  SkillsConfig  `toml:"skills" json:"skills"`   // 扩展技能配置
}

// DefaultRoots 返回当前用户主目录下 5 个 Agent 的默认历史扫描路径，并遵循各客户端常用环境变量覆盖。
func DefaultRoots(home string) []RootSpec {
	envOr := func(key, fallback string) string {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return expandHome(v, home)
		}
		return fallback
	}
	pi := envOr("PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent"))
	piSessions := envOr("PI_CODING_AGENT_SESSION_DIR", filepath.Join(pi, "sessions"))
	codex := envOr("CODEX_HOME", filepath.Join(home, ".codex"))
	claude := envOr("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	antigravity := envOr("ANTIGRAVITY_DIR", filepath.Join(home, ".gemini", "antigravity"))
	dsh := envOr("DSH_HOME", filepath.Join(home, ".dsh"))
	return []RootSpec{
		{Agent: "pi", Dir: piSessions},
		{Agent: "pi", Dir: filepath.Join(pi, "sessions-archive")},
		{Agent: "pi", Dir: filepath.Join(pi, "memory"), Memory: true},
		{Agent: "codex", Dir: filepath.Join(codex, "sessions")},
		{Agent: "codex", Dir: filepath.Join(codex, "archived_sessions")},
		{Agent: "codex", Dir: filepath.Join(codex, "memories"), Memory: true},
		{Agent: "claude", Dir: filepath.Join(claude, "projects")},
		{Agent: "claude", Dir: filepath.Join(claude, "memory"), Memory: true},
		{Agent: "antigravity", Dir: filepath.Join(antigravity, "brain")},
		{Agent: "antigravity", Dir: filepath.Join(antigravity, "knowledge"), Memory: true},
		{Agent: "antigravity", Dir: filepath.Join(antigravity, "memories"), Memory: true},
		{Agent: "dsh", Dir: filepath.Join(dsh, "sessions")},
	}
}

// ResolvePath 按就地优先顺序查找 lpt.toml，未找到时返回空字符串。
func ResolvePath(explicit, exePath, cwd string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return cleanPath(s)
	}
	if env := strings.TrimSpace(os.Getenv("LPT_CONFIG")); env != "" {
		return cleanPath(env)
	}
	var candidates []string
	addDir := func(dir string) {
		if dir == "" {
			return
		}
		candidates = append(candidates, filepath.Join(dir, FileName))
		parent := filepath.Dir(dir)
		if parent != dir {
			candidates = append(candidates, filepath.Join(parent, FileName))
		}
	}
	if exePath != "" {
		addDir(filepath.Dir(exePath))
		if resolved := resolveExecutableLink(exePath); resolved != "" && resolved != exePath {
			addDir(filepath.Dir(resolved))
		}
	}
	if cwd != "" {
		candidates = append(candidates, filepath.Join(cwd, FileName))
	}
	seen := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		abs := cleanPath(candidate)
		if _, ok := seen[abs]; ok {
			continue
		}
		seen[abs] = struct{}{}
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			return abs
		}
	}
	return ""
}

// Load 加载并校验 lpt 配置，未找到就地 lpt.toml 时自动使用内置默认值。
func Load(explicit string) (*Config, error) {
	exePath, _ := os.Executable()
	cwd, _ := os.Getwd()
	return LoadFrom(explicit, exePath, cwd)
}

// LoadFrom 按指定可执行路径与工作目录加载配置，便于单元测试隔离。
func LoadFrom(explicit, exePath, cwd string) (*Config, error) {
	cfg := &Config{
		Network: NetworkConfig{
			TimeoutSec: 30,
		},
		Mem: MemConfig{
			ScanIntervalSec:  60,
			FirstScanWaitSec: 25,
		},
		Daemon: DaemonConfig{
			IdleTimeoutSec: 600,
		},
	}

	explicitSource := strings.TrimSpace(explicit) != "" || strings.TrimSpace(os.Getenv("LPT_CONFIG")) != ""
	path := ResolvePath(explicit, exePath, cwd)
	if explicitSource {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("指定的配置文件不可读取（%s）：%w", path, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("指定的配置路径是目录而非文件（%s）", path)
		}
	}
	if path != "" {
		if _, err := os.Stat(path); err == nil {
			md, err := toml.DecodeFile(path, cfg)
			if err != nil {
				return nil, fmt.Errorf("解析配置文件失败（%s）：%w", path, err)
			}
			if undecoded := md.Undecoded(); len(undecoded) > 0 {
				names := make([]string, 0, len(undecoded))
				for _, k := range undecoded {
					names = append(names, k.String())
				}
				return nil, fmt.Errorf("配置文件存在未知字段（%s）：%s", path, strings.Join(names, ", "))
			}
			cfg.Path = normalizeSlash(path)
			cfg.Loaded = true
		}
	}

	applyEnvOverrides(cfg)
	if err := finalize(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// DefaultCacheDirOnly 返回默认缓存目录，供配置损坏时降级日志记录使用。
func DefaultCacheDirOnly() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir, err := defaultCacheDir(home)
	if err != nil {
		return ""
	}
	return normalizeSlash(dir)
}

func applyProxyValue(netCfg *NetworkConfig, raw string) {
	v := strings.TrimSpace(raw)
	switch strings.ToLower(v) {
	case "none", "direct", "off":
		netCfg.Proxy = ""
		netCfg.Direct = true
	default:
		netCfg.Proxy = v
		netCfg.Direct = false
	}
}

func applyEnvOverrides(cfg *Config) {
	if v := strings.TrimSpace(os.Getenv("LPT_PROXY")); v != "" {
		applyProxyValue(&cfg.Network, v)
	}
	if v := strings.TrimSpace(os.Getenv("LPT_TIMEOUT_SEC")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Network.TimeoutSec = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("TAVILY_API_KEYS")); v != "" {
		cfg.Tavily.Keys = splitKeys(v)
	} else if v := strings.TrimSpace(os.Getenv("TAVILY_API_KEY")); v != "" {
		cfg.Tavily.Keys = splitKeys(v)
	}
	if v := strings.TrimSpace(os.Getenv("LPT_MEM_CACHE_DIR")); v != "" {
		cfg.Mem.CacheDir = v
	}
	if v := strings.TrimSpace(os.Getenv("LPT_DAEMON_SOCKET")); v != "" {
		cfg.Daemon.Socket = v
	}
	if v := strings.TrimSpace(os.Getenv("LPT_PROMPT_LOCAL_DIR")); v != "" {
		cfg.Prompt.LocalDir = v
	}
}

func finalize(cfg *Config) error {
	if strings.TrimSpace(cfg.Network.Proxy) != "" {
		applyProxyValue(&cfg.Network, cfg.Network.Proxy)
	}
	if cfg.Network.TimeoutSec <= 0 || cfg.Network.TimeoutSec > 600 {
		return fmt.Errorf("无效配置 network.timeout_sec=%d（需在 1-600 之间）", cfg.Network.TimeoutSec)
	}
	if cfg.Mem.ScanIntervalSec < 0 || cfg.Mem.ScanIntervalSec > 3600 {
		return fmt.Errorf("无效配置 mem.scan_interval_sec=%d（需在 0-3600 之间）", cfg.Mem.ScanIntervalSec)
	}
	if cfg.Mem.FirstScanWaitSec < 0 || cfg.Mem.FirstScanWaitSec > 300 {
		return fmt.Errorf("无效配置 mem.first_scan_wait_sec=%d（需在 0-300 之间）", cfg.Mem.FirstScanWaitSec)
	}
	if cfg.Daemon.IdleTimeoutSec < 10 || cfg.Daemon.IdleTimeoutSec > 86400 {
		return fmt.Errorf("无效配置 daemon.idle_timeout_sec=%d（需在 10-86400 之间）", cfg.Daemon.IdleTimeoutSec)
	}

	cleanedKeys := make([]string, 0, len(cfg.Tavily.Keys))
	for _, k := range cfg.Tavily.Keys {
		if s := strings.TrimSpace(k); s != "" {
			cleanedKeys = append(cleanedKeys, s)
		}
	}
	cfg.Tavily.Keys = cleanedKeys

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("获取用户主目录失败：%w", err)
	}
	if len(cfg.Mem.Roots) == 0 {
		cfg.Mem.Roots = DefaultRoots(home)
	}
	for i := range cfg.Mem.Roots {
		cfg.Mem.Roots[i].Agent = strings.ToLower(strings.TrimSpace(cfg.Mem.Roots[i].Agent))
		cfg.Mem.Roots[i].Dir = normalizeSlash(cleanPath(expandHome(cfg.Mem.Roots[i].Dir, home)))
	}

	if strings.TrimSpace(cfg.Mem.CacheDir) == "" {
		cacheBase, err := defaultCacheDir(home)
		if err != nil {
			return err
		}
		cfg.Mem.CacheDir = cacheBase
	}
	cfg.Mem.CacheDir = normalizeSlash(cleanPath(expandHome(cfg.Mem.CacheDir, home)))

	if strings.TrimSpace(cfg.Prompt.LocalDir) == "" {
		cfg.Prompt.LocalDir = defaultPromptLocalDir(home)
	}
	cfg.Prompt.LocalDir = normalizeSlash(cleanPath(expandHome(cfg.Prompt.LocalDir, home)))

	cleanedExtraDirs := make([]string, 0, len(cfg.Skills.ExtraDirs))
	for _, d := range cfg.Skills.ExtraDirs {
		if s := strings.TrimSpace(d); s != "" {
			cleanedExtraDirs = append(cleanedExtraDirs, normalizeSlash(cleanPath(expandHome(s, home))))
		}
	}
	cfg.Skills.ExtraDirs = cleanedExtraDirs

	for _, root := range cfg.Mem.Roots {
		if isWithin(root.Dir, cfg.Mem.CacheDir) {
			return fmt.Errorf("索引缓存目录不能放在历史来源目录内：%s", root.Dir)
		}
	}
	return nil
}

// Sanitized 返回密钥已脱敏的配置副本，供命令行展示或日志记录使用。
func (c *Config) Sanitized() Config {
	out := *c
	out.Tavily.Keys = logx.MaskSecrets(c.Tavily.Keys)
	return out
}

func defaultCacheDir(home string) (string, error) {
	if runtime.GOOS == "windows" {
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			return filepath.Join(local, "lpt"), nil
		}
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(xdg, "lpt"), nil
	}
	return filepath.Join(home, ".cache", "lpt"), nil
}

func defaultPromptLocalDir(home string) string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "lpt", "prompts")
	}
	return filepath.Join(home, ".config", "lpt", "prompts")
}

func splitKeys(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func expandHome(path, home string) string {
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		return filepath.Join(home, path[2:])
	}
	return path
}

func cleanPath(p string) string {
	p = stripWindowsVerbatimPrefix(p)
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return abs
}

func stripWindowsVerbatimPrefix(p string) string {
	if strings.HasPrefix(p, `\\?\UNC\`) {
		return `\\` + strings.TrimPrefix(p, `\\?\UNC\`)
	}
	return strings.TrimPrefix(p, `\\?\`)
}

// resolveExecutableLink 解析可执行文件符号链接（兼容 Windows \\?\ 前缀）。
func resolveExecutableLink(exePath string) string {
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		return stripWindowsVerbatimPrefix(resolved)
	}
	cur := exePath
	for i := 0; i < 8; i++ {
		target, err := os.Readlink(cur)
		if err != nil {
			break
		}
		target = stripWindowsVerbatimPrefix(target)
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		cur = filepath.Clean(target)
	}
	return stripWindowsVerbatimPrefix(cur)
}

func normalizeSlash(p string) string {
	return filepath.ToSlash(filepath.Clean(p))
}

func isWithin(parent, child string) bool {
	p := filepath.FromSlash(parent)
	c := filepath.FromSlash(child)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
		c = strings.ToLower(c)
	}
	rel, err := filepath.Rel(p, c)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}
