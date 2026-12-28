package sshx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/cheng6563/litepowers/internal/logx"
)

// SyncOptions 定义 lpt ssh sync 目录增量同步的参数。
type SyncOptions struct {
	CommonOptions
	Source   string   // 源目录（本地目录或 host:/remote/dir）
	Dest     string   // 目标目录（host:/remote/dir 或本地目录）
	Excludes []string // 排除规则列表（同步与 --delete 均遵守）
	DryRun   bool     // 仅预览变更计划，不写入或删除任何文件
	Delete   bool     // 删除目标目录中源端不存在的多余文件（跳过命中 --exclude 的文件）
	Checksum bool     // 使用 SHA-256 校验文件内容差异，而非仅比对大小与修改时间
}

// SyncResult 记录一次增量同步的汇总与详细清单。
type SyncResult struct {
	Direction   string   `json:"direction"`          // upload 或 download
	Host        string   `json:"host"`               // 远端主机
	Source      string   `json:"source"`             // 源目录
	Dest        string   `json:"dest"`               // 目标目录
	DryRun      bool     `json:"dry_run"`            // 是否为预览模式
	Transferred []string `json:"transferred"`        // 需要/已传输的相对路径列表
	Deleted     []string `json:"deleted"`            // 需要/已删除的相对路径列表
	Unchanged   int      `json:"unchanged"`          // 未变动跳过的文件数
	Bytes       int64    `json:"bytes"`              // 实际传输原始字节数
}

// fileMeta 表示参与增量比对的单个常规文件元信息。
type fileMeta struct {
	RelPath string
	Size    int64
	Mtime   int64  // Unix 秒级时间戳
	SHA256  string // 仅 --checksum 时填充
}

// Sync 在本地目录与远端目录之间执行增量文件同步（仅传输差异文件，不依赖远端 rsync）。
func Sync(ctx context.Context, opts SyncOptions, logger *logx.Logger) (SyncResult, error) {
	srcEp, err := ParseEndpoint(opts.Source)
	if err != nil {
		return SyncResult{}, fmt.Errorf("解析源目录失败：%w", err)
	}
	dstEp, err := ParseEndpoint(opts.Dest)
	if err != nil {
		return SyncResult{}, fmt.Errorf("解析目标目录失败：%w", err)
	}
	if srcEp.IsRemote == dstEp.IsRemote {
		return SyncResult{}, errors.New("lpt ssh sync 要求源与目标一端为本地目录、另一端为 host:/path 远端目录")
	}

	runCtx, cancel := withOptionalTimeout(ctx, opts.Timeout)
	defer cancel()

	if !srcEp.IsRemote && dstEp.IsRemote {
		res, err := syncUpload(runCtx, srcEp.Path, dstEp.Host, dstEp.Path, opts, logger)
		return res, wrapTimeoutErr(runCtx, opts.Timeout, err)
	}
	res, err := syncDownload(runCtx, srcEp.Host, srcEp.Path, dstEp.Path, opts, logger)
	return res, wrapTimeoutErr(runCtx, opts.Timeout, err)
}

