package setup

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
)

const (
	// DefaultExtraSkillsDirName 是仓库根目录下默认忽略并自动递归扫描的扩展技能目录名。
	DefaultExtraSkillsDirName = "extra-skills"
)

type extraSkillEntry struct {
	Name string
	Dir  string
}

// resolveExtraSkillsDirs 汇总需要递归扫描扩展技能的根目录（仓库默认 extra-skills、配置 extra_dirs 与显式参数）。
func resolveExtraSkillsDirs(explicitDirs []string, cfg *config.Config, repoDir, home string) []string {
	var candidates []string
	if strings.TrimSpace(repoDir) != "" {
		candidates = append(candidates, filepath.Join(repoDir, DefaultExtraSkillsDirName))
	}
	if cfg != nil {
		for _, d := range cfg.Skills.ExtraDirs {
			if s := strings.TrimSpace(d); s != "" {
				candidates = append(candidates, filepath.FromSlash(s))
			}
		}
	}
	for _, d := range explicitDirs {
		if s := strings.TrimSpace(d); s != "" {
			candidates = append(candidates, filepath.FromSlash(s))
		}
	}

	seen := make(map[string]bool, len(candidates))
	var out []string
	for _, raw := range candidates {
		cleaned := filepath.Clean(expandHomeDir(raw, home))
		if abs, err := filepath.Abs(cleaned); err == nil {
			cleaned = abs
		}
		key := cleaned
		if runtime.GOOS == "windows" {
			key = strings.ToLower(cleaned)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if info, err := os.Stat(cleaned); err == nil && info.IsDir() {
			out = append(out, cleaned)
		}
	}
	return out
}

// discoverExtraSkills 递归扫描扩展技能根目录，收集所有包含 SKILL.md 的技能目录。
func discoverExtraSkills(roots []string) ([]extraSkillEntry, []string, error) {
	byName := make(map[string]extraSkillEntry)
	var conflicts []string

	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !d.IsDir() {
				return nil
			}
			if p != root && shouldSkipExtraScanDir(d.Name()) {
				return filepath.SkipDir
			}
			if p != root {
				skillFile := filepath.Join(p, "SKILL.md")
				if info, statErr := os.Stat(skillFile); statErr == nil && !info.IsDir() {
					name := filepath.Base(p)
					key := name
					if runtime.GOOS == "windows" {
						key = strings.ToLower(name)
					}
					if prev, exists := byName[key]; exists {
						conflicts = append(conflicts, fmt.Sprintf(
							"扩展技能 %s 存在重名（已保留 %s，跳过 %s）。",
							name, filepath.ToSlash(prev.Dir), filepath.ToSlash(p),
						))
					} else {
						byName[key] = extraSkillEntry{Name: name, Dir: p}
					}
					return filepath.SkipDir
				}
			}
			return nil
		})
		if err != nil {
			return nil, conflicts, fmt.Errorf("扫描扩展技能目录失败（%s）: %w", root, err)
		}
	}

	entries := make([]extraSkillEntry, 0, len(byName))
	for _, e := range byName {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	return entries, conflicts, nil
}

func shouldSkipExtraScanDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch strings.ToLower(name) {
	case "__pycache__", "node_modules", "tests", "test", "venv", "dist", "build", "target":
		return true
	default:
		return false
	}
}

