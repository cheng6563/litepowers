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
	"slices"
	"sort"
	"strings"

	"github.com/cheng6563/litepowers"
	"github.com/cheng6563/litepowers/internal/config"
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
	// 旧版嵌套包可能只有早期名称或尚未加 lp- 前缀的技能，仍由外部管理。
	legacy := []string{
		"code-as-spec", "delegation", "skill-authoring",
		"project-docs-maintenance", "subagent-delegation-and-review", "skill-creation-and-maintenance",
		"git-worktrees", "systematic-debugging",
	}
	for _, name := range slices.Concat(names, legacy) {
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
	// Windows 上 Go 对目录联接（Junction）不会置 ModeSymlink，但 os.Readlink 可准确识别并返回目标。
	if _, rErr := os.Readlink(cleanDir); rErr == nil {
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

type promptResolveOutput struct {
	PromptPath         string
	PromptSource       string
	PromptLocalDir     string
	PromptProfiles     []PromptProfileResult
	ConfigTemplatePath string
	Notes              []string
}

type localPromptEntry struct {
	Name string
	Path string
	Text string
}

func expandHomeDir(p, home string) string {
	if home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(home, p[2:])
	}
	return p
}

// resolvePromptLocalDir 按 CLI > 配置 > XDG/主目录默认值的顺序确定本机追加提示词目录，并展开 ~ 前缀。
func resolvePromptLocalDir(explicit string, cfg *config.Config, home string, getenv func(string) string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return filepath.Clean(expandHomeDir(s, home))
	}
	if cfg != nil && strings.TrimSpace(cfg.Prompt.LocalDir) != "" {
		return filepath.Clean(expandHomeDir(filepath.FromSlash(strings.TrimSpace(cfg.Prompt.LocalDir)), home))
	}
	if getenv != nil {
		if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
			return filepath.Join(filepath.Clean(expandHomeDir(xdg, home)), "lpt", "prompts")
		}
	}
	if home != "" {
		return filepath.Join(home, ".config", "lpt", "prompts")
	}
	return ""
}

