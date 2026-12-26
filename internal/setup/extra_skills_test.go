package setup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cheng6563/litepowers/internal/config"
)

func writeTestSkill(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建测试技能目录失败: %v", err)
	}
	content := "---\nname: " + filepath.Base(dir) + "\ndescription: test\n---\n# test\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("写入 SKILL.md 失败: %v", err)
	}
}

func TestSyncExtraSkillsRecursiveDryRunAndLink(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "litepowers")
	if err := os.MkdirAll(filepath.Join(repoDir, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "prompts", "AGENTS.powershell.md"), []byte("# prompt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 构造多层嵌套技能 + 应被跳过的隐藏目录/tests 目录
	extraRoot := filepath.Join(repoDir, DefaultExtraSkillsDirName)
	writeTestSkill(t, filepath.Join(extraRoot, "agent-browser"))
	writeTestSkill(t, filepath.Join(extraRoot, "my-private-skills", "skills", "my-aliyun"))
	writeTestSkill(t, filepath.Join(extraRoot, ".hidden-dir", "ignored-skill"))
	writeTestSkill(t, filepath.Join(extraRoot, "my-private-skills", "tests", "ignored-test-skill"))

	skillsDir := filepath.Join(tmp, "home", ".agents", "skills")
	cacheDir := filepath.Join(tmp, "cache")
	deps := envDeps{
		goos:            "linux",
		homeDir:         func() (string, error) { return filepath.Join(tmp, "home"), nil },
		defaultCacheDir: func() string { return cacheDir },
		exePath:         func() (string, error) { return filepath.Join(repoDir, "bin", "lpt"), nil },
		getwd:           func() (string, error) { return repoDir, nil },
		getenv:          func(string) string { return "" },
		assets:          defaultEmbeddedAssets(),
	}

	// 1. Dry-run 应仅计划，不创建链接
	resDry, err := runWithDeps(context.Background(), nil, Options{
		DryRun:    true,
		SkillsDir: skillsDir,
		RepoDir:   repoDir,
	}, nil, deps)
	if err != nil {
		t.Fatalf("dry-run 失败: %v", err)
	}
	if resDry.ExtraSkillsStatus != "planned" {
		t.Fatalf("期望 ExtraSkillsStatus=planned，实际=%s", resDry.ExtraSkillsStatus)
	}
	wantNames := []string{"agent-browser", "my-aliyun"}
	if !slices.Equal(resDry.ExtraSkills, wantNames) {
		t.Fatalf("期望 ExtraSkills=%v，实际=%v", wantNames, resDry.ExtraSkills)
	}
	if _, statErr := os.Lstat(filepath.Join(skillsDir, "my-aliyun")); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run 不应创建链接")
	}

	// 2. 实际执行应创建目录链接
	resApply, err := runWithDeps(context.Background(), nil, Options{
		DryRun:    false,
		SkillsDir: skillsDir,
		RepoDir:   repoDir,
	}, nil, deps)
	if err != nil {
		t.Fatalf("apply 失败: %v", err)
	}
	if resApply.ExtraSkillsStatus != "linked" {
		t.Fatalf("期望 ExtraSkillsStatus=linked，实际=%s", resApply.ExtraSkillsStatus)
	}
	for _, name := range wantNames {
		dst := filepath.Join(skillsDir, name)
		if !isLinkedSkillDir(dst) {
			fi, fiErr := os.Lstat(dst)
			rl, rlErr := os.Readlink(dst)
			ev, evErr := filepath.EvalSymlinks(dst)
			t.Fatalf("期望 %s 为目录链接 (lstat=%v/%v, readlink=%q/%v, eval=%q/%v)", dst, fi, fiErr, rl, rlErr, ev, evErr)
		}
		if _, err := os.Stat(filepath.Join(dst, "SKILL.md")); err != nil {
			t.Fatalf("通过链接读取 %s/SKILL.md 失败: %v", name, err)
		}
	}

	// 3. 幂等重跑应返回 present
	resAgain, err := runWithDeps(context.Background(), nil, Options{
		DryRun:    false,
		SkillsDir: skillsDir,
		RepoDir:   repoDir,
	}, nil, deps)
	if err != nil {
		t.Fatalf("重跑失败: %v", err)
	}
	if resAgain.ExtraSkillsStatus != "present" {
		t.Fatalf("期望重跑 ExtraSkillsStatus=present，实际=%s", resAgain.ExtraSkillsStatus)
	}
}

func TestSyncExtraSkillsConflictAndProtection(t *testing.T) {
	tmp := t.TempDir()
	root1 := filepath.Join(tmp, "root1")
	root2 := filepath.Join(tmp, "root2")
	skillsDir := filepath.Join(tmp, "skills")

	// 与内置技能重名、跨根重名、以及与已有实体目录冲突
	writeTestSkill(t, filepath.Join(root1, "lp-git-worktrees"))
	writeTestSkill(t, filepath.Join(root1, "dup-skill"))
	writeTestSkill(t, filepath.Join(root2, "dup-skill"))
	writeTestSkill(t, filepath.Join(root1, "existing-real"))
	writeTestSkill(t, filepath.Join(skillsDir, "existing-real"))

	// 配置来自 config.Skills.ExtraDirs
	cfg := &config.Config{
		Skills: config.SkillsConfig{
			ExtraDirs: []string{root1, root2},
		},
	}
	roots := resolveExtraSkillsDirs(nil, cfg, "", tmp)
	if len(roots) != 2 {
		t.Fatalf("期望解析到 2 个扩展目录，实际=%v", roots)
	}

	status, names, notes, err := syncExtraSkills(skillsDir, roots, []string{"lp-git-worktrees"}, false, nil)
	if err != nil {
		t.Fatalf("syncExtraSkills 失败: %v", err)
	}
	if status != "linked" {
		t.Fatalf("期望 status=linked，实际=%s", status)
	}
	if !slices.Equal(names, []string{"dup-skill"}) {
		t.Fatalf("期望仅链接 dup-skill，实际=%v", names)
	}
	if len(notes) < 3 {
		t.Fatalf("期望记录重名与实体目录保护提示，实际 notes=%v", notes)
	}
	if isLinkedSkillDir(filepath.Join(skillsDir, "existing-real")) {
		t.Fatalf("不应覆盖已有的实体技能目录")
	}
}
