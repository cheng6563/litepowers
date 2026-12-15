package setup

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/cheng6563/litepowers"
	"github.com/cheng6563/litepowers/internal/logx"
)

const (
	embeddedPromptFile = "prompts/AGENTS.powershell.md"
	embeddedConfigFile = "lpt.toml.example"
)

// embeddedSkillFiles 返回内嵌资产中按技能名分组的运行时文件列表（过滤缓存、单测与 OS 临时文件）。
func embeddedSkillFiles(assets fs.FS) (map[string][]string, []string, error) {
	bySkill := make(map[string][]string)
	err := fs.WalkDir(assets, "skills", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == "skills" {
			return nil
		}
		rel := strings.TrimPrefix(p, "skills/")
		parts := strings.Split(rel, "/")
		if len(parts) == 0 {
			return nil
		}
		for _, seg := range parts[1:] {
			if seg == "__pycache__" || seg == "tests" {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			return nil
		}
		if isIgnoredAssetFile(d.Name()) {
			return nil
		}
		skillName := parts[0]
		bySkill[skillName] = append(bySkill[skillName], p)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	var names []string
	for name, files := range bySkill {
		hasSkillMD := false
		for _, f := range files {
			if f == path.Join("skills", name, "SKILL.md") {
				hasSkillMD = true
				break
			}
		}
		if !hasSkillMD {
			continue
		}
		sort.Strings(files)
		names = append(names, name)
	}
	sort.Strings(names)
	return bySkill, names, nil
}

func isIgnoredAssetFile(name string) bool {
	lower := strings.ToLower(name)
	if lower == ".ds_store" || lower == "thumbs.db" {
		return true
	}
	return strings.HasSuffix(lower, ".pyc") ||
		strings.HasSuffix(lower, ".pyo") ||
		strings.HasSuffix(lower, ".swp") ||
		strings.HasSuffix(lower, ".tmp")
}

// syncSkills 将内嵌通用技能部署到 ~/.agents/skills，并对外部托管嵌套包与用户软链做防污染保护。
func syncSkills(
	skillsDir string,
	dryRun bool,
	assets fs.FS,
	logger *logx.Logger,
) (status string, skillNames []string, notes []string, err error) {
	bySkill, names, err := embeddedSkillFiles(assets)
	if err != nil {
		if logger != nil {
			logger.Info("setup.skills_failed", "读取内嵌技能清单失败", map[string]any{"error": err.Error()})
		}
		return "failed", nil, nil, fmt.Errorf("读取内嵌技能清单失败: %w", err)
	}
	if len(names) == 0 {
		return "skipped", nil, nil, nil
	}

	// 若 ~/.agents/skills 内已存在 litepowers 嵌套技能包（如 agents-sync 托管），直接跳过写入。
	if hasManagedNestedSkills(skillsDir, names) {
		if logger != nil {
			logger.Info("setup", "检测到技能目录已通过 litepowers 嵌套包托管，跳过重复导出", map[string]any{
				"skills_dir": skillsDir,
				"skills":     names,
			})
		}
		notes = append(notes, fmt.Sprintf("检测到 %s 已包含 litepowers 嵌套技能包，已跳过写入以免覆盖托管仓库。", skillsDir))
		return "managed", names, notes, nil
	}

	needWrite := false
	for _, name := range names {
		dstSkillDir := filepath.Join(skillsDir, name)
		if isLinkedSkillDir(dstSkillDir) {
			notes = append(notes, fmt.Sprintf("技能 %s 已为外部链接目录，保留原状未覆盖。", dstSkillDir))
			continue
		}
		match, cmpErr := skillDirMatches(dstSkillDir, name, bySkill[name], assets)
		if cmpErr != nil {
			if logger != nil {
				logger.Info("setup.skills_failed", "比对已有技能目录失败", map[string]any{"skill": name, "dir": dstSkillDir, "error": cmpErr.Error()})
			}
			return "failed", names, notes, cmpErr
		}
		if !match {
			needWrite = true
			if dryRun {
				continue
			}
			if writeErr := writeSkillDir(dstSkillDir, name, bySkill[name], assets); writeErr != nil {
				if logger != nil {
					logger.Info("setup.skills_failed", "导出技能目录失败", map[string]any{"skill": name, "dir": dstSkillDir, "error": writeErr.Error()})
				}
				return "failed", names, notes, fmt.Errorf("导出技能 %s 失败: %w", name, writeErr)
			}
		}
	}

	if !needWrite {
		return "present", names, notes, nil
	}
	if dryRun {
		return "planned", names, notes, nil
	}
	if logger != nil {
		logger.Info("setup", "已导出通用技能到公共技能目录", map[string]any{
			"skills_dir": skillsDir,
			"skills":     names,
		})
	}
	return "exported", names, notes, nil
}

// hasManagedNestedSkills 判断技能目录下是否已托管 litepowers 嵌套技能包（命中插件清单或任一受管技能即生效）。
func hasManagedNestedSkills(skillsDir string, names []string) bool {
	nestedPack := filepath.Join(skillsDir, "litepowers")
	nestedRoot := filepath.Join(nestedPack, "skills")
	if info, err := os.Stat(nestedRoot); err != nil || !info.IsDir() {
		return false
	}
	if info, err := os.Stat(filepath.Join(nestedPack, ".claude-plugin", "plugin.json")); err == nil && !info.IsDir() {
		return true
	}
	for _, name := range names {
		if info, err := os.Stat(filepath.Join(nestedRoot, name, "SKILL.md")); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// isLinkedSkillDir 仅判断目标目录自身是否为符号链接或 Windows Junction，避免被祖先路径软链或短路径误判。
func isLinkedSkillDir(dir string) bool {
	cleanDir := filepath.Clean(dir)
	info, err := os.Lstat(cleanDir)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	parent := filepath.Dir(cleanDir)
	evalParent, err1 := filepath.EvalSymlinks(parent)
	evalDir, err2 := filepath.EvalSymlinks(cleanDir)
	if err1 != nil || err2 != nil {
		return false
	}
	expected := filepath.Clean(filepath.Join(evalParent, filepath.Base(cleanDir)))
	actual := filepath.Clean(evalDir)
	if runtime.GOOS == "windows" {
		return !strings.EqualFold(actual, expected)
	}
	return actual != expected
}

func skillDirMatches(dstSkillDir, skillName string, embeddedPaths []string, assets fs.FS) (bool, error) {
	prefix := "skills/" + skillName + "/"
	expected := make(map[string][]byte, len(embeddedPaths))
	for _, ep := range embeddedPaths {
		rel := strings.TrimPrefix(ep, prefix)
		data, err := fs.ReadFile(assets, ep)
		if err != nil {
			return false, err
		}
		expected[filepath.FromSlash(rel)] = data
	}

	info, err := os.Stat(dstSkillDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}

	actualCount := 0
	mismatch := false
	err = filepath.WalkDir(dstSkillDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dstSkillDir {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "__pycache__" {
				return filepath.SkipDir
			}
			return nil
		}
		if isIgnoredAssetFile(d.Name()) {
			return nil
		}
		rel, rErr := filepath.Rel(dstSkillDir, p)
		if rErr != nil {
			return rErr
		}
		want, ok := expected[rel]
		if !ok {
			mismatch = true
			return fs.SkipAll
		}
		got, rErr := os.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		if !bytes.Equal(got, want) {
			mismatch = true
			return fs.SkipAll
		}
		actualCount++
		return nil
	})
	if err != nil {
		return false, err
	}
	return !mismatch && actualCount == len(expected), nil
}

func writeSkillDir(dstSkillDir, skillName string, embeddedPaths []string, assets fs.FS) error {
	prefix := "skills/" + skillName + "/"
	expected := make(map[string]bool, len(embeddedPaths))
	for _, ep := range embeddedPaths {
		rel := filepath.FromSlash(strings.TrimPrefix(ep, prefix))
		expected[rel] = true
		data, err := fs.ReadFile(assets, ep)
		if err != nil {
			return err
		}
		dstFile := filepath.Join(dstSkillDir, rel)
		if err := os.MkdirAll(filepath.Dir(dstFile), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(strings.ToLower(dstFile), ".sh") {
			mode = 0o755
		}
		if err := os.WriteFile(dstFile, data, mode); err != nil {
			return err
		}
	}

	// 清理受管技能目录中已废弃的旧文件与空子目录，保留运行产生的 __pycache__。
	var staleFiles []string
	var subDirs []string
	_ = filepath.WalkDir(dstSkillDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || p == dstSkillDir {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "__pycache__" {
				return filepath.SkipDir
			}
			subDirs = append(subDirs, p)
			return nil
		}
		rel, err := filepath.Rel(dstSkillDir, p)
		if err != nil {
			return nil
		}
		if !expected[rel] {
			staleFiles = append(staleFiles, p)
		}
		return nil
	})
	for _, stale := range staleFiles {
		_ = os.Remove(stale)
	}
	// 自深向浅清理已变空的废弃子目录。
	sort.Slice(subDirs, func(i, j int) bool {
		return len(subDirs[i]) > len(subDirs[j])
	})
	for _, d := range subDirs {
		entries, err := os.ReadDir(d)
		if err == nil && len(entries) == 0 {
			_ = os.Remove(d)
		}
	}
	return nil
}

// resolvePromptLocation 定位主提示词文件路径：优先返回本地源码仓文件，脱离仓库时导出到 lpt 专用数据目录（不写入 ~/.agents/AGENTS.md）。
func resolvePromptLocation(
	repoDir string,
	cacheDir string,
	dryRun bool,
	assets fs.FS,
	exePath string,
	cwd string,
	logger *logx.Logger,
) (promptPath string, promptSource string, configTemplate string, err error) {
	if repo := detectLitepowersRepo(repoDir, exePath, cwd); repo != "" {
		p := filepath.Join(repo, "prompts", "AGENTS.powershell.md")
		cfgTpl := filepath.Join(repo, embeddedConfigFile)
		if info, statErr := os.Stat(cfgTpl); statErr != nil || info.IsDir() {
			cfgTpl = ""
		}
		return p, "repo", cfgTpl, nil
	}

	if strings.TrimSpace(cacheDir) == "" {
		return "", "", "", errors.New("无法确定 lpt 缓存目录，无法导出脱离仓库运行时的主提示词")
	}
	target := filepath.Join(cacheDir, "prompts", "AGENTS.powershell.md")
	data, err := fs.ReadFile(assets, embeddedPromptFile)
	if err != nil {
		return "", "", "", fmt.Errorf("读取内嵌主提示词失败: %w", err)
	}
	cfgTarget := filepath.Join(cacheDir, embeddedConfigFile)
	cfgData, _ := fs.ReadFile(assets, embeddedConfigFile)

	same := false
	if existing, rErr := os.ReadFile(target); rErr == nil && bytes.Equal(existing, data) {
		same = true
	}
	if dryRun {
		cfgOut := ""
		if len(cfgData) > 0 {
			if info, statErr := os.Stat(cfgTarget); statErr == nil && !info.IsDir() {
				cfgOut = cfgTarget
			} else if !same {
				cfgOut = cfgTarget
			}
		}
		if same {
			return target, "exported", cfgOut, nil
		}
		return target, "planned", cfgOut, nil
	}

	if !same {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			if logger != nil {
				logger.Info("setup.prompt_failed", "创建提示词导出目录失败", map[string]any{"dir": filepath.Dir(target), "error": err.Error()})
			}
			return "", "", "", fmt.Errorf("创建提示词导出目录失败: %w", err)
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			if logger != nil {
				logger.Info("setup.prompt_failed", "导出主提示词失败", map[string]any{"path": target, "error": err.Error()})
			}
			return "", "", "", fmt.Errorf("导出主提示词失败: %w", err)
		}
		if logger != nil {
			logger.Info("setup", "已导出独立运行模式主提示词", map[string]any{"path": target})
		}
	}

	cfgOut := ""
	if len(cfgData) > 0 {
		if existing, rErr := os.ReadFile(cfgTarget); rErr == nil && bytes.Equal(existing, cfgData) {
			cfgOut = cfgTarget
		} else {
			if mkErr := os.MkdirAll(filepath.Dir(cfgTarget), 0o755); mkErr != nil {
				if logger != nil {
					logger.Info("setup.template_failed", "创建配置模板导出目录失败", map[string]any{"path": cfgTarget, "error": mkErr.Error()})
				}
			} else if wErr := os.WriteFile(cfgTarget, cfgData, 0o644); wErr != nil {
				if logger != nil {
					logger.Info("setup.template_failed", "导出 lpt.toml.example 失败", map[string]any{"path": cfgTarget, "error": wErr.Error()})
				}
			} else {
				cfgOut = cfgTarget
			}
		}
	}
	return target, "exported", cfgOut, nil
}

// detectLitepowersRepo 识别本地 litepowers 源码仓（同时校验主提示词与仓库标识文件，避免把缓存导出目录误判为源码仓）。
func detectLitepowersRepo(explicitRepo, exePath, cwd string) string {
	candidates := []string{}
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		candidates = append(candidates, dir)
	}
	add(explicitRepo)
	if exePath != "" {
		if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
			exePath = resolved
		}
		dir := filepath.Dir(exePath)
		add(dir)
		add(filepath.Dir(dir))
	}
	if cwd != "" {
		add(cwd)
		add(filepath.Join(cwd, "skills", "litepowers"))
	}
	for _, dir := range candidates {
		p := filepath.Join(dir, "prompts", "AGENTS.powershell.md")
		if info, err := os.Stat(p); err != nil || info.IsDir() {
			continue
		}
		if !hasRepoMarker(dir) {
			continue
		}
		if abs, aErr := filepath.Abs(dir); aErr == nil {
			return abs
		}
		return dir
	}
	return ""
}