func syncUpload(ctx context.Context, localDir, host, remoteDir string, opts SyncOptions, logger *logx.Logger) (SyncResult, error) {
	info, err := os.Stat(localDir)
	if err != nil {
		return SyncResult{}, fmt.Errorf("读取本地源目录失败：%w", err)
	}
	if !info.IsDir() {
		return SyncResult{}, fmt.Errorf("本地源路径不是目录（单文件请使用 lpt ssh cp）：%s", localDir)
	}

	res := SyncResult{
		Direction:   "upload",
		Host:        host,
		Source:      localDir,
		Dest:        remoteDir,
		DryRun:      opts.DryRun,
		Transferred: []string{},
		Deleted:     []string{},
	}

	if logger != nil {
		logger.Info("ssh.sync_start", "开始增量上传同步", map[string]any{
			"host":     host,
			"source":   localDir,
			"dest":     remoteDir,
			"dry_run":  opts.DryRun,
			"delete":   opts.Delete,
			"checksum": opts.Checksum,
			"excludes": opts.Excludes,
			"pass_env": opts.PassEnv,
		})
	}

	localMap, err := scanLocalManifest(localDir, opts.Excludes, opts.Checksum)
	if err != nil {
		return res, fmt.Errorf("扫描本地目录失败：%w", err)
	}
	remoteMap, err := scanRemoteManifest(ctx, host, remoteDir, opts.Excludes, opts.Checksum, opts.CommonOptions)
	if err != nil {
		if logger != nil {
			logger.Info("ssh.sync_failed", "扫描远端目标目录清单失败", map[string]any{
				"host":  host,
				"dest":  remoteDir,
				"error": err.Error(),
			})
		}
		return res, err
	}

	toTransfer, toDelete, unchanged := diffManifests(localMap, remoteMap, opts.Delete, opts.Checksum)
	res.Transferred = toTransfer
	res.Deleted = toDelete
	res.Unchanged = unchanged

	if opts.DryRun {
		if logger != nil {
			logger.Info("ssh.sync_dry_run", "增量上传预览完成", map[string]any{
				"host":        host,
				"transferred": len(toTransfer),
				"deleted":     len(toDelete),
				"unchanged":   unchanged,
			})
		}
		return res, nil
	}

	if len(toTransfer) > 0 {
		_, totalBytes, err := streamUploadTarEntries(ctx, localDir, toTransfer, host, remoteDir, opts.CommonOptions)
		if err != nil {
			if logger != nil {
				logger.Info("ssh.sync_failed", "推送差异文件失败", map[string]any{
					"host":  host,
					"dest":  remoteDir,
					"files": len(toTransfer),
					"error": err.Error(),
				})
			}
			return res, err
		}
		res.Bytes = totalBytes
	}

	if len(toDelete) > 0 {
		if err := deleteRemoteFiles(ctx, host, remoteDir, toDelete, opts.CommonOptions); err != nil {
			if logger != nil {
				logger.Info("ssh.sync_failed", "清理远端多余文件失败", map[string]any{
					"host":  host,
					"dest":  remoteDir,
					"files": len(toDelete),
					"error": err.Error(),
				})
			}
			return res, err
		}
	}

	if logger != nil {
		logger.Info("ssh.sync_ok", "增量上传同步完成", map[string]any{
			"host":        host,
			"dest":        remoteDir,
			"transferred": len(toTransfer),
			"deleted":     len(toDelete),
			"unchanged":   unchanged,
			"bytes":       res.Bytes,
		})
	}
	return res, nil
}

