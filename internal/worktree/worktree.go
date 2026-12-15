package worktree

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/cheng6563/litepowers/internal/logx"
)

// ExitCodeResidue 表示 Git 已注销 worktree，但目录仍存在被占用的残留文件。
const ExitCodeResidue = 3

// Field 表示一条 key=value 输出项，保持稳定顺序。
type Field struct {
	Key   string
	Value string
}

// Output 汇总一次 worktree 子命令的退出码、结构化键值输出与可选错误文本。
type Output struct {
	ExitCode int
	Fields   []Field
	ErrMsg   string
}

// WriteKV 按 key=value 逐行写入输出流。
func (o Output) WriteKV(w io.Writer) {
	for _, f := range o.Fields {
		fmt.Fprintf(w, "%s=%s\n", f.Key, f.Value)
	}
}

// CreateOptions 控制 worktree create 的可选参数。
type CreateOptions struct {
	Base    string // 基线引用（默认 origin/master，无则 origin/main）
	Parent  string // 显式指定的创建父目录
	NoFetch bool   // 是否跳过远端 fetch
}

// RemoveOptions 控制 worktree remove 的可选参数。
type RemoveOptions struct {
	Force bool // 是否允许删除含未提交改动的 worktree
}

type locateInfo struct {
	SourceRoot     string
	CodeToplevel   string
	CommonDir      string
	InWorktree     bool
	OuterRepo      string
	SessionRoot    string
	SessionMatches bool
}

var gitdirLineRe = regexp.MustCompile(`(?m)^gitdir:\s*(.+?)\s*$`)

// Locate 定位代码路径所属的真实 Git 主检出仓库根、common dir 与当前会话目录归属。
func Locate(codePath string, logger *logx.Logger) Output {
	info, err := locateInternal(codePath)
	if err != nil {
		if logger != nil {
			logger.Info("worktree.locate_failed", "定位 Git 仓库失败", map[string]any{"code_path": codePath, "error": err.Error()})
		}
		return Output{ExitCode: 1, ErrMsg: err.Error()}
	}
	inWt := "no"
	if info.InWorktree {
		inWt = "yes"
	}
	sessMatch := "no"
	if info.SessionMatches {
		sessMatch = "yes"
	}
	if logger != nil {
		logger.Info("worktree.locate", "完成 Git 仓库定位", map[string]any{
			"code_path":       codePath,
			"source_root":     info.SourceRoot,
			"in_worktree":     inWt,
			"session_matches": sessMatch,
		})
	}
	return Output{
		ExitCode: 0,
		Fields: []Field{
			{Key: "source_root", Value: info.SourceRoot},
			{Key: "code_toplevel", Value: info.CodeToplevel},
			{Key: "common_dir", Value: info.CommonDir},
			{Key: "in_worktree", Value: inWt},
			{Key: "outer_repo", Value: info.OuterRepo},
			{Key: "session_root", Value: info.SessionRoot},
			{Key: "session_matches", Value: sessMatch},
		},
	}
}

// Verify 校验指定 worktree 是否真实隶属于目标代码所在仓库且不是主检出目录。
func Verify(wtPath, codePath string, logger *logx.Logger) Output {
	fields, _, err := verifyInternal(wtPath, codePath)
	if err != nil {
		if logger != nil {
			logger.Info("worktree.verify_failed", "校验 worktree 归属失败", map[string]any{
				"worktree":  wtPath,
				"code_path": codePath,
				"error":     err.Error(),
			})
		}
		return Output{ExitCode: 1, ErrMsg: err.Error()}
	}
	if logger != nil {
		logger.Info("worktree.verify", "worktree 归属校验通过", map[string]any{
			"worktree":  wtPath,
			"code_path": codePath,
		})
	}
	return Output{ExitCode: 0, Fields: fields}
}