// resolvePrompts 定位基线主提示词并按需合并本机追加片段（local.md 与按工具/档位拆分的 <name>.md）。
func resolvePrompts(
	repoDir string,
	cacheDir string,
	localDir string,
	dryRun bool,
	assets fs.FS,
	exePath string,
	cwd string,
	logger *logx.Logger,
) (promptResolveOutput, error) {
	out := promptResolveOutput{PromptLocalDir: localDir}
	repo := detectLitepowersRepo(repoDir, exePath, cwd)

	var baseBytes []byte
	var err error
	if repo != "" {
		repoPrompt := filepath.Join(repo, "prompts", "AGENTS.powershell.md")
		baseBytes, err = os.ReadFile(repoPrompt)
		if err != nil {
			return out, fmt.Errorf("读取源码仓主提示词失败（%s）: %w", repoPrompt, err)
		}
		out.PromptPath = repoPrompt
		out.PromptSource = "repo"
		cfgTpl := filepath.Join(repo, embeddedConfigFile)
		if info, statErr := os.Stat(cfgTpl); statErr == nil && !info.IsDir() {
			out.ConfigTemplatePath = cfgTpl
		}
	} else {
		baseBytes, err = fs.ReadFile(assets, embeddedPromptFile)
		if err != nil {
			return out, fmt.Errorf("读取内嵌主提示词失败: %w", err)
		}
	}

	commonExtra, profiles, err := loadLocalPromptOverlays(localDir, logger)
	if err != nil {
		return out, err
	}

	hasCommon := commonExtra != ""
	needCache := repo == "" || hasCommon || len(profiles) > 0
	if needCache && strings.TrimSpace(cacheDir) == "" {
		return out, errors.New("无法确定 lpt 缓存目录，无法导出或合并主提示词")
	}

	// 无本机通用 local.md 且脱离仓库时，导出纯内置主提示词到缓存目录。
	if repo == "" && !hasCommon {
		target := filepath.Join(cacheDir, "prompts", "AGENTS.powershell.md")
		status, wErr := syncPromptFile(target, baseBytes, dryRun, logger)
		if wErr != nil {
			return out, fmt.Errorf("导出主提示词失败: %w", wErr)
		}
		out.PromptPath = target
		if status == "planned" {
			out.PromptSource = "planned"
		} else {
			out.PromptSource = "exported"
		}
	}

	baseText := strings.TrimSpace(string(baseBytes))
	if hasCommon {
		mergedBase := joinPromptSections(baseText, commonExtra)
		target := filepath.Join(cacheDir, "prompts", "AGENTS.md")
		status, wErr := syncPromptFile(target, mergedBase, dryRun, logger)
		if wErr != nil {
			return out, fmt.Errorf("写入合并基线主提示词失败: %w", wErr)
		}
		out.PromptPath = target
		if status == "planned" {
			out.PromptSource = "planned"
		} else {
			out.PromptSource = "merged"
		}
	}

	if repo == "" {
		out.ConfigTemplatePath = exportConfigTemplate(cacheDir, dryRun, assets, out.PromptSource == "planned", logger)
	}

	activeProfiles := make(map[string]bool, len(profiles))
	for _, entry := range profiles {
		activeProfiles[strings.ToLower(entry.Name)] = true
		merged := joinPromptSections(baseText, commonExtra, entry.Text)
		target := filepath.Join(cacheDir, "prompts", fmt.Sprintf("AGENTS.%s.md", entry.Name))
		status, wErr := syncPromptFile(target, merged, dryRun, logger)
		if wErr != nil {
			return out, fmt.Errorf("写入档位 %s 合并提示词失败: %w", entry.Name, wErr)
		}
		out.PromptProfiles = append(out.PromptProfiles, PromptProfileResult{
			Name:       entry.Name,
			SourcePath: entry.Path,
			OutputPath: target,
			Status:     status,
		})
	}

	// 清理缓存中已无对应本机 .md（被删除或清空）的陈旧合并文件，避免软链静默读取过期配置。
	if strings.TrimSpace(cacheDir) != "" {
		staleNotes := cleanupStaleMergedPrompts(filepath.Join(cacheDir, "prompts"), hasCommon, activeProfiles, out.PromptPath, dryRun, logger)
		out.Notes = append(out.Notes, staleNotes...)
	}

	if logger != nil && (hasCommon || len(out.PromptProfiles) > 0) {
		logger.Info("setup", "已完成本机提示词追加合并", map[string]any{
			"local_dir":     localDir,
			"has_common":    hasCommon,
			"profile_count": len(out.PromptProfiles),
			"prompt_path":   out.PromptPath,
			"dry_run":       dryRun,
		})
	}
	return out, nil
}

// loadLocalPromptOverlays 读取本机追加提示词目录下的通用 local.md 与按名称拆分的 <name>.md 片段。
func loadLocalPromptOverlays(localDir string, logger *logx.Logger) (common string, profiles []localPromptEntry, err error) {
	if strings.TrimSpace(localDir) == "" {
		return "", nil, nil
	}
	entries, err := os.ReadDir(localDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, nil
		}
		if logger != nil {
			logger.Info("setup.prompt_local_failed", "读取本机追加提示词目录失败", map[string]any{"dir": localDir, "error": err.Error()})
		}
		return "", nil, fmt.Errorf("读取本机追加提示词目录失败（%s）: %w", localDir, err)
	}

	sort.Slice(entries, func(i, j int) bool {
		return strings.ToLower(entries[i].Name()) < strings.ToLower(entries[j].Name())
	})
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".md") || lower == "readme.md" {
			continue
		}
		fullPath := filepath.Join(localDir, name)
		raw, rErr := os.ReadFile(fullPath)
		if rErr != nil {
			if logger != nil {
				logger.Info("setup.prompt_local_failed", "读取本机追加提示词文件失败", map[string]any{"path": fullPath, "error": rErr.Error()})
			}
			return "", nil, fmt.Errorf("读取本机追加提示词文件失败（%s）: %w", fullPath, rErr)
		}
		text := strings.TrimSpace(string(raw))
		if text == "" {
			continue
		}
		if lower == "local.md" {
			common = text
			continue
		}
		profileName := strings.TrimSpace(name[:len(name)-3])
		if profileName == "" {
			continue
		}
		profiles = append(profiles, localPromptEntry{
			Name: profileName,
			Path: fullPath,
			Text: text,
		})
	}
	return common, profiles, nil
}