func syncDownload(ctx context.Context, host, remoteDir, localDir string, opts SyncOptions, logger *logx.Logger) (SyncResult, error) {
	res := SyncResult{
		Direction:   "download",
		Host:        host,
		Source:      remoteDir,
		Dest:        localDir,
		DryRun:      opts.DryRun,
		Transferred: []string{},
		Deleted:     []string{},
	}

	if logger != nil {
		logger.Info("ssh.sync_start", "开始增量下载同步", map[string]any{
			"host":     host,
			"source":   remoteDir,
			"dest":     localDir,
			"dry_run":  opts.DryRun,
			"delete":   opts.Delete,
			"checksum": opts.Checksum,
			"excludes": opts.Excludes,
			"pass_env": opts.PassEnv,
		})
	}

	remoteMap, err := scanRemoteManifestStrict(ctx, host, remoteDir, opts.Excludes, opts.Checksum, opts.CommonOptions)
	if err != nil {
		if logger != nil {
			logger.Info("ssh.sync_failed", "扫描远端源目录清单失败", map[string]any{
				"host":   host,
				"source": remoteDir,
				"error":  err.Error(),
			})
		}
		return res, err
	}

	var localMap map[string]fileMeta
	if st, statErr := os.Stat(localDir); statErr == nil {
		if !st.IsDir() {
			return res, fmt.Errorf("本地目标路径已存在且不是目录：%s", localDir)
		}
		localMap, err = scanLocalManifest(localDir, opts.Excludes, opts.Checksum)
		if err != nil {
			return res, fmt.Errorf("扫描本地目标目录失败：%w", err)
		}
	} else if errors.Is(statErr, os.ErrNotExist) {
		localMap = map[string]fileMeta{}
	} else {
		return res, fmt.Errorf("检查本地目标目录失败：%w", statErr)
	}

	toTransfer, toDelete, unchanged := diffManifests(remoteMap, localMap, opts.Delete, opts.Checksum)
	res.Transferred = toTransfer
	res.Deleted = toDelete
	res.Unchanged = unchanged

	if opts.DryRun {
		if logger != nil {
			logger.Info("ssh.sync_dry_run", "增量下载预览完成", map[string]any{
				"host":        host,
				"transferred": len(toTransfer),
				"deleted":     len(toDelete),
				"unchanged":   unchanged,
			})
		}
		return res, nil
	}

	if len(toTransfer) > 0 {
		totalBytes, err := streamDownloadTarEntries(ctx, host, remoteDir, toTransfer, localDir, opts.Excludes, opts.CommonOptions)
		if err != nil {
			if logger != nil {
				logger.Info("ssh.sync_failed", "拉取差异文件失败", map[string]any{
					"host":   host,
					"source": remoteDir,
					"files":  len(toTransfer),
					"error":  err.Error(),
				})
			}
			return res, err
		}
		res.Bytes = totalBytes
	}

	if len(toDelete) > 0 {
		absRoot, err := filepath.Abs(localDir)
		if err != nil {
			return res, err
		}
		for _, rel := range toDelete {
			target := filepath.Join(absRoot, filepath.FromSlash(rel))
			if !isWithinDir(absRoot, target) {
				return res, fmt.Errorf("拦截越界本地删除路径：%s", rel)
			}
			if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				return res, fmt.Errorf("删除本地多余文件失败（%s）：%w", rel, err)
			}
		}
	}

	if logger != nil {
		logger.Info("ssh.sync_ok", "增量下载同步完成", map[string]any{
			"host":        host,
			"source":      remoteDir,
			"dest":        localDir,
			"transferred": len(toTransfer),
			"deleted":     len(toDelete),
			"unchanged":   unchanged,
			"bytes":       res.Bytes,
		})
	}
	return res, nil
}

// diffManifests 对比源与目标文件清单，返回需要传输的路径、需要删除的路径以及未变动文件数。
func diffManifests(src, dst map[string]fileMeta, allowDelete, checksum bool) (toTransfer []string, toDelete []string, unchanged int) {
	toTransfer = make([]string, 0)
	toDelete = make([]string, 0)

	for rel, sm := range src {
		dm, exists := dst[rel]
		if !exists {
			toTransfer = append(toTransfer, rel)
			continue
		}
		if sm.Size != dm.Size {
			toTransfer = append(toTransfer, rel)
			continue
		}
		if checksum {
			if sm.SHA256 != dm.SHA256 {
				toTransfer = append(toTransfer, rel)
				continue
			}
		} else {
			diff := sm.Mtime - dm.Mtime
			if diff < 0 {
				diff = -diff
			}
			// 容忍 1 秒文件系统/tar 时间戳精度误差。
			if diff > 1 {
				toTransfer = append(toTransfer, rel)
				continue
			}
		}
		unchanged++
	}

	if allowDelete {
		for rel := range dst {
			if _, exists := src[rel]; !exists {
				toDelete = append(toDelete, rel)
			}
		}
	}

	sort.Strings(toTransfer)
	sort.Strings(toDelete)
	return toTransfer, toDelete, unchanged
}