// Create 在目标代码所属仓库创建工作分支对应的独立 worktree，处理仓内忽略并自动校验归属。
func Create(codePath, branch string, opts CreateOptions, gitStderr io.Writer, logger *logx.Logger) Output {
	if !gitOK("check-ref-format", "--branch", branch) {
		msg := fmt.Sprintf("invalid branch name: %s", branch)
		if logger != nil {
			logger.Info("worktree.create_failed", "分支名不合法", map[string]any{"code_path": codePath, "branch": branch})
		}
		return Output{ExitCode: 1, ErrMsg: msg}
	}
	loc, err := locateInternal(codePath)
	if err != nil {
		if logger != nil {
			logger.Info("worktree.create_failed", "定位目标仓库失败", map[string]any{"code_path": codePath, "branch": branch, "error": err.Error()})
		}
		return Output{ExitCode: 1, ErrMsg: err.Error()}
	}
	repoRoot := loc.SourceRoot
	if gitOK("-C", repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) {
		msg := fmt.Sprintf("branch already exists: %s", branch)
		if logger != nil {
			logger.Info("worktree.create_failed", "分支已存在", map[string]any{"source_root": repoRoot, "branch": branch})
		}
		return Output{ExitCode: 1, ErrMsg: msg}
	}

	parentDir, parentSource, err := resolveParentDir(repoRoot, opts.Parent)
	if err != nil {
		if logger != nil {
			logger.Info("worktree.create_failed", "解析 worktree 父目录失败", map[string]any{"source_root": repoRoot, "parent": opts.Parent, "error": err.Error()})
		}
		return Output{ExitCode: 1, ErrMsg: err.Error()}
	}
	target := filepath.Clean(filepath.Join(parentDir, filepath.FromSlash(branch)))
	if _, statErr := os.Lstat(target); statErr == nil {
		msg := fmt.Sprintf("target exists: %s", filepath.ToSlash(target))
		if logger != nil {
			logger.Info("worktree.create_failed", "目标 worktree 目录已存在", map[string]any{"target": target})
		}
		return Output{ExitCode: 1, ErrMsg: msg}
	}

	var outFields []Field
	// 若创建目录在仓库内部，确保其已被本地 info/exclude 或既有规则忽略。
	excludeRel, err := ensureRepoLocalExclude(repoRoot, parentDir, target)
	if err != nil {
		if logger != nil {
			logger.Info("worktree.create_failed", "写入仓内 info/exclude 失败", map[string]any{"source_root": repoRoot, "target": target, "error": err.Error()})
		}
		return Output{ExitCode: 1, ErrMsg: err.Error()}
	}
	if excludeRel != "" {
		outFields = append(outFields, Field{Key: "exclude_added", Value: excludeRel})
	}

	baseRef, err := resolveBaseRef(repoRoot, opts.Base, opts.NoFetch)
	if err != nil {
		if logger != nil {
			logger.Info("worktree.create_failed", "解析基线分支失败", map[string]any{"source_root": repoRoot, "base": opts.Base, "no_fetch": opts.NoFetch, "error": err.Error()})
		}
		return Output{ExitCode: 1, ErrMsg: err.Error()}
	}

	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		msg := fmt.Sprintf("failed to create parent dir %s: %v", filepath.ToSlash(parentDir), err)
		return Output{ExitCode: 1, ErrMsg: msg}
	}
	if err := gitPassthroughStderr(gitStderr, "-C", repoRoot, "worktree", "add", "-q", "-b", branch, "--", target, baseRef); err != nil {
		msg := "git worktree add failed"
		if logger != nil {
			logger.Info("worktree.create_failed", "git worktree add 执行失败", map[string]any{
				"source_root": repoRoot,
				"branch":      branch,
				"target":      target,
				"base":        baseRef,
				"error":       err.Error(),
			})
		}
		return Output{ExitCode: 1, ErrMsg: msg}
	}

	outFields = append(outFields,
		Field{Key: "base", Value: baseRef},
		Field{Key: "parent_source", Value: parentSource},
	)
	verifyFields, _, err := verifyInternal(target, codePath)
	if err != nil {
		if logger != nil {
			logger.Info("worktree.create_failed", "创建后归属校验失败", map[string]any{"target": target, "error": err.Error()})
		}
		return Output{ExitCode: 1, ErrMsg: err.Error()}
	}
	outFields = append(outFields, verifyFields...)
	if logger != nil {
		logger.Info("worktree.create", "已创建并校验 Git worktree", map[string]any{
			"source_root":   repoRoot,
			"branch":        branch,
			"target":        filepath.ToSlash(target),
			"base":          baseRef,
			"parent_source": parentSource,
			"exclude_added": excludeRel,
		})
	}
	return Output{ExitCode: 0, Fields: outFields}
}