// cleanupStaleMergedPrompts 清理缓存 prompts 目录中已无对应本机追加源文件的旧合并产物。
func cleanupStaleMergedPrompts(promptsDir string, hasCommon bool, activeProfiles map[string]bool, currentBase string, dryRun bool, logger *logx.Logger) []string {
	entries, err := os.ReadDir(promptsDir)
	if err != nil {
		return nil
	}
	var notes []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		lower := strings.ToLower(name)
		fullPath := filepath.Join(promptsDir, name)
		isStale := false
		if lower == "agents.md" {
			isStale = !hasCommon
		} else if lower != "agents.powershell.md" &&
			len(lower) > len("agents.")+len(".md") &&
			strings.HasPrefix(lower, "agents.") &&
			strings.HasSuffix(lower, ".md") {
			prof := lower[len("agents.") : len(lower)-len(".md")]
			if prof != "" && !activeProfiles[prof] {
				isStale = true
			}
		}
		if !isStale {
			continue
		}
		slashPath := filepath.ToSlash(fullPath)
		baseSlash := filepath.ToSlash(currentBase)
		if dryRun {
			notes = append(notes, fmt.Sprintf("检测到已失效的旧合并提示词 %s（对应本机追加文件已移除或清空，执行时将清理；若 Agent 曾软链该文件请改指 %s）。", slashPath, baseSlash))
			continue
		}
		if rmErr := os.Remove(fullPath); rmErr != nil && !os.IsNotExist(rmErr) {
			if logger != nil {
				logger.Info("setup.prompt_cleanup_failed", "清理失效合并提示词失败", map[string]any{"path": fullPath, "error": rmErr.Error()})
			}
			notes = append(notes, fmt.Sprintf("清理已失效的旧合并提示词 %s 失败：%v", slashPath, rmErr))
			continue
		}
		if logger != nil {
			logger.Info("setup", "已清理失效的旧合并提示词文件", map[string]any{"path": fullPath})
		}
		notes = append(notes, fmt.Sprintf("已清理失效的旧合并提示词 %s（对应本机追加文件已移除或清空，若 Agent 曾软链该文件请改指 %s）。", slashPath, baseSlash))
	}
	return notes
}

