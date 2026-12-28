package sshx

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/cheng6563/litepowers/internal/logx"
)

// Endpoint 表示一次传输的本地或远端路径端点。
type Endpoint struct {
	Raw      string // 原始输入字符串
	IsRemote bool   // 是否为 host:path 形式的远端端点
	Host     string // 远端 SSH 主机名或别名
	Path     string // 本地路径或远端 POSIX 路径
}

// CopyOptions 定义 lpt ssh cp 的传输参数。
type CopyOptions struct {
	CommonOptions
	Source   string   // 源路径（本地路径或 host:/path）
	Dest     string   // 目标路径（host:/path 或本地路径）
	Excludes []string // 排除规则列表（支持路径段名与 glob 通配符）
}

// CopyResult 记录一次 lpt ssh cp 的结构化结果。
type CopyResult struct {
	Direction  string `json:"direction"`            // upload 或 download
	Host       string `json:"host"`                 // 远端主机
	Source     string `json:"source"`               // 源路径
	Dest       string `json:"dest"`                 // 目标路径
	Files      int    `json:"files"`                // 传输文件数
	Bytes      int64  `json:"bytes"`                // 传输原始字节数
	RemoteType string `json:"remote_type,omitempty"` // file 或 dir
}

// ParseEndpoint 解析本地路径或 host:path 远端端点，正确识别 Windows 盘符路径（如 C:\a、C:/a）与 IPv6 [::1]:/path。
func ParseEndpoint(raw string) (Endpoint, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Endpoint{}, errors.New("路径不能为空")
	}
	// Windows 盘符路径（如 C:\foo、D:/bar）或 UNC 路径（\\server\share）一律按本地路径处理。
	if len(s) >= 2 && isASCIIAlpha(s[0]) && s[1] == ':' {
		return Endpoint{Raw: s, IsRemote: false, Path: s}, nil
	}
	if strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || strings.HasPrefix(s, `.\`) || strings.HasPrefix(s, `..\`) {
		return Endpoint{Raw: s, IsRemote: false, Path: s}, nil
	}

	// 支持 IPv6 远端写法：[2001:db8::1]:/path 或 user@[::1]:/path
	if idx := strings.Index(s, "]:"); idx > 0 {
		hostPart := s[:idx+1]
		pathPart := s[idx+2:]
		if strings.TrimSpace(pathPart) == "" {
			return Endpoint{}, fmt.Errorf("远端路径不能为空：%s", s)
		}
		return Endpoint{Raw: s, IsRemote: true, Host: hostPart, Path: pathPart}, nil
	}

	if colon := strings.IndexByte(s, ':'); colon > 0 {
		hostPart := s[:colon]
		pathPart := s[colon+1:]
		// 主机段不含路径分隔符才视为远端端点。
		if !strings.ContainsAny(hostPart, `/\`) {
			if strings.TrimSpace(pathPart) == "" {
				return Endpoint{}, fmt.Errorf("远端路径不能为空：%s", s)
			}
			return Endpoint{Raw: s, IsRemote: true, Host: hostPart, Path: pathPart}, nil
		}
	}
	return Endpoint{Raw: s, IsRemote: false, Path: s}, nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// shouldExclude 判断相对 POSIX 路径是否命中任一排除模式（支持段名精确匹配、glob 与目录前缀）。
func shouldExclude(relPosix string, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	clean := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPosix, `\`, "/")), "./")
	if clean == "." || clean == "" {
		return false
	}
	parts := strings.Split(clean, "/")
	for _, raw := range patterns {
		pat := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
		pat = strings.TrimPrefix(pat, "./")
		pat = strings.TrimSuffix(pat, "/")
		if pat == "" {
			continue
		}
		// 带斜杠的模式按完整相对路径或前缀匹配。
		if strings.Contains(pat, "/") {
			if ok, _ := path.Match(pat, clean); ok {
				return true
			}
			if clean == pat || strings.HasPrefix(clean, pat+"/") {
				return true
			}
			continue
		}
		// 单段模式匹配路径中的任意目录段或文件名。
		for _, seg := range parts {
			if ok, _ := path.Match(pat, seg); ok {
				return true
			}
		}
	}
	return false
}

// normalizedFileMode 将本地文件权限规整为适合远端 Linux 的 POSIX 权限（解决 Windows 默认 0666/0777 失真）。
func normalizedFileMode(info fs.FileInfo, relPath string) int64 {
	if info.IsDir() {
		return 0o755
	}
	if runtime.GOOS == "windows" {
		lower := strings.ToLower(relPath)
		if strings.HasSuffix(lower, ".sh") {
			return 0o755
		}
		return 0o644
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		return 0o644
	}
	return int64(mode)
}

// Copy 在本地与远端 SSH 主机间流式传输单文件或整个目录（目录使用 tar.gz 管道，不依赖远端 rsync）。
func Copy(ctx context.Context, opts CopyOptions, logger *logx.Logger) (CopyResult, error) {
	srcEp, err := ParseEndpoint(opts.Source)
	if err != nil {
		return CopyResult{}, fmt.Errorf("解析源路径失败：%w", err)
	}
	dstEp, err := ParseEndpoint(opts.Dest)
	if err != nil {
		return CopyResult{}, fmt.Errorf("解析目标路径失败：%w", err)
	}
	if srcEp.IsRemote == dstEp.IsRemote {
		return CopyResult{}, errors.New("lpt ssh cp 要求源路径与目标路径一端为本地、另一端为 host:/path 远端路径")
	}

	runCtx, cancel := withOptionalTimeout(ctx, opts.Timeout)
	defer cancel()

	if !srcEp.IsRemote && dstEp.IsRemote {
		res, err := uploadPath(runCtx, srcEp.Path, dstEp.Host, dstEp.Path, opts, logger)
		return res, wrapTimeoutErr(runCtx, opts.Timeout, err)
	}
	res, err := downloadPath(runCtx, srcEp.Host, srcEp.Path, dstEp.Path, opts, logger)
	return res, wrapTimeoutErr(runCtx, opts.Timeout, err)
}

// uploadPath 将本地单文件或目录流式上传到远端主机。
func uploadPath(ctx context.Context, localPath, host, remotePath string, opts CopyOptions, logger *logx.Logger) (CopyResult, error) {
	info, err := os.Stat(localPath)
	if err != nil {
		return CopyResult{}, fmt.Errorf("读取本地源路径失败：%w", err)
	}

	res := CopyResult{
		Direction: "upload",
		Host:      host,
		Source:    localPath,
		Dest:      remotePath,
	}

	if logger != nil {
		logger.Info("ssh.cp_start", "开始通过 SSH 上传", map[string]any{
			"host":     host,
			"source":   localPath,
			"dest":     remotePath,
			"is_dir":   info.IsDir(),
			"excludes": opts.Excludes,
			"pass_env": opts.PassEnv,
		})
	}

	if !info.IsDir() {
		res.RemoteType = "file"
		n, err := uploadSingleFile(ctx, localPath, info, host, remotePath, opts.CommonOptions)
		if err != nil {
			if logger != nil {
				logger.Info("ssh.cp_failed", "单文件上传失败", map[string]any{
					"host":   host,
					"source": localPath,
					"dest":   remotePath,
					"error":  err.Error(),
				})
			}
			return res, err
		}
		res.Files = 1
		res.Bytes = n
		if logger != nil {
			logger.Info("ssh.cp_ok", "单文件上传完成", map[string]any{
				"host":  host,
				"dest":  remotePath,
				"bytes": n,
			})
		}
		return res, nil
	}

	res.RemoteType = "dir"
	files, totalBytes, err := uploadDirectory(ctx, localPath, host, remotePath, opts.Excludes, opts.CommonOptions)
	if err != nil {
		if logger != nil {
			logger.Info("ssh.cp_failed", "目录上传失败", map[string]any{
				"host":   host,
				"source": localPath,
				"dest":   remotePath,
				"error":  err.Error(),
			})
		}
		return res, err
	}
	res.Files = files
	res.Bytes = totalBytes
	if logger != nil {
		logger.Info("ssh.cp_ok", "目录上传完成", map[string]any{
			"host":  host,
			"dest":  remotePath,
			"files": files,
			"bytes": totalBytes,
		})
	}
	return res, nil
}

// uploadSingleFile 通过 gzip 流式管道与原子 mv 上传单个文件（无需远端 tar）。
func uploadSingleFile(ctx context.Context, localPath string, info fs.FileInfo, host, remotePath string, opts CommonOptions) (int64, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return 0, fmt.Errorf("打开本地文件失败：%w", err)
	}
	defer f.Close()

	base := filepath.Base(localPath)
	mode := normalizedFileMode(info, base)
	trailingSlash := strings.HasSuffix(remotePath, "/")

	var remoteScript string
	if trailingSlash {
		target := strings.TrimSuffix(remotePath, "/") + "/" + base
		remoteScript = fmt.Sprintf(
			`set -eu; _target=%s; mkdir -p "$(dirname "$_target")"; _tmp="${_target}.lpttmp.$$"; trap 'rm -f "$_tmp"' EXIT; gzip -dc > "$_tmp"; chmod %04o "$_tmp"; mv -f "$_tmp" "$_target"`,
			shellQuote(target), mode,
		)
	} else {
		remoteScript = fmt.Sprintf(
			`set -eu; _dst=%s; if [ -d "$_dst" ]; then _target="${_dst%%/}/"%s; else _target="$_dst"; fi; mkdir -p "$(dirname "$_target")"; _tmp="${_target}.lpttmp.$$"; trap 'rm -f "$_tmp"' EXIT; gzip -dc > "$_tmp"; chmod %04o "$_tmp"; mv -f "$_tmp" "$_target"`,
			shellQuote(remotePath), shellQuote(base), mode,
		)
	}

	cmd, err := buildSSHCommand(ctx, host, remoteScript, opts)
	if err != nil {
		return 0, err
	}
	pr, pw := io.Pipe()
	cmd.Stdin = pr
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return 0, fmt.Errorf("启动 SSH 上传进程失败：%w", err)
	}

	var written int64
	copyErrCh := make(chan error, 1)
	go func() {
		gz := gzip.NewWriter(pw)
		n, copyErr := io.Copy(gz, f)
		written = n
		closeGzErr := gz.Close()
		if copyErr != nil {
			_ = pw.CloseWithError(copyErr)
			copyErrCh <- copyErr
			return
		}
		if closeGzErr != nil {
			_ = pw.CloseWithError(closeGzErr)
			copyErrCh <- closeGzErr
			return
		}
		_ = pw.Close()
		copyErrCh <- nil
	}()

	waitErr := cmd.Wait()
	_ = pr.Close()
	pipeErr := <-copyErrCh

	if waitErr != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if msg != "" {
			return written, fmt.Errorf("远端写入失败：%w（%s）", waitErr, msg)
		}
		return written, fmt.Errorf("远端写入失败：%w", waitErr)
	}
	if pipeErr != nil {
		return written, fmt.Errorf("流式压缩上传失败：%w", pipeErr)
	}
	return written, nil
}

// uploadDirectory 将本地目录按排除规则打包为 POSIX tar.gz 流式写入远端目标目录。
func uploadDirectory(ctx context.Context, localDir, host, remoteDir string, excludes []string, opts CommonOptions) (int, int64, error) {
	relPaths, err := collectLocalFiles(localDir, excludes)
	if err != nil {
		return 0, 0, err
	}
	return streamUploadTarEntries(ctx, localDir, relPaths, host, remoteDir, opts)
}

// collectLocalFiles 收集本地目录下所有未被排除的相对 POSIX 路径（含目录与常规文件）。
func collectLocalFiles(localDir string, excludes []string) ([]string, error) {
	var rels []string
	err := filepath.WalkDir(localDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == localDir {
			return nil
		}
		rel, err := filepath.Rel(localDir, p)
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
		rels = append(rels, relPosix)
		return nil
	})
	return rels, err
}

// streamUploadTarEntries 将指定相对路径列表打成 POSIX tar.gz 流式推送到远端目录解压。
func streamUploadTarEntries(ctx context.Context, localRoot string, relPaths []string, host, remoteDir string, opts CommonOptions) (int, int64, error) {
	remoteScript := fmt.Sprintf(
		`set -eu; _dst=%s; mkdir -p "$_dst"; tar -xzf - -C "$_dst"`,
		shellQuote(remoteDir),
	)
	cmd, err := buildSSHCommand(ctx, host, remoteScript, opts)
	if err != nil {
		return 0, 0, err
	}

	pr, pw := io.Pipe()
	cmd.Stdin = pr
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return 0, 0, fmt.Errorf("启动 SSH 目录上传进程失败：%w", err)
	}

	var fileCount int
	var totalBytes int64
	packErrCh := make(chan error, 1)

	go func() {
		gz := gzip.NewWriter(pw)
		tw := tar.NewWriter(gz)
		var packErr error
		for _, relPosix := range relPaths {
			fullPath := filepath.Join(localRoot, filepath.FromSlash(relPosix))
			info, statErr := os.Lstat(fullPath)
			if statErr != nil {
				packErr = statErr
				break
			}
			if info.Mode()&os.ModeSymlink != 0 {
				linkTarget, linkErr := os.Readlink(fullPath)
				if linkErr != nil {
					packErr = linkErr
					break
				}
				hdr := &tar.Header{
					Typeflag: tar.TypeSymlink,
					Name:     relPosix,
					Linkname: filepath.ToSlash(linkTarget),
					Mode:     0o777,
					ModTime:  info.ModTime(),
				}
				if err := tw.WriteHeader(hdr); err != nil {
					packErr = err
					break
				}
				fileCount++
				continue
			}
			if info.IsDir() {
				hdr := &tar.Header{
					Typeflag: tar.TypeDir,
					Name:     strings.TrimSuffix(relPosix, "/") + "/",
					Mode:     normalizedFileMode(info, relPosix),
					ModTime:  info.ModTime(),
				}
				if err := tw.WriteHeader(hdr); err != nil {
					packErr = err
					break
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			hdr := &tar.Header{
				Typeflag: tar.TypeReg,
				Name:     relPosix,
				Size:     info.Size(),
				Mode:     normalizedFileMode(info, relPosix),
				ModTime:  info.ModTime(),
				Format:   tar.FormatPAX,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				packErr = err
				break
			}
			f, openErr := os.Open(fullPath)
			if openErr != nil {
				packErr = openErr
				break
			}
			n, copyErr := io.Copy(tw, f)
			_ = f.Close()
			if copyErr != nil {
				packErr = copyErr
				break
			}
			fileCount++
			totalBytes += n
		}
		if closeErr := tw.Close(); packErr == nil && closeErr != nil {
			packErr = closeErr
		}
		if closeErr := gz.Close(); packErr == nil && closeErr != nil {
			packErr = closeErr
		}
		if packErr != nil {
			_ = pw.CloseWithError(packErr)
		} else {
			_ = pw.Close()
		}
		packErrCh <- packErr
	}()

	waitErr := cmd.Wait()
	_ = pr.Close()
	packErr := <-packErrCh

	if waitErr != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if msg != "" {
			return fileCount, totalBytes, fmt.Errorf("远端解压目录失败：%w（%s）", waitErr, msg)
		}
		return fileCount, totalBytes, fmt.Errorf("远端解压目录失败：%w", waitErr)
	}
	if packErr != nil {
		return fileCount, totalBytes, fmt.Errorf("打包本地目录失败：%w", packErr)
	}
	return fileCount, totalBytes, nil
}

// downloadPath 从远端 SSH 主机流式下载单文件或目录到本地（内置路径穿越防护）。
func downloadPath(ctx context.Context, host, remotePath, localPath string, opts CopyOptions, logger *logx.Logger) (CopyResult, error) {
	res := CopyResult{
		Direction: "download",
		Host:      host,
		Source:    remotePath,
		Dest:      localPath,
	}

	if logger != nil {
		logger.Info("ssh.cp_start", "开始通过 SSH 下载", map[string]any{
			"host":     host,
			"source":   remotePath,
			"dest":     localPath,
			"excludes": opts.Excludes,
			"pass_env": opts.PassEnv,
		})
	}

	remoteScript := fmt.Sprintf(
		`set -eu; _src=%s; if [ -d "$_src" ]; then printf 'LPT_TYPE=dir\n'; tar -czf - -C "$_src" .; elif [ -f "$_src" ]; then printf 'LPT_TYPE=file\n'; tar -czf - -C "$(dirname "$_src")" "$(basename "$_src")"; else echo "remote path not found: $_src" >&2; exit 1; fi`,
		shellQuote(remotePath),
	)

	cmd, err := buildSSHCommand(ctx, host, remoteScript, opts.CommonOptions)
	if err != nil {
		return res, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return res, fmt.Errorf("创建 SSH 输出管道失败：%w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return res, fmt.Errorf("启动 SSH 下载进程失败：%w", err)
	}

	br := bufio.NewReader(stdoutPipe)
	headerLine, readErr := br.ReadString('\n')
	if readErr != nil {
		_ = cmd.Wait()
		msg := strings.TrimSpace(stderrBuf.String())
		if msg != "" {
			return res, fmt.Errorf("读取远端路径失败：%s", msg)
		}
		return res, fmt.Errorf("读取远端流头失败：%w", readErr)
	}
	headerLine = strings.TrimSpace(headerLine)

	var remoteType string
	switch headerLine {
	case "LPT_TYPE=dir":
		remoteType = "dir"
	case "LPT_TYPE=file":
		remoteType = "file"
	default:
		_ = cmd.Wait()
		return res, fmt.Errorf("意外的远端传输头：%q（可能远端登录脚本输出了多余文本）", headerLine)
	}
	res.RemoteType = remoteType

	files, totalBytes, extractErr := extractTarGzStream(br, remoteType, localPath, opts.Excludes)
	waitErr := cmd.Wait()

	res.Files = files
	res.Bytes = totalBytes

	if extractErr != nil {
		if logger != nil {
			logger.Info("ssh.cp_failed", "解压远端下载流失败", map[string]any{
				"host":   host,
				"source": remotePath,
				"dest":   localPath,
				"error":  extractErr.Error(),
			})
		}
		return res, extractErr
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if logger != nil {
			logger.Info("ssh.cp_failed", "远端打包下载失败", map[string]any{
				"host":   host,
				"source": remotePath,
				"dest":   localPath,
				"error":  waitErr.Error(),
				"stderr": msg,
			})
		}
		if msg != "" {
			return res, fmt.Errorf("远端打包下载失败：%w（%s）", waitErr, msg)
		}
		return res, fmt.Errorf("远端打包下载失败：%w", waitErr)
	}

	if logger != nil {
		logger.Info("ssh.cp_ok", "远端下载完成", map[string]any{
			"host":        host,
			"source":      remotePath,
			"dest":        localPath,
			"remote_type": remoteType,
			"files":       files,
			"bytes":       totalBytes,
		})
	}
	return res, nil
}

// extractTarGzStream 安全解压来自远端的 tar.gz 流到本地目标路径，阻止任何路径穿越。
func extractTarGzStream(r io.Reader, remoteType, localDst string, excludes []string) (int, int64, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return 0, 0, fmt.Errorf("打开远端 gzip 流失败：%w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)

	var (
		fileCount  int
		totalBytes int64
	)

	if remoteType == "file" {
		dstIsDir := strings.HasSuffix(localDst, "/") || strings.HasSuffix(localDst, `\`)
		if !dstIsDir {
			if st, err := os.Stat(localDst); err == nil && st.IsDir() {
				dstIsDir = true
			}
		}
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fileCount, totalBytes, fmt.Errorf("读取远端 tar 文件项失败：%w", err)
			}
			if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
				continue
			}
			base := path.Base(strings.ReplaceAll(hdr.Name, `\`, "/"))
			if base == "." || base == "/" || base == ".." {
				return fileCount, totalBytes, fmt.Errorf("非法远端文件名：%q", hdr.Name)
			}
			target := localDst
			if dstIsDir {
				target = filepath.Join(localDst, base)
			}
			n, writeErr := writeExtractedFile(target, tr, hdr)
			if writeErr != nil {
				return fileCount, totalBytes, writeErr
			}
			fileCount++
			totalBytes += n
			break
		}
		return fileCount, totalBytes, nil
	}

	// 目录模式：校验全部相对路径均落在 localDst 内部。
	absRoot, err := filepath.Abs(localDst)
	if err != nil {
		return 0, 0, fmt.Errorf("解析本地目标目录失败：%w", err)
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return 0, 0, fmt.Errorf("创建本地目标目录失败：%w", err)
	}

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fileCount, totalBytes, fmt.Errorf("读取远端 tar 流失败：%w", err)
		}
		rel, safeErr := sanitizeTarRelPath(hdr.Name)
		if safeErr != nil {
			return fileCount, totalBytes, safeErr
		}
		if rel == "." {
			continue
		}
		if shouldExclude(rel, excludes) {
			continue
		}
		target := filepath.Join(absRoot, filepath.FromSlash(rel))
		if !isWithinDir(absRoot, target) {
			return fileCount, totalBytes, fmt.Errorf("拦截到越界远端路径：%q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fileCount, totalBytes, fmt.Errorf("创建本地目录失败：%w", err)
			}
		case tar.TypeReg, tar.TypeRegA:
			n, writeErr := writeExtractedFile(target, tr, hdr)
			if writeErr != nil {
				return fileCount, totalBytes, writeErr
			}
			fileCount++
			totalBytes += n
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fileCount, totalBytes, err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return fileCount, totalBytes, fmt.Errorf("创建本地符号链接失败（%s）：%w", rel, err)
			}
			fileCount++
		}
	}
	return fileCount, totalBytes, nil
}

func writeExtractedFile(target string, r io.Reader, hdr *tar.Header) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, fmt.Errorf("创建父目录失败：%w", err)
	}
	mode := fs.FileMode(hdr.Mode).Perm()
	if mode == 0 {
		mode = 0o644
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, fmt.Errorf("创建本地文件失败：%w", err)
	}
	n, copyErr := io.Copy(f, r)
	closeErr := f.Close()
	if copyErr != nil {
		return n, fmt.Errorf("写入本地文件失败：%w", copyErr)
	}
	if closeErr != nil {
		return n, fmt.Errorf("关闭本地文件失败：%w", closeErr)
	}
	if !hdr.ModTime.IsZero() {
		_ = os.Chtimes(target, hdr.ModTime, hdr.ModTime)
	}
	return n, nil
}

// sanitizeTarRelPath 校验并规整 tar 条目相对路径，拦截绝对路径与 .. 越界。
func sanitizeTarRelPath(name string) (string, error) {
	cleaned := strings.ReplaceAll(strings.TrimSpace(name), `\`, "/")
	for strings.HasPrefix(cleaned, "./") {
		cleaned = strings.TrimPrefix(cleaned, "./")
	}
	if cleaned == "" || cleaned == "." {
		return ".", nil
	}
	if strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("拒绝解压绝对路径条目：%q", name)
	}
	cleaned = path.Clean(cleaned)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("拒绝解压越界路径条目：%q", name)
	}
	return cleaned, nil
}

func isWithinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