// Remove 校验归属后单次清理指定 worktree，保留分支；若目录有残留文件则确保 Git 注销并返回退出码 3。
func Remove(wtPath, codePath string, opts RemoveOptions, gitStderr io.Writer, logger *logx.Logger) Output {
	_, loc, err := verifyInternal(wtPath, codePath)
	if err != nil {
		if logger != nil {
			logger.Info("worktree.remove_failed", "清理前归属校验失败", map[string]any{
				"worktree":  wtPath,
				"code_path": codePath,
				"error":     err.Error(),
			})
		}
		return Output{ExitCode: 1, ErrMsg: err.Error()}
	}
	fullWt, err := filepath.Abs(wtPath)
	if err != nil {
		return Output{ExitCode: 1, ErrMsg: fmt.Sprintf("resolve worktree path failed: %v", err)}
	}
	fullWt = filepath.Clean(fullWt)

	if !opts.Force {
		dirty, statusErr := gitOutputRaw("-C", fullWt, "status", "--porcelain", "-z")
		if statusErr != nil {
			return Output{ExitCode: 1, ErrMsg: fmt.Sprintf("check worktree status failed: %s", wtPath)}
		}
		if len(dirty) > 0 {
			msg := fmt.Sprintf("worktree has uncommitted changes: %s", wtPath)
			if logger != nil {
				logger.Info("worktree.remove_blocked", "worktree 存在未提交改动，拒绝删除", map[string]any{"worktree": wtPath})
			}
			return Output{ExitCode: 1, ErrMsg: msg}
		}
	}

	adminDir := readWorktreeAdminDir(fullWt)

	// 单次尝试删除，不重试。
	removeArgs := []string{"-C", loc.SourceRoot, "worktree", "remove"}
	if opts.Force {
		removeArgs = append(removeArgs, "--force")
	}
	removeArgs = append(removeArgs, "--", fullWt)
	_ = gitPassthroughStderr(gitStderr, removeArgs...)
	_ = gitOK("-C", loc.SourceRoot, "worktree", "prune")

	if _, statErr := os.Lstat(fullWt); errors.Is(statErr, os.ErrNotExist) {
		if isRegistered(loc.SourceRoot, fullWt) {
			msg := fmt.Sprintf("directory gone but still registered: %s", wtPath)
			if logger != nil {
				logger.Info("worktree.remove_failed", "目录已删除但 Git 仍登记为 worktree", map[string]any{"worktree": wtPath})
			}
			return Output{ExitCode: 1, ErrMsg: msg}
		}
		if logger != nil {
			logger.Info("worktree.remove", "worktree 清理完成", map[string]any{
				"source_root": loc.SourceRoot,
				"worktree":    wtPath,
				"force":       opts.Force,
			})
		}
		return Output{
			ExitCode: 0,
			Fields: []Field{
				{Key: "status", Value: "removed"},
				{Key: "worktree", Value: wtPath},
			},
		}
	}

	// 目录仍有残留：确保 Git 元数据彻底注销（仅允许删除 <common_dir>/worktrees/ 下的管理目录）。
	if isRegistered(loc.SourceRoot, fullWt) {
		if adminDir == "" {
			msg := fmt.Sprintf("remove failed and worktree still registered: %s", wtPath)
			if logger != nil {
				logger.Info("worktree.remove_failed", "删除失败且无法定位 worktree 管理目录", map[string]any{"worktree": wtPath})
			}
			return Output{ExitCode: 1, ErrMsg: msg}
		}
		wantPrefix := canonPath(loc.CommonDir) + "/worktrees/"
		if !strings.HasPrefix(canonPath(adminDir), wantPrefix) {
			msg := fmt.Sprintf("unexpected admin dir: %s", adminDir)
			if logger != nil {
				logger.Info("worktree.remove_failed", "拒绝删除非预期 worktree 管理目录", map[string]any{"admin_dir": adminDir, "common_dir": loc.CommonDir})
			}
			return Output{ExitCode: 1, ErrMsg: msg}
		}
		_ = os.RemoveAll(adminDir)
		_ = gitOK("-C", loc.SourceRoot, "worktree", "prune")
		if isRegistered(loc.SourceRoot, fullWt) {
			msg := fmt.Sprintf("remove failed and worktree still registered: %s", wtPath)
			if logger != nil {
				logger.Info("worktree.remove_failed", "清理管理目录后 worktree 仍处于登记状态", map[string]any{"worktree": wtPath, "admin_dir": adminDir})
			}
			return Output{ExitCode: 1, ErrMsg: msg}
		}
	}

	residue := filepath.ToSlash(fullWt)
	if logger != nil {
		logger.Info("worktree.remove_residue", "worktree 已从 Git 注销但目录仍有残留文件", map[string]any{
			"source_root": loc.SourceRoot,
			"residue":     residue,
		})
	}
	return Output{
		ExitCode: ExitCodeResidue,
		Fields: []Field{
			{Key: "status", Value: "removed_with_residue"},
			{Key: "residue", Value: residue},
			{Key: "note", Value: "leftover files not handled; close programs holding them and delete manually later"},
		},
	}
}