// syncExtraSkills 将扩展目录中递归发现的技能以目录链接方式引入公共技能目录，避免复制漂移。
func syncExtraSkills(
	skillsDir string,
	roots []string,
	builtinNames []string,
	dryRun bool,
	logger *logx.Logger,
) (status string, skillNames []string, notes []string, err error) {
	if len(roots) == 0 {
		return "skipped", nil, nil, nil
	}
	entries, conflicts, err := discoverExtraSkills(roots)
	notes = append(notes, conflicts...)
	if err != nil {
		if logger != nil {
			logger.Info("setup.extra_skills_failed", "扫描扩展技能目录失败", map[string]any{"roots": roots, "error": err.Error()})
		}
		return "failed", nil, notes, err
	}
	if len(entries) == 0 {
		return "skipped", nil, notes, nil
	}

	builtinSet := make(map[string]bool, len(builtinNames))
	for _, n := range builtinNames {
		if runtime.GOOS == "windows" {
			builtinSet[strings.ToLower(n)] = true
		} else {
			builtinSet[n] = true
		}
	}

	needWrite := false
	for _, entry := range entries {
		key := entry.Name
		if runtime.GOOS == "windows" {
			key = strings.ToLower(entry.Name)
		}
		if builtinSet[key] {
			notes = append(notes, fmt.Sprintf(
				"扩展技能 %s（%s）与内置技能重名，已跳过以免覆盖内置技能。",
				entry.Name, filepath.ToSlash(entry.Dir),
			))
			continue
		}

		dst := filepath.Join(skillsDir, entry.Name)
		if _, lstatErr := os.Lstat(dst); lstatErr == nil {
			if isLinkedSkillDir(dst) {
				if linkPointsToSameDir(dst, entry.Dir) {
					skillNames = append(skillNames, entry.Name)
					continue
				}
				// 目标是悬空链接时允许自动修复重建；指向其他有效目录时保留现场并提示。
				if _, statErr := os.Stat(dst); statErr == nil {
					notes = append(notes, fmt.Sprintf(
						"扩展技能 %s 目标路径 %s 已链接到其他目录，保留原状未覆盖。",
						entry.Name, filepath.ToSlash(dst),
					))
					continue
				}
				needWrite = true
				skillNames = append(skillNames, entry.Name)
				if dryRun {
					continue
				}
				if rmErr := os.Remove(dst); rmErr != nil {
					if logger != nil {
						logger.Info("setup.extra_skills_failed", "清理悬空扩展技能链接失败", map[string]any{"skill": entry.Name, "dst": dst, "error": rmErr.Error()})
					}
					return "failed", skillNames, notes, fmt.Errorf("清理悬空技能链接 %s 失败: %w", dst, rmErr)
				}
			} else {
				notes = append(notes, fmt.Sprintf(
					"扩展技能 %s 目标路径 %s 已存在实体目录，保留原状未覆盖。",
					entry.Name, filepath.ToSlash(dst),
				))
				continue
			}
		} else if !os.IsNotExist(lstatErr) {
			return "failed", skillNames, notes, fmt.Errorf("检查扩展技能目标路径 %s 失败: %w", dst, lstatErr)
		} else {
			needWrite = true
			skillNames = append(skillNames, entry.Name)
			if dryRun {
				continue
			}
		}

		if mkErr := os.MkdirAll(skillsDir, 0o755); mkErr != nil {
			return "failed", skillNames, notes, fmt.Errorf("创建公共技能目录 %s 失败: %w", skillsDir, mkErr)
		}
		if linkErr := createDirLink(entry.Dir, dst); linkErr != nil {
			if logger != nil {
				logger.Info("setup.extra_skills_failed", "创建扩展技能目录链接失败", map[string]any{
					"skill": entry.Name,
					"src":   entry.Dir,
					"dst":   dst,
					"error": linkErr.Error(),
				})
			}
			return "failed", skillNames, notes, fmt.Errorf("链接扩展技能 %s 失败: %w", entry.Name, linkErr)
		}
	}

	if len(skillNames) == 0 {
		return "skipped", nil, notes, nil
	}
	if !needWrite {
		return "present", skillNames, notes, nil
	}
	if dryRun {
		return "planned", skillNames, notes, nil
	}
	if logger != nil {
		logger.Info("setup", "已链接扩展技能到公共技能目录", map[string]any{
			"skills_dir": skillsDir,
			"roots":      roots,
			"skills":     skillNames,
		})
	}
	return "linked", skillNames, notes, nil
}

func linkPointsToSameDir(linkPath, targetDir string) bool {
	a := resolveDirRealPath(linkPath)
	b := resolveDirRealPath(targetDir)
	if a == "" || b == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func resolveDirRealPath(p string) string {
	cur := filepath.Clean(p)
	for i := 0; i < 8; i++ {
		target, err := os.Readlink(cur)
		if err != nil {
			break
		}
		target = strings.TrimPrefix(target, `\\?\`)
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		cur = filepath.Clean(target)
	}
	if eval, err := filepath.EvalSymlinks(cur); err == nil {
		cur = filepath.Clean(strings.TrimPrefix(eval, `\\?\`))
	} else if abs, err := filepath.Abs(cur); err == nil {
		cur = filepath.Clean(abs)
	}
	return cur
}

// createDirLink 为扩展技能创建目录链接；Windows 无符号链接权限时自动回退为免提权目录联接（Junction）。
func createDirLink(srcDir, dstLink string) error {
	if err := os.Symlink(srcDir, dstLink); err == nil {
		return nil
	} else if runtime.GOOS != "windows" {
		return err
	}
	cmd := exec.Command("cmd", "/c", "mklink", "/J", dstLink, srcDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mklink /J 失败（%s）: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}