func hasRepoMarker(dir string) bool {
	for _, rel := range []string{"go.mod", filepath.Join(".claude-plugin", "plugin.json")} {
		if info, err := os.Stat(filepath.Join(dir, rel)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// buildIntegrationGuide 生成面向人类与任意 Agent（如 Kiro/Claude/Codex/Pi/Antigravity）的后续手动接入指引。
func buildIntegrationGuide(res Result) []string {
	var guide []string
	nonWin := res.Platform != "windows"
	if res.PromptPath != "" {
		p := filepath.ToSlash(res.PromptPath)
		if nonWin {
			guide = append(guide, fmt.Sprintf(
				"1. 主提示词（默认面向 Windows PowerShell，Linux/macOS 可按需参考或跳过）：源文件位于 %s。如需接入，请仅将其软链、导入或合并到当前 Agent 读取的唯一全局提示词位置，避免重复加载。",
				p,
			))
		} else {
			guide = append(guide, fmt.Sprintf(
				"1. 主提示词（需按工具配置，避免重复加载）：源文件位于 %s。请仅将其软链、导入或合并到当前 Agent 读取的唯一全局提示词位置（例如 Kiro: ~/.kiro/steering/AGENTS.md；Claude Code: 在 ~/.claude/CLAUDE.md 写 @%s；Codex: ~/.codex/AGENTS.md；Pi: ~/.pi/agent/AGENTS.md；Antigravity: ~/.gemini/config/GEMINI.md）。",
				p, p,
			))
		}
	}
	if res.SkillsDir != "" && res.SkillsStatus != "skipped" {
		guide = append(guide, fmt.Sprintf(
			"2. 通用技能：已就绪于 %s（%s）。若当前 Agent 不原生扫描 ~/.agents/skills（如 Kiro 读 ~/.kiro/skills、Claude Code 读 ~/.claude/skills），请将该目录软链或添加到对应全局技能路径。",
			filepath.ToSlash(res.SkillsDir),
			strings.Join(res.Skills, ", "),
		))
	}
	if res.HookCommand != "" {
		if nonWin {
			guide = append(guide, fmt.Sprintf(
				"3. 安全删除守卫 Hook（主要面向 Windows PowerShell；非 Windows 默认放行，可按需配置）：标准命令 `%s`（Antigravity 使用 `%s`）。",
				res.HookCommand,
				res.HookCommandAgy,
			))
		} else {
			guide = append(guide, fmt.Sprintf(
				"3. 安全删除守卫 Hook（需按工具配置）：在当前 Agent 的 Shell/PowerShell/Bash PreToolUse 钩子中配置命令 `%s`（Antigravity 使用 `%s`），读取标准 PreToolUse JSON 并拦截高危删除命令。",
				res.HookCommand,
				res.HookCommandAgy,
			))
		}
	}
	if res.ConfigTemplatePath != "" {
		guide = append(guide, fmt.Sprintf(
			"4. 可选配置：按需复制 %s 为 lpt.toml（放到仓库根目录或 lpt 同目录），配置 [network].proxy 与 [tavily].keys。",
			filepath.ToSlash(res.ConfigTemplatePath),
		))
	}
	return guide
}

func formatHookCommand(exePath string, agy bool) string {
	cmd := "lpt"
	if strings.TrimSpace(exePath) != "" {
		clean := filepath.ToSlash(exePath)
		if strings.ContainsAny(clean, " \t") {
			cmd = fmt.Sprintf("%q", clean)
		} else {
			cmd = clean
		}
	}
	if agy {
		return cmd + " hook safe-deletion --agy"
	}
	return cmd + " hook safe-deletion"
}

func defaultEmbeddedAssets() fs.FS {
	return litepowers.EmbeddedAssets
}