func locateInternal(codePath string) (locateInfo, error) {
	start, err := existingDir(codePath)
	if err != nil {
		return locateInfo{}, err
	}
	top, ok := gitOutput("-C", start, "rev-parse", "--show-toplevel")
	if !ok || top == "" {
		return locateInfo{}, fmt.Errorf("not inside a git repo: %s", codePath)
	}
	common, ok := gitOutput("-C", start, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if !ok || common == "" {
		return locateInfo{}, fmt.Errorf("failed to resolve git common dir: %s", codePath)
	}
	root, ok := mainRoot(start)
	if !ok || root == "" {
		return locateInfo{}, fmt.Errorf("failed to resolve main worktree root: %s", codePath)
	}
	parentOfRoot := filepath.Dir(filepath.Clean(filepath.FromSlash(root)))
	outer := ""
	if parentOfRoot != "" && parentOfRoot != filepath.Clean(filepath.FromSlash(root)) {
		if o, ok := gitOutput("-C", parentOfRoot, "rev-parse", "--show-toplevel"); ok {
			outer = o
		}
	}
	sessRoot := ""
	if cwd, cErr := os.Getwd(); cErr == nil {
		if sr, ok := mainRoot(cwd); ok {
			sessRoot = sr
		}
	}
	return locateInfo{
		SourceRoot:     root,
		CodeToplevel:   top,
		CommonDir:      common,
		InWorktree:     canonPath(top) != canonPath(root),
		OuterRepo:      outer,
		SessionRoot:    sessRoot,
		SessionMatches: sessRoot != "" && canonPath(sessRoot) == canonPath(root),
	}, nil
}

func verifyInternal(wtPath, codePath string) ([]Field, locateInfo, error) {
	absWt, err := filepath.Abs(wtPath)
	if err != nil {
		return nil, locateInfo{}, fmt.Errorf("worktree path invalid: %s", wtPath)
	}
	info, statErr := os.Stat(absWt)
	if statErr != nil || !info.IsDir() {
		return nil, locateInfo{}, fmt.Errorf("worktree path missing: %s", wtPath)
	}
	loc, err := locateInternal(codePath)
	if err != nil {
		return nil, locateInfo{}, err
	}
	actualCommon, ok := gitOutput("-C", absWt, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if !ok || actualCommon == "" {
		return nil, locateInfo{}, fmt.Errorf("not a git dir: %s", wtPath)
	}
	wtop, ok := gitOutput("-C", absWt, "rev-parse", "--show-toplevel")
	if !ok || wtop == "" {
		return nil, locateInfo{}, fmt.Errorf("not a git dir: %s", wtPath)
	}
	if canonPath(actualCommon) != canonPath(loc.CommonDir) {
		return nil, locateInfo{}, fmt.Errorf("worktree belongs to wrong repo: worktree=%s common=%s expected=%s", wtop, actualCommon, loc.CommonDir)
	}
	if canonPath(wtop) == canonPath(loc.SourceRoot) {
		return nil, locateInfo{}, fmt.Errorf("path is the main checkout, not a worktree: %s", wtop)
	}
	branch, _ := gitOutput("-C", absWt, "branch", "--show-current")
	head, _ := gitOutput("-C", absWt, "rev-parse", "HEAD")
	return []Field{
		{Key: "status", Value: "ok"},
		{Key: "worktree", Value: wtop},
		{Key: "source_root", Value: loc.SourceRoot},
		{Key: "branch", Value: branch},
		{Key: "head", Value: head},
	}, loc, nil
}

func resolveParentDir(repoRoot, explicitParent string) (parentDir, source string, err error) {
	raw := strings.TrimSpace(explicitParent)
	if raw != "" {
		if !filepath.IsAbs(raw) {
			cwd, cErr := os.Getwd()
			if cErr != nil {
				return "", "", cErr
			}
			raw = filepath.Join(cwd, raw)
		}
		return filepath.Clean(raw), "arg", nil
	}

	if envDir := strings.TrimSpace(os.Getenv("LITEPOWERS_WORKTREE_DIR")); envDir != "" {
		raw = envDir
		source = "env"
	} else if cfgDir, ok := gitOutput("-C", repoRoot, "config", "--get", "litepowers.worktreeDir"); ok && strings.TrimSpace(cfgDir) != "" {
		raw = strings.TrimSpace(cfgDir)
		source = "project"
	} else {
		raw = ".worktrees"
		source = "default"
	}
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(filepath.FromSlash(repoRoot), raw)
	}
	return filepath.Clean(raw), source, nil
}

func ensureRepoLocalExclude(repoRoot, parentDir, target string) (string, error) {
	cr := canonPath(repoRoot)
	cp := canonPath(parentDir)
	if !strings.HasPrefix(cp, cr+"/") {
		return "", nil
	}
	probe := filepath.Join(target, ".probe")
	if gitOK("-C", repoRoot, "check-ignore", "-q", "--no-index", "--", probe) {
		return "", nil
	}
	excludeFile, ok := gitOutput("-C", repoRoot, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	if !ok || excludeFile == "" {
		return "", fmt.Errorf("failed to resolve info/exclude in %s", repoRoot)
	}

	rel := computeExcludeRel(repoRoot, parentDir, cr, cp)
	excludeFSPath := filepath.FromSlash(excludeFile)
	if err := os.MkdirAll(filepath.Dir(excludeFSPath), 0o755); err != nil {
		return "", fmt.Errorf("create exclude dir failed: %w", err)
	}
	prefix := ""
	if existing, rErr := os.ReadFile(excludeFSPath); rErr == nil && len(existing) > 0 && existing[len(existing)-1] != '\n' {
		prefix = "\n"
	}
	f, err := os.OpenFile(excludeFSPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", fmt.Errorf("open info/exclude failed: %w", err)
	}
	_, wErr := io.WriteString(f, prefix+rel+"\n")
	cErr := f.Close()
	if wErr != nil {
		return "", fmt.Errorf("write info/exclude failed: %w", wErr)
	}
	if cErr != nil {
		return "", fmt.Errorf("close info/exclude failed: %w", cErr)
	}
	if !gitOK("-C", repoRoot, "check-ignore", "-q", "--no-index", "--", probe) {
		return "", fmt.Errorf("target still not ignored: %s", filepath.ToSlash(target))
	}
	return rel, nil
}

func computeExcludeRel(repoRoot, parentDir, canonRoot, canonParent string) string {
	rootClean := resolveWithAncestorSymlinks(filepath.FromSlash(repoRoot))
	parentClean := resolveWithAncestorSymlinks(parentDir)
	if relPath, err := filepath.Rel(rootClean, parentClean); err == nil {
		slash := filepath.ToSlash(relPath)
		if slash != "" && slash != "." && !strings.HasPrefix(slash, "../") && slash != ".." {
			return "/" + strings.Trim(slash, "/") + "/"
		}
	}
	trimmed := strings.Trim(strings.TrimPrefix(canonParent, canonRoot), "/")
	return "/" + trimmed + "/"
}

func resolveBaseRef(repoRoot, explicitBase string, noFetch bool) (string, error) {
	b := strings.TrimSpace(explicitBase)
	if b == "" {
		if !noFetch {
			if gitOK("-C", repoRoot, "fetch", "-q", "origin", "master") {
				return "origin/master", nil
			}
			if gitOK("-C", repoRoot, "fetch", "-q", "origin", "main") {
				return "origin/main", nil
			}
			return "", fmt.Errorf("fetch origin master/main failed in %s", repoRoot)
		}
		for _, candidate := range []string{"origin/master", "origin/main"} {
			if gitOK("-C", repoRoot, "rev-parse", "-q", "--verify", candidate+"^{commit}") {
				return candidate, nil
			}
		}
		return "", errors.New("no origin/master or origin/main")
	}
	if !noFetch && strings.HasPrefix(b, "origin/") {
		if !gitOK("-C", repoRoot, "fetch", "-q", "origin", strings.TrimPrefix(b, "origin/")) {
			return "", fmt.Errorf("fetch failed: %s", b)
		}
	}
	if !gitOK("-C", repoRoot, "rev-parse", "-q", "--verify", b+"^{commit}") {
		return "", fmt.Errorf("base not found: %s", b)
	}
	return b, nil
}

func mainRoot(dir string) (string, bool) {
	if gitOK("-C", dir, "config", "--local", "--get", "core.worktree") {
		common, ok := gitOutput("-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if !ok || common == "" {
			return "", false
		}
		return gitOutput("-C", common, "--git-dir="+common, "rev-parse", "--show-toplevel")
	}
	raw, err := gitOutputRaw("-C", dir, "worktree", "list", "--porcelain", "-z")
	if err != nil || len(raw) == 0 {
		return "", false
	}
	for _, token := range bytes.Split(raw, []byte{0}) {
		s := string(token)
		if strings.HasPrefix(s, "worktree ") {
			return strings.TrimPrefix(s, "worktree "), true
		}
	}
	return "", false
}

func isRegistered(repoRoot, wtPath string) bool {
	want := canonPath(wtPath)
	raw, err := gitOutputRaw("-C", repoRoot, "worktree", "list", "--porcelain", "-z")
	if err != nil || len(raw) == 0 {
		return false
	}
	for _, token := range bytes.Split(raw, []byte{0}) {
		s := string(token)
		if strings.HasPrefix(s, "worktree ") && canonPath(strings.TrimPrefix(s, "worktree ")) == want {
			return true
		}
	}
	return false
}

func readWorktreeAdminDir(wtDir string) string {
	gitFile := filepath.Join(wtDir, ".git")
	info, err := os.Stat(gitFile)
	if err != nil || info.IsDir() {
		return ""
	}
	data, err := os.ReadFile(gitFile)
	if err != nil {
		return ""
	}
	m := gitdirLineRe.FindSubmatch(data)
	if len(m) < 2 {
		return ""
	}
	admin := strings.TrimSpace(string(m[1]))
	if admin == "" {
		return ""
	}
	if !filepath.IsAbs(admin) {
		admin = filepath.Join(wtDir, filepath.FromSlash(admin))
	}
	return filepath.Clean(admin)
}

func existingDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("no existing ancestor for: %s", p)
	}
	cur := filepath.Clean(abs)
	for {
		if info, statErr := os.Stat(cur); statErr == nil && info.IsDir() {
			return cur, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur || parent == "" {
			return "", fmt.Errorf("no existing ancestor for: %s", p)
		}
		cur = parent
	}
}

func canonPath(p string) string {
	resolved := resolveWithAncestorSymlinks(filepath.FromSlash(p))
	slash := filepath.ToSlash(resolved)
	if len(slash) > 1 {
		slash = strings.TrimRight(slash, "/")
	}
	if runtime.GOOS == "windows" {
		slash = strings.ToLower(slash)
	}
	return slash
}

func resolveWithAncestorSymlinks(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	cur := filepath.Clean(abs)
	if eval, err := filepath.EvalSymlinks(cur); err == nil {
		return filepath.Clean(eval)
	}
	// 路径尚不存在时，逐级向上展开首个存在的祖先，再拼接剩余相对段，保持跨平台一致性。
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{eval}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func gitEnv() []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		if upper == "GIT_TERMINAL_PROMPT" || upper == "GCM_INTERACTIVE" {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never")
}

func gitOutput(args ...string) (string, bool) {
	raw, err := gitOutputRaw(args...)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(raw)), true
}

func gitOutputRaw(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Env = gitEnv()
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func gitOK(args ...string) bool {
	cmd := exec.Command("git", args...)
	cmd.Env = gitEnv()
	return cmd.Run() == nil
}

func gitPassthroughStderr(stderr io.Writer, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Env = gitEnv()
	if stderr != nil {
		cmd.Stdout = stderr
		cmd.Stderr = stderr
	}
	return cmd.Run()
}
