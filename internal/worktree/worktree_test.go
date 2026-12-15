package worktree

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)
	cmd := exec.Command("git", fullArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (dir=%s) 失败: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func makeRepoWithOrigin(t *testing.T, baseDir, repoDir, defaultBranch string) {
	t.Helper()
	remoteDir := filepath.Join(baseDir, "remotes", filepath.Base(repoDir)+".git")
	if err := os.MkdirAll(filepath.Dir(remoteDir), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, "", "-c", "init.defaultBranch="+defaultBranch, "init", "-q", "--bare", remoteDir)
	runGit(t, "", "-c", "init.defaultBranch="+defaultBranch, "init", "-q", repoDir)
	if err := os.MkdirAll(filepath.Join(repoDir, "src", "main"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "src", "main", "App.java"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "-A")
	runGit(t, repoDir, "commit", "-qm", "init")
	runGit(t, repoDir, "remote", "add", "origin", remoteDir)
	runGit(t, repoDir, "push", "-q", "origin", defaultBranch)
}

func fieldMap(out Output) map[string]string {
	m := make(map[string]string, len(out.Fields))
	for _, f := range out.Fields {
		m[f.Key] = f.Value
	}
	return m
}

func TestWorktreeFullRegressionSuite(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("本机未安装 git，跳过 worktree 集成回归测试")
	}
	t.Setenv("LITEPOWERS_WORKTREE_DIR", "")

	baseDir := t.TempDir()
	outer := filepath.Join(baseDir, "sc prod 中文")
	makeRepoWithOrigin(t, baseDir, outer, "master")

	gitignore := "fd-git-repo/\nsc-git-repo/\n.claude/worktrees/\n"
	if err := os.WriteFile(filepath.Join(outer, ".gitignore"), []byte(gitignore), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, outer, "add", ".gitignore")
	runGit(t, outer, "commit", "-qm", "ign")
	runGit(t, outer, "push", "-q", "origin", "master")

	fdRepo := filepath.Join(outer, "fd-git-repo")
	scRepo := filepath.Join(outer, "sc-git-repo")
	makeRepoWithOrigin(t, baseDir, fdRepo, "master")
	makeRepoWithOrigin(t, baseDir, scRepo, "main")
	runGit(t, scRepo, "checkout", "-qb", "stale-local")

	scRemote := filepath.Join(baseDir, "remotes", "sc-git-repo.git")
	runGit(t, outer, "-c", "protocol.file.allow=always", "submodule", "add", "-q", scRemote, "nested/child")
	runGit(t, outer, "commit", "-qm", "submodule")

	// 模拟会话工作目录落在外层仓库（与嵌套仓防落错仓回归场景一致）。
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(outer); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	// 1. locate：子仓已有文件、尚不存在的深层路径、外层仓、Git 子模块
	out := Locate(filepath.Join(fdRepo, "src", "main", "App.java"), nil)
	if out.ExitCode != 0 {
		t.Fatalf("locate fd 失败: %+v", out)
	}
	fm := fieldMap(out)
	if canonPath(fm["source_root"]) != canonPath(fdRepo) || fm["session_matches"] != "no" {
		t.Fatalf("locate fd 字段异常: %+v", fm)
	}

	out = Locate(filepath.Join(scRepo, "src", "new", "dir", "New.java"), nil)
	if out.ExitCode != 0 || canonPath(fieldMap(out)["source_root"]) != canonPath(scRepo) {
		t.Fatalf("locate 尚不存在路径失败: %+v", out)
	}

	out = Locate(filepath.Join(outer, "a.txt"), nil)
	if out.ExitCode != 0 || fieldMap(out)["session_matches"] != "yes" {
		t.Fatalf("locate outer 失败: %+v", out)
	}

	subChild := filepath.Join(outer, "nested", "child")
	out = Locate(filepath.Join(subChild, "a.txt"), nil)
	fm = fieldMap(out)
	if out.ExitCode != 0 || canonPath(fm["source_root"]) != canonPath(subChild) || fm["in_worktree"] != "no" {
		t.Fatalf("locate submodule 失败: %+v", out)
	}

	// 2. create：master 默认、main 默认、info/exclude 写入且不生成 .gitignore
	var stderr bytes.Buffer
	out = Create(filepath.Join(fdRepo, "src"), "feat/x", CreateOptions{}, &stderr, nil)
	if out.ExitCode != 0 {
		t.Fatalf("create feat/x 失败: %+v stderr=%s", out, stderr.String())
	}
	fm = fieldMap(out)
	fdWt := filepath.Join(fdRepo, ".worktrees", "feat", "x")
	if canonPath(fm["worktree"]) != canonPath(fdWt) || fm["base"] != "origin/master" || fm["parent_source"] != "default" || fm["exclude_added"] != "/.worktrees/" {
		t.Fatalf("create feat/x 输出不符合预期: %+v", fm)
	}
	exclContent, err := os.ReadFile(filepath.Join(fdRepo, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(exclContent), "/.worktrees/") {
		t.Fatalf("info/exclude 未写入 /.worktrees/: %q err=%v", string(exclContent), err)
	}
	if _, err := os.Stat(filepath.Join(fdRepo, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("不应生成 .gitignore")
	}

	out = Create(filepath.Join(scRepo, "a.txt"), "fix-1", CreateOptions{}, &stderr, nil)
	if out.ExitCode != 0 || fieldMap(out)["base"] != "origin/main" {
		t.Fatalf("create fix-1 (origin/main) 失败: %+v", out)
	}
	if !gitOK("-C", scRepo, "check-ignore", "-q", "--no-index", "--", ".worktrees/fix-1/a.txt") {
		t.Fatalf("sc-git-repo worktree 未被忽略")
	}
	if runGit(t, outer, "status", "--porcelain") != "" || runGit(t, scRepo, "status", "--porcelain") != "" {
		t.Fatalf("创建 worktree 后仓库状态不应变脏")
	}

	// 3. 异常校验：重复分支、非法分支、不存在远端基线、非 Git 目录
	if Create(fdRepo, "feat/x", CreateOptions{}, &stderr, nil).ExitCode == 0 {
		t.Fatalf("重复分支应失败")
	}
	if Create(fdRepo, "bad..name", CreateOptions{}, &stderr, nil).ExitCode == 0 {
		t.Fatalf("非法分支名应失败")
	}
	if Create(fdRepo, "y", CreateOptions{Base: "origin/nope"}, &stderr, nil).ExitCode == 0 {
		t.Fatalf("不存在的 origin/nope 应失败")
	}
	nonRepo := t.TempDir()
	if Locate(nonRepo, nil).ExitCode == 0 {
		t.Fatalf("非 Git 目录 locate 应失败")
	}

	// 4. verify：正常、错仓、主检出；以及从 worktree 内 locate
	if Verify(fdWt, filepath.Join(fdRepo, "src"), nil).ExitCode != 0 {
		t.Fatalf("verify 正常 worktree 应通过")
	}
	if Verify(fdWt, scRepo, nil).ExitCode == 0 {
		t.Fatalf("verify 错仓应失败")
	}
	if Verify(fdRepo, fdRepo, nil).ExitCode == 0 {
		t.Fatalf("verify 主检出目录应失败")
	}
	out = Locate(filepath.Join(fdWt, "a.txt"), nil)
	fm = fieldMap(out)
	if out.ExitCode != 0 || canonPath(fm["source_root"]) != canonPath(fdRepo) || fm["in_worktree"] != "yes" {
		t.Fatalf("从 worktree 内 locate 异常: %+v", fm)
	}

	// 5. remove：有未提交改动拒绝、--force 删除、干净删除
	if err := os.WriteFile(filepath.Join(fdWt, "a.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if Remove(fdWt, fdRepo, RemoveOptions{}, &stderr, nil).ExitCode == 0 {
		t.Fatalf("存在未提交改动且无 --force 时应拒绝删除")
	}
	if out := Remove(fdWt, fdRepo, RemoveOptions{Force: true}, &stderr, nil); out.ExitCode != 0 || fieldMap(out)["status"] != "removed" {
		t.Fatalf("--force 删除失败: %+v", out)
	}
	scWt := filepath.Join(scRepo, ".worktrees", "fix-1")
	if out := Remove(scWt, scRepo, RemoveOptions{}, &stderr, nil); out.ExitCode != 0 || fieldMap(out)["status"] != "removed" {
		t.Fatalf("干净 worktree 删除失败: %+v", out)
	}

	// 6. 四级目录优先级：arg > env > project > default + 相对路径 + --no-fetch + exclude 幂等
	envDir := filepath.Join(outer, "env wt 目录")
	runGit(t, fdRepo, "config", "litepowers.worktreeDir", "wt-proj")

	out = Create(fdRepo, "o-proj", CreateOptions{NoFetch: true}, &stderr, nil)
	fm = fieldMap(out)
	if out.ExitCode != 0 || canonPath(fm["worktree"]) != canonPath(filepath.Join(fdRepo, "wt-proj", "o-proj")) || fm["parent_source"] != "project" || fm["exclude_added"] != "/wt-proj/" {
		t.Fatalf("project 配置目录异常: %+v", out)
	}

	t.Setenv("LITEPOWERS_WORKTREE_DIR", envDir)
	out = Create(fdRepo, "o-env", CreateOptions{NoFetch: true}, &stderr, nil)
	fm = fieldMap(out)
	if out.ExitCode != 0 || canonPath(fm["worktree"]) != canonPath(filepath.Join(envDir, "o-env")) || fm["parent_source"] != "env" {
		t.Fatalf("env 覆盖目录异常: %+v", out)
	}

	argDir := filepath.Join(fdRepo, "wt-arg")
	out = Create(fdRepo, "o-arg", CreateOptions{Parent: argDir, NoFetch: true}, &stderr, nil)
	fm = fieldMap(out)
	if out.ExitCode != 0 || canonPath(fm["worktree"]) != canonPath(filepath.Join(argDir, "o-arg")) || fm["parent_source"] != "arg" || fm["exclude_added"] != "/wt-arg/" {
		t.Fatalf("arg 覆盖目录异常: %+v", out)
	}

	t.Setenv("LITEPOWERS_WORKTREE_DIR", "wt-envrel")
	out = Create(fdRepo, "o-envrel", CreateOptions{NoFetch: true}, &stderr, nil)
	fm = fieldMap(out)
	if out.ExitCode != 0 || canonPath(fm["worktree"]) != canonPath(filepath.Join(fdRepo, "wt-envrel", "o-envrel")) {
		t.Fatalf("env 相对路径异常: %+v", out)
	}

	t.Setenv("LITEPOWERS_WORKTREE_DIR", "")
	runGit(t, fdRepo, "config", "--unset", "litepowers.worktreeDir")

	if runGit(t, fdRepo, "status", "--porcelain") != "" {
		t.Fatalf("四级优先级创建后 fdRepo 状态不应变脏")
	}

	// 7. 残留文件场景（退出码 3、Git 注销、文件仍在、分支保留）
	out = Create(fdRepo, "res-1", CreateOptions{NoFetch: true}, &stderr, nil)
	if out.ExitCode != 0 {
		t.Fatalf("create res-1 失败: %+v", out)
	}
	// 确认 /.worktrees/ 在 info/exclude 里仅出现一次（幂等）。
	exclBytes, _ := os.ReadFile(filepath.Join(fdRepo, ".git", "info", "exclude"))
	count := 0
	for _, line := range strings.Split(strings.ReplaceAll(string(exclBytes), "\r\n", "\n"), "\n") {
		if line == "/.worktrees/" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("info/exclude 中 /.worktrees/ 应仅出现 1 次，实际 %d 次", count)
	}

	resWt := filepath.Join(fdRepo, ".worktrees", "res-1")
	lockedFile := filepath.Join(resWt, "src", "main", "App.java")
	if runtime.GOOS == "windows" {
		// Windows 上持有打开句柄即可真实触发文件占用残留。
		f, openErr := os.OpenFile(lockedFile, os.O_RDWR, 0)
		if openErr != nil {
			t.Fatal(openErr)
		}
		t.Cleanup(func() { _ = f.Close() })
		out = Remove(resWt, fdRepo, RemoveOptions{}, &stderr, nil)
		_ = f.Close()
	} else {
		if os.Geteuid() == 0 {
			t.Skip("root 用户下 chmod 555 无法阻止删除，跳过 POSIX 残留模拟")
		}
		lockDir := filepath.Join(resWt, "src", "main")
		if chErr := os.Chmod(lockDir, 0o555); chErr != nil {
			t.Fatal(chErr)
		}
		t.Cleanup(func() { _ = os.Chmod(lockDir, 0o755) })
		out = Remove(resWt, fdRepo, RemoveOptions{}, &stderr, nil)
		_ = os.Chmod(lockDir, 0o755)
	}

	if out.ExitCode != ExitCodeResidue {
		t.Fatalf("残留场景期望退出码 3，实际 %d: %+v", out.ExitCode, out)
	}
	fm = fieldMap(out)
	if fm["status"] != "removed_with_residue" || canonPath(fm["residue"]) != canonPath(resWt) || !strings.Contains(fm["note"], "leftover files") {
		t.Fatalf("残留输出字段异常: %+v", fm)
	}
	if isRegistered(fdRepo, resWt) {
		t.Fatalf("残留退出后 worktree 应已从 Git 注销")
	}
	if _, statErr := os.Stat(lockedFile); statErr != nil {
		t.Fatalf("残留场景被占用文件应保留未强删: %v", statErr)
	}
	if !gitOK("-C", fdRepo, "show-ref", "--verify", "--quiet", "refs/heads/res-1") {
		t.Fatalf("remove 后分支 res-1 应保留")
	}
}