func joinPromptSections(parts ...string) []byte {
	nonEmpty := make([]string, 0, len(parts))
	for _, p := range parts {
		normalized := strings.ReplaceAll(p, "\r\n", "\n")
		normalized = strings.ReplaceAll(normalized, "\r", "\n")
		if s := strings.TrimSpace(normalized); s != "" {
			nonEmpty = append(nonEmpty, s)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}
	return []byte(strings.Join(nonEmpty, "\n\n") + "\n")
}

func syncPromptFile(target string, data []byte, dryRun bool, logger *logx.Logger) (string, error) {
	if existing, err := os.ReadFile(target); err == nil && bytes.Equal(existing, data) {
		return "present", nil
	}
	if dryRun {
		return "planned", nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		if logger != nil {
			logger.Info("setup.prompt_failed", "创建提示词输出目录失败", map[string]any{"dir": filepath.Dir(target), "error": err.Error()})
		}
		return "", fmt.Errorf("创建提示词输出目录失败: %w", err)
	}
	if err := os.WriteFile(target, data, 0o644); err != nil {
		if logger != nil {
			logger.Info("setup.prompt_failed", "写入提示词文件失败", map[string]any{"path": target, "error": err.Error()})
		}
		return "", fmt.Errorf("写入提示词文件失败: %w", err)
	}
	if logger != nil {
		logger.Info("setup", "已写入提示词输出文件", map[string]any{"path": target})
	}
	return "written", nil
}

func exportConfigTemplate(cacheDir string, dryRun bool, assets fs.FS, promptPlanned bool, logger *logx.Logger) string {
	cfgData, _ := fs.ReadFile(assets, embeddedConfigFile)
	if len(cfgData) == 0 {
		return ""
	}
	cfgTarget := filepath.Join(cacheDir, embeddedConfigFile)
	if dryRun {
		if info, statErr := os.Stat(cfgTarget); statErr == nil && !info.IsDir() {
			return cfgTarget
		}
		if promptPlanned {
			return cfgTarget
		}
		return ""
	}
	if existing, rErr := os.ReadFile(cfgTarget); rErr == nil && bytes.Equal(existing, cfgData) {
		return cfgTarget
	}
	if mkErr := os.MkdirAll(filepath.Dir(cfgTarget), 0o755); mkErr != nil {
		if logger != nil {
			logger.Info("setup.template_failed", "创建配置模板导出目录失败", map[string]any{"path": cfgTarget, "error": mkErr.Error()})
		}
		return ""
	}
	if wErr := os.WriteFile(cfgTarget, cfgData, 0o644); wErr != nil {
		if logger != nil {
			logger.Info("setup.template_failed", "导出 lpt.toml.example 失败", map[string]any{"path": cfgTarget, "error": wErr.Error()})
		}
		return ""
	}
	return cfgTarget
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

// buildIntegrationGuide 生成面向人类与任意 Agent 的非特化接入指引。
func buildIntegrationGuide(res Result) []string {
	var guide []string
	nonWin := res.Platform != "windows"
	if res.PromptPath != "" {
		p := filepath.ToSlash(res.PromptPath)
		localHint := ""
		if res.PromptLocalDir != "" {
			localHint = fmt.Sprintf("如需为当前工具追加本机专属规则（如轻量/low 子代理模型绑定），可在 %s 放置 local.md 或 <工具名>.md 后重跑 lpt setup。", filepath.ToSlash(res.PromptLocalDir))
		}
		profileHint := ""
		if len(res.PromptProfiles) > 0 {
			items := make([]string, 0, len(res.PromptProfiles))
			for _, pf := range res.PromptProfiles {
				items = append(items, fmt.Sprintf("%s=%s", pf.Name, filepath.ToSlash(pf.OutputPath)))
			}
			profileHint = "各工具合并提示词路径：" + strings.Join(items, "；") + "。"
		}
		if nonWin {
			guide = append(guide, strings.TrimSpace(fmt.Sprintf(
				"1. 主提示词（默认面向 Windows PowerShell，Linux/macOS 可按需参考或跳过）：基线位于 %s。%s请仅将对应文件软链、导入或合并到当前 Agent 读取的唯一全局指令位置，避免重复加载。%s",
				p, profileHint, localHint,
			)))
		} else {
			guide = append(guide, strings.TrimSpace(fmt.Sprintf(
				"1. 主提示词：基线位于 %s。%s请依据当前 Agent 自身规范，仅将对应文件软链、导入或合并到其唯一全局指令位置，避免重复加载。%s",
				p, profileHint, localHint,
			)))
		}
	}
	if res.SkillsDir != "" && res.SkillsStatus != "skipped" {
		hint := "若当前 Agent 不扫描该目录，请按需链接或注册。"
		switch res.SkillsStatus {
		case "managed":
			hint = "嵌套包由外部托管，已跳过导出。请按原托管方式更新并核对实际可用的技能。"
		case "planned":
			hint = "本次仅预览。检查目标目录中的同名技能和本地改动后再执行安装。"
		}
		extraPart := ""
		if len(res.ExtraSkills) > 0 {
			extraPart = fmt.Sprintf("；扩展技能（%s）", strings.Join(res.ExtraSkills, ", "))
		}
		guide = append(guide, fmt.Sprintf(
			"2. 通用技能：目录 %s，内置清单（%s）%s。%s",
			filepath.ToSlash(res.SkillsDir), strings.Join(res.Skills, ", "), extraPart, hint,
		))
	}
	if res.HookCommand != "" {
		if nonWin {
			guide = append(guide, fmt.Sprintf(
				"3. 安全删除守卫 Hook（主要面向 Windows PowerShell；非 Windows 默认放行，可按需配置）：在当前 Agent 的命令执行前（PreToolUse 类）钩子中配置 `%s`（协议选项见 `lpt hook safe-deletion --help`）。",
				res.HookCommand,
			))
		} else {
			guide = append(guide, fmt.Sprintf(
				"3. 安全删除守卫 Hook：在当前 Agent 的命令执行前（PreToolUse 类）钩子中配置 `%s`（协议选项见 `lpt hook safe-deletion --help`），读取标准 Hook JSON 并拦截高危删除命令。",
				res.HookCommand,
			))
		}
	}
	if res.ConfigTemplatePath != "" {
		guide = append(guide, fmt.Sprintf(
			"4. 可选配置：按需复制 %s 为 lpt.toml（放到仓库根目录或 lpt 同目录），配置 [network].proxy、[tavily].keys 与 [prompt].local_dir。",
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