// scanLocalManifest 扫描本地目录常规文件清单（支持 --exclude 与可选 SHA-256）。
func scanLocalManifest(root string, excludes []string, checksum bool) (map[string]fileMeta, error) {
	out := make(map[string]fileMeta)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		relPosix := filepath.ToSlash(rel)
		if shouldExclude(relPosix, excludes) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		meta := fileMeta{
			RelPath: relPosix,
			Size:    info.Size(),
			Mtime:   info.ModTime().Unix(),
		}
		if checksum {
			sum, err := sha256File(p)
			if err != nil {
				return err
			}
			meta.SHA256 = sum
		}
		out[relPosix] = meta
		return nil
	})
	return out, err
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// buildRemoteManifestScript 生成跨 Linux/BusyBox/macOS 的远端目录清单扫描脚本（有 python3 时走快速扫描，否则降级 POSIX find+stat）。
func buildRemoteManifestScript(remoteDir string, mustExist, checksum bool) string {
	csFlag := "0"
	if checksum {
		csFlag = "1"
	}
	missingAction := "exit 0"
	if mustExist {
		missingAction = `echo "remote directory not found: $_dir" >&2; exit 1`
	}

	return fmt.Sprintf(`set -eu
_dir=%s
_cs=%s
if [ ! -d "$_dir" ]; then
  %s
fi
if command -v python3 >/dev/null 2>&1; then
  python3 - "$_dir" "$_cs" <<'PYEOF'
import hashlib, os, sys
root = sys.argv[1]
cs = sys.argv[2] == "1"
for cur, dirs, files in os.walk(root):
    dirs.sort()
    files.sort()
    for fn in files:
        full = os.path.join(cur, fn)
        if os.path.islink(full) or not os.path.isfile(full):
            continue
        st = os.stat(full)
        rel = os.path.relpath(full, root).replace(os.sep, "/")
        h = "-"
        if cs:
            m = hashlib.sha256()
            with open(full, "rb") as f:
                for blk in iter(lambda: f.read(65536), b""):
                    m.update(blk)
            h = m.hexdigest()
        sys.stdout.write(f"F\t{st.st_size}\t{int(st.st_mtime)}\t{h}\t{rel}\n")
PYEOF
  exit 0
fi
cd "$_dir"
_stat_fmt="gnu"
if ! stat -c '%%s %%Y' . >/dev/null 2>&1; then
  _stat_fmt="bsd"
fi
find . -type f | while IFS= read -r _p; do
  _rel="${_p#./}"
  if [ "$_stat_fmt" = "gnu" ]; then
    _meta=$(stat -c '%%s %%Y' "$_p")
  else
    _meta=$(stat -f '%%z %%m' "$_p")
  fi
  _sz=${_meta%% *}
  _mt=${_meta#* }
  _h="-"
  if [ "$_cs" = "1" ]; then
    if command -v sha256sum >/dev/null 2>&1; then
      _h=$(sha256sum "$_p" | awk '{print $1}')
    else
      _h=$(shasum -a 256 "$_p" | awk '{print $1}')
    fi
  fi
  printf 'F\t%%s\t%%s\t%%s\t%%s\n' "$_sz" "$_mt" "$_h" "$_rel"
done
`, shellQuote(remoteDir), csFlag, missingAction)
}

func scanRemoteManifest(ctx context.Context, host, remoteDir string, excludes []string, checksum bool, opts CommonOptions) (map[string]fileMeta, error) {
	return runRemoteManifestScan(ctx, host, remoteDir, false, excludes, checksum, opts)
}

func scanRemoteManifestStrict(ctx context.Context, host, remoteDir string, excludes []string, checksum bool, opts CommonOptions) (map[string]fileMeta, error) {
	return runRemoteManifestScan(ctx, host, remoteDir, true, excludes, checksum, opts)
}

func runRemoteManifestScan(ctx context.Context, host, remoteDir string, mustExist bool, excludes []string, checksum bool, opts CommonOptions) (map[string]fileMeta, error) {
	script := buildRemoteManifestScript(remoteDir, mustExist, checksum)
	cmd, err := buildSSHCommand(ctx, host, "sh -s", opts)
	if err != nil {
		return nil, err
	}
	cmd.Stdin = strings.NewReader(script)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if msg != "" {
			return nil, fmt.Errorf("扫描远端目录失败：%w（%s）", err, msg)
		}
		return nil, fmt.Errorf("扫描远端目录失败：%w", err)
	}
	return parseManifestOutput(&stdoutBuf, excludes)
}

func parseManifestOutput(r io.Reader, excludes []string) (map[string]fileMeta, error) {
	out := make(map[string]fileMeta)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if !strings.HasPrefix(line, "F\t") {
			continue
		}
		parts := strings.SplitN(line, "\t", 5)
		if len(parts) != 5 {
			continue
		}
		size, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			continue
		}
		mtime, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			continue
		}
		rel, err := sanitizeTarRelPath(parts[4])
		if err != nil || rel == "." {
			continue
		}
		if shouldExclude(rel, excludes) {
			continue
		}
		hash := parts[3]
		if hash == "-" {
			hash = ""
		}
		out[rel] = fileMeta{
			RelPath: rel,
			Size:    size,
			Mtime:   mtime,
			SHA256:  hash,
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// streamDownloadTarEntries 仅从远端拉取指定相对路径列表并安全解压到本地目录。
func streamDownloadTarEntries(ctx context.Context, host, remoteDir string, relPaths []string, localDir string, excludes []string, opts CommonOptions) (int64, error) {
	remoteScript := fmt.Sprintf(
		`set -eu; _src=%s; tar -czf - -C "$_src" -T -`,
		shellQuote(remoteDir),
	)
	cmd, err := buildSSHCommand(ctx, host, remoteScript, opts)
	if err != nil {
		return 0, err
	}

	var listBuf bytes.Buffer
	for _, rel := range relPaths {
		// 统一加 ./ 前缀，避免以 - 开头的文件名被远端 tar 误判为选项。
		listBuf.WriteString("./")
		listBuf.WriteString(rel)
		listBuf.WriteByte('\n')
	}
	cmd.Stdin = &listBuf

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("启动 SSH 增量下载进程失败：%w", err)
	}

	_, totalBytes, extractErr := extractTarGzStream(stdoutPipe, "dir", localDir, excludes)
	waitErr := cmd.Wait()
	if extractErr != nil {
		return totalBytes, extractErr
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if msg != "" {
			return totalBytes, fmt.Errorf("远端打包差异文件失败：%w（%s）", waitErr, msg)
		}
		return totalBytes, fmt.Errorf("远端打包差异文件失败：%w", waitErr)
	}
	return totalBytes, nil
}

// deleteRemoteFiles 在远端目标目录内安全删除指定相对路径列表（逐条校验防止越界）。
func deleteRemoteFiles(ctx context.Context, host, remoteDir string, relPaths []string, opts CommonOptions) error {
	var script strings.Builder
	script.WriteString("set -eu\n")
	script.WriteString("cd " + shellQuote(remoteDir) + "\n")
	for _, rel := range relPaths {
		clean, err := sanitizeTarRelPath(rel)
		if err != nil || clean == "." {
			return fmt.Errorf("拒绝删除非法远端路径：%q", rel)
		}
		script.WriteString("rm -f -- " + shellQuote(clean) + "\n")
	}

	cmd, err := buildSSHCommand(ctx, host, "sh -s", opts)
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader(script.String())
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if msg != "" {
			return fmt.Errorf("删除远端多余文件失败：%w（%s）", err, msg)
		}
		return fmt.Errorf("删除远端多余文件失败：%w", err)
	}
	return nil
}
