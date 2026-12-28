package sshx

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain 在测试二进制被作为伪造 ssh 或 SSH_ASKPASS 进程拉起时分流执行，实现零外部依赖的端到端测试。
func TestMain(m *testing.M) {
	if os.Getenv("LPT_TEST_FAKE_SSH") == "1" {
		os.Exit(runFakeSSHProcess())
	}
	if os.Getenv(AskpassModeEnv) == "1" && os.Getenv("LPT_TEST_ALLOW_ASKPASS") == "1" {
		handled, code := HandleAskpass(os.Args[1:], os.Stdout, os.Stderr)
		if handled {
			os.Exit(code)
		}
	}
	os.Exit(m.Run())
}

// runFakeSSHProcess 模拟远端 OpenSSH 服务端的常见通道行为，供 Exec/Copy/Sync/Wrap 单元测试使用。
func runFakeSSHProcess() int {
	mode := os.Getenv("LPT_TEST_FAKE_MODE")
	args := os.Args[1:]

	// 找到 "--" 后的 <host> <remoteCmd>
	ddIdx := -1
	for i, a := range args {
		if a == "--" {
			ddIdx = i
			break
		}
	}
	if ddIdx < 0 || ddIdx+2 >= len(args) {
		fmt.Fprintf(os.Stderr, "fake-ssh invalid args: %v\n", args)
		return 2
	}
	sshFlags := args[:ddIdx]
	host := args[ddIdx+1]
	remoteCmd := args[ddIdx+2]

	switch mode {
	case "inspect":
		// 如有密码环境，验证 SSH_ASKPASS 确实指向自身且能返回密码（不回显明文，回显长度和是否匹配）。
		askpassOK := false
		if os.Getenv("SSH_ASKPASS") != "" && os.Getenv("SSH_ASKPASS_REQUIRE") == "force" {
			askpassOK = true
		}
		stdinData, _ := io.ReadAll(os.Stdin)
		payload := map[string]any{
			"ssh_flags":   sshFlags,
			"host":        host,
			"remote_cmd":  remoteCmd,
			"stdin":       string(stdinData),
			"stdin_hex":   hex.EncodeToString(stdinData),
			"stdin_bytes": len(stdinData),
			"askpass_ok":  askpassOK,
			"askpass_var": os.Getenv(AskpassVarEnv),
		}
		enc := json.NewEncoder(os.Stdout)
		_ = enc.Encode(payload)
		if codeStr := os.Getenv("LPT_TEST_FAKE_EXIT"); codeStr != "" {
			var code int
			_, _ = fmt.Sscanf(codeStr, "%d", &code)
			return code
		}
		return 0

	case "fs":
		root := os.Getenv("LPT_TEST_REMOTE_ROOT")
		return runFakeRemoteFS(root, remoteCmd)

	default:
		fmt.Fprintf(os.Stderr, "unknown fake ssh mode: %s\n", mode)
		return 2
	}
}

// runFakeRemoteFS 在本地临时目录上模拟远端 Linux 的上传、下载、清单扫描与删除命令。
func runFakeRemoteFS(remoteRoot, remoteCmd string) int {
	resolveRemote := func(p string) string {
		clean := strings.TrimPrefix(path.Clean(strings.ReplaceAll(p, `\`, "/")), "/")
		return filepath.Join(remoteRoot, filepath.FromSlash(clean))
	}

	// 1. 单文件 gzip 上传（uploadSingleFile）
	if strings.Contains(remoteCmd, "gzip -dc >") {
		gz, err := gzip.NewReader(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gzip open failed: %v\n", err)
			return 1
		}
		defer gz.Close()
		data, err := io.ReadAll(gz)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gzip read failed: %v\n", err)
			return 1
		}
		var target string
		if strings.Contains(remoteCmd, "_target='") {
			target = extractFirstSingleQuotedAfter(remoteCmd, "_target=")
		} else {
			dst := extractFirstSingleQuotedAfter(remoteCmd, "_dst=")
			base := extractFirstSingleQuotedAfter(remoteCmd, `_target="${_dst%/}/"`)
			localDst := resolveRemote(dst)
			if st, err := os.Stat(localDst); err == nil && st.IsDir() {
				target = path.Join(dst, base)
			} else {
				target = dst
			}
		}
		full := resolveRemote(target)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "mkdir failed: %v\n", err)
			return 1
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write failed: %v\n", err)
			return 1
		}
		return 0
	}

	// 2. 目录 tar.gz 上传（streamUploadTarEntries）
	if strings.Contains(remoteCmd, "tar -xzf - -C") {
		dst := extractFirstSingleQuotedAfter(remoteCmd, "_dst=")
		fullDst := resolveRemote(dst)
		if _, _, err := extractTarGzStream(os.Stdin, "dir", fullDst, nil); err != nil {
			fmt.Fprintf(os.Stderr, "extract failed: %v\n", err)
			return 1
		}
		return 0
	}

	// 3. 单文件或目录下载（downloadPath）
	if strings.Contains(remoteCmd, "LPT_TYPE=dir") {
		src := extractFirstSingleQuotedAfter(remoteCmd, "_src=")
		fullSrc := resolveRemote(src)
		st, err := os.Stat(fullSrc)
		if err != nil {
			fmt.Fprintf(os.Stderr, "remote path not found: %s\n", src)
			return 1
		}
		if st.IsDir() {
			_, _ = io.WriteString(os.Stdout, "LPT_TYPE=dir\n")
			if err := writeDirTarGz(os.Stdout, fullSrc, nil); err != nil {
				fmt.Fprintf(os.Stderr, "tar dir failed: %v\n", err)
				return 1
			}
			return 0
		}
		_, _ = io.WriteString(os.Stdout, "LPT_TYPE=file\n")
		if err := writeSingleFileTarGz(os.Stdout, fullSrc); err != nil {
			fmt.Fprintf(os.Stderr, "tar file failed: %v\n", err)
			return 1
		}
		return 0
	}

	// 4. 增量下载指定文件列表（streamDownloadTarEntries）
	if strings.Contains(remoteCmd, "tar -czf - -C") && strings.Contains(remoteCmd, "-T -") {
		src := extractFirstSingleQuotedAfter(remoteCmd, "_src=")
		fullSrc := resolveRemote(src)
		var rels []string
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			line = strings.TrimPrefix(line, "./")
			if line != "" {
				rels = append(rels, line)
			}
		}
		if err := writeDirTarGz(os.Stdout, fullSrc, rels); err != nil {
			fmt.Fprintf(os.Stderr, "tar selected failed: %v\n", err)
			return 1
		}
		return 0
	}

	// 5. sh -s（清单扫描或远端删除）
	if remoteCmd == "sh -s" {
		scriptBytes, _ := io.ReadAll(os.Stdin)
		script := string(scriptBytes)
		// 清单扫描
		if strings.Contains(script, "python3 -") {
			dir := extractFirstSingleQuotedAfter(script, "_dir=")
			checksum := strings.Contains(script, "_cs=1")
			mustExist := strings.Contains(script, "remote directory not found")
			fullDir := resolveRemote(dir)
			st, err := os.Stat(fullDir)
			if err != nil || !st.IsDir() {
				if mustExist {
					fmt.Fprintf(os.Stderr, "remote directory not found: %s\n", dir)
					return 1
				}
				return 0
			}
			_ = filepath.WalkDir(fullDir, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				info, err := d.Info()
				if err != nil || !info.Mode().IsRegular() {
					return nil
				}
				rel, _ := filepath.Rel(fullDir, p)
				relPosix := filepath.ToSlash(rel)
				h := "-"
				if checksum {
					data, _ := os.ReadFile(p)
					sum := sha256.Sum256(data)
					h = hex.EncodeToString(sum[:])
				}
				fmt.Fprintf(os.Stdout, "F\t%d\t%d\t%s\t%s\n", info.Size(), info.ModTime().Unix(), h, relPosix)
				return nil
			})
			return 0
		}
		// 远端删除
		if strings.Contains(script, "rm -f -- ") {
			dir := extractFirstSingleQuotedAfter(script, "cd ")
			fullDir := resolveRemote(dir)
			for _, line := range strings.Split(script, "\n") {
				if strings.HasPrefix(line, "rm -f -- ") {
					rel := extractFirstSingleQuotedAfter(line, "rm -f -- ")
					_ = os.Remove(filepath.Join(fullDir, filepath.FromSlash(rel)))
				}
			}
			return 0
		}
	}

	fmt.Fprintf(os.Stderr, "fake-fs unhandled remoteCmd: %s\n", remoteCmd)
	return 1
}

func extractFirstSingleQuotedAfter(s, marker string) string {
	idx := strings.Index(s, marker)
	if idx < 0 {
		return ""
	}
	rest := s[idx+len(marker):]
	if !strings.HasPrefix(rest, "'") {
		return ""
	}
	rest = rest[1:]
	var b strings.Builder
	for i := 0; i < len(rest); i++ {
		if rest[i] == '\'' {
			if strings.HasPrefix(rest[i:], `'\''`) {
				b.WriteByte('\'')
				i += 3
				continue
			}
			break
		}
		b.WriteByte(rest[i])
	}
	return b.String()
}

func writeSingleFileTarGz(w io.Writer, fullPath string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	info, err := os.Stat(fullPath)
	if err != nil {
		return err
	}
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     filepath.Base(fullPath),
		Size:     info.Size(),
		Mode:     0o644,
		ModTime:  info.ModTime(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func writeDirTarGz(w io.Writer, root string, onlyRels []string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	var rels []string
	if len(onlyRels) > 0 {
		rels = onlyRels
	} else {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || p == root || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			rels = append(rels, filepath.ToSlash(rel))
			return nil
		})
	}

	for _, rel := range rels {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Stat(full)
		if err != nil {
			return err
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     rel,
			Size:     info.Size(),
			Mode:     0o644,
			ModTime:  info.ModTime(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func TestHandleAskpass(t *testing.T) {
	t.Setenv(AskpassModeEnv, "1")
	t.Setenv(AskpassVarEnv, "TEST_SSH_SECRET")
	t.Setenv("TEST_SSH_SECRET", "s3cr3t-pass!")

	var stdout, stderr bytes.Buffer
	handled, code := HandleAskpass([]string{"root@10.0.0.1's password: "}, &stdout, &stderr)
	if !handled || code != 0 || stdout.String() != "s3cr3t-pass!\n" {
		t.Fatalf("正常密码提示应输出密钥：handled=%v code=%d out=%q err=%q", handled, code, stdout.String(), stderr.String())
	}

	// 主机指纹确认提示绝不输出密码
	stdout.Reset()
	stderr.Reset()
	handled, code = HandleAskpass([]string{"Are you sure you want to continue connecting (yes/no/[fingerprint])?"}, &stdout, &stderr)
	if !handled || code == 0 || stdout.Len() != 0 {
		t.Fatalf("主机指纹确认提示应拒绝输出密码：handled=%v code=%d out=%q err=%q", handled, code, stdout.String(), stderr.String())
	}

	// 正常 lpt 子命令不应被劫持进 askpass 模式
	stdout.Reset()
	stderr.Reset()
	handled, _ = HandleAskpass([]string{"version"}, &stdout, &stderr)
	if handled {
		t.Fatalf("正常 lpt 子命令不应触发 askpass 模式")
	}
}

func TestParseEndpoint(t *testing.T) {
	cases := []struct {
		raw      string
		isRemote bool
		host     string
		path     string
		wantErr  bool
	}{
		{raw: `C:\Users\demo\a.txt`, isRemote: false, path: `C:\Users\demo\a.txt`},
		{raw: `D:/work/app`, isRemote: false, path: `D:/work/app`},
		{raw: `\\server\share\f.txt`, isRemote: false, path: `\\server\share\f.txt`},
		{raw: `./local/dir`, isRemote: false, path: `./local/dir`},
		{raw: `/var/log/app.log`, isRemote: false, path: `/var/log/app.log`},
		{raw: `myhost:/tmp/a.txt`, isRemote: true, host: `myhost`, path: `/tmp/a.txt`},
		{raw: `root@10.0.0.2:/srv/app`, isRemote: true, host: `root@10.0.0.2`, path: `/srv/app`},
		{raw: `[::1]:/etc/hosts`, isRemote: true, host: `[::1]`, path: `/etc/hosts`},
		{raw: `myhost:`, wantErr: true},
		{raw: ``, wantErr: true},
	}

	for _, tc := range cases {
		ep, err := ParseEndpoint(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParseEndpoint(%q) 期望报错，但返回 %+v", tc.raw, ep)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseEndpoint(%q) 意外报错：%v", tc.raw, err)
		}
		if ep.IsRemote != tc.isRemote || ep.Host != tc.host || ep.Path != tc.path {
			t.Fatalf("ParseEndpoint(%q) = %+v，期望 remote=%v host=%q path=%q", tc.raw, ep, tc.isRemote, tc.host, tc.path)
		}
	}
}

func TestShouldExcludeAndSanitizeTarRelPath(t *testing.T) {
	excludes := []string{".git", "node_modules", "*.log", "build/out"}
	if !shouldExclude(".git/HEAD", excludes) {
		t.Fatal(".git/HEAD 应被排除")
	}
	if !shouldExclude("web/node_modules/pkg/index.js", excludes) {
		t.Fatal("嵌套 node_modules 应被排除")
	}
	if !shouldExclude("logs/app.log", excludes) {
		t.Fatal("*.log 应被排除")
	}
	if !shouldExclude("build/out/app.bin", excludes) {
		t.Fatal("build/out 前缀应被排除")
	}
	if shouldExclude("src/main.go", excludes) {
		t.Fatal("src/main.go 不应被排除")
	}

	if _, err := sanitizeTarRelPath("../evil.txt"); err == nil {
		t.Fatal("应拦截 ../evil.txt 越界路径")
	}
	if _, err := sanitizeTarRelPath("/etc/passwd"); err == nil {
		t.Fatal("应拦截绝对路径 /etc/passwd")
	}
	got, err := sanitizeTarRelPath("./a/b/c.txt")
	if err != nil || got != "a/b/c.txt" {
		t.Fatalf("正常路径规整异常：got=%q err=%v", got, err)
	}
}

func TestNormalizeScriptAndLFReader(t *testing.T) {
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte("set -eu\r\necho 'hi'\r\n")...)
	got := string(normalizeScriptBytes(raw))
	if got != "set -eu\necho 'hi'\n" {
		t.Fatalf("normalizeScriptBytes 异常：%q", got)
	}

	// 验证跨分片边界的 \r\n 也能正确归一化。
	part1 := append([]byte{0xEF, 0xBB, 0xBF}, []byte("line1\r")...)
	part2 := []byte("\nline2\r\n")
	r := newNormalizeLFReader(io.MultiReader(bytes.NewReader(part1), bytes.NewReader(part2)))
	out, err := io.ReadAll(r)
	if err != nil || string(out) != "line1\nline2\n" {
		t.Fatalf("normalizeLFReader 异常：out=%q err=%v", string(out), err)
	}
}

func TestExecHereStringAndAuthFlags(t *testing.T) {
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LPT_TEST_FAKE_SSH", "1")
	t.Setenv("LPT_TEST_FAKE_MODE", "inspect")
	t.Setenv("MY_TEST_SSH_PASS", "pw-123456")

	// 1. PowerShell here-string 管道（含 BOM + CRLF + 位置参数 + 密码环境变量）
	hereString := append([]byte{0xEF, 0xBB, 0xBF}, []byte("set -euo pipefail\r\necho \"$1\"\r\n")...)
	var stdout, stderr bytes.Buffer
	code, err := Exec(context.Background(), ExecOptions{
		CommonOptions: CommonOptions{
			Port:    49891,
			PassEnv: "MY_TEST_SSH_PASS",
			SSHBin:  testExe,
			SelfExe: testExe,
		},
		Host:  "myhost",
		Shell: "bash",
		Args:  []string{"prod env"},
	}, bytes.NewReader(hereString), &stdout, &stderr, nil)
	if err != nil || code != 0 {
		t.Fatalf("Exec here-string 失败：code=%d err=%v stderr=%q", code, err, stderr.String())
	}

	var parsed struct {
		SSHFlags   []string `json:"ssh_flags"`
		Host       string   `json:"host"`
		RemoteCmd  string   `json:"remote_cmd"`
		Stdin      string   `json:"stdin"`
		StdinHex   string   `json:"stdin_hex"`
		AskpassOK  bool     `json:"askpass_ok"`
		AskpassVar string   `json:"askpass_var"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("解析 fake-ssh 输出失败：%v raw=%q", err, stdout.String())
	}
	if parsed.Host != "myhost" || parsed.RemoteCmd != `'bash' -s -- 'prod env'` {
		t.Fatalf("远端命令构造异常：%+v", parsed)
	}
	if parsed.Stdin != "set -euo pipefail\necho \"$1\"\n" {
		t.Fatalf("CRLF/BOM 未正确转换：%q", parsed.Stdin)
	}
	if !parsed.AskpassOK || parsed.AskpassVar != "MY_TEST_SSH_PASS" {
		t.Fatalf("SSH_ASKPASS 环境未注入：%+v", parsed)
	}
	joinedFlags := strings.Join(parsed.SSHFlags, " ")
	if !strings.Contains(joinedFlags, "BatchMode=no") || !strings.Contains(joinedFlags, "-p 49891") {
		t.Fatalf("SSH 参数异常：%q", joinedFlags)
	}

	// 2. -c 命令模式默认原样透传二进制 stdin，且无 PassEnv 时使用 BatchMode=yes，同时透传退出码
	t.Setenv("LPT_TEST_FAKE_EXIT", "42")
	stdout.Reset()
	stderr.Reset()
	binIn := []byte{0x00, 0x0d, 0x0a, 0xff}
	code, err = Exec(context.Background(), ExecOptions{
		CommonOptions: CommonOptions{SSHBin: testExe},
		Host:          "myhost",
		Command:       "cat > /tmp/bin",
	}, bytes.NewReader(binIn), &stdout, &stderr, nil)
	if err != nil || code != 42 {
		t.Fatalf("期望透传退出码 42：code=%d err=%v", code, err)
	}
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(parsed.SSHFlags, " "), "BatchMode=yes") {
		t.Fatalf("无密码模式应启用 BatchMode=yes：%v", parsed.SSHFlags)
	}
	if parsed.StdinHex != hex.EncodeToString(binIn) {
		t.Fatalf("-c 模式不应改写二进制 stdin：got=%s want=%s", parsed.StdinHex, hex.EncodeToString(binIn))
	}
}

func TestWrapInjectsAskpassAndPropagatesExitCode(t *testing.T) {
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LPT_TEST_FAKE_SSH", "1")
	t.Setenv("LPT_TEST_FAKE_MODE", "inspect")
	t.Setenv("LPT_TEST_FAKE_EXIT", "7")
	t.Setenv("WRAP_SECRET", "top-secret")

	var stdout, stderr bytes.Buffer
	code, err := Wrap(context.Background(), "WRAP_SECRET", testExe, []string{testExe, "--", "myhost", "echo ok"}, strings.NewReader("hi"), &stdout, &stderr, nil)
	if err != nil || code != 7 {
		t.Fatalf("Wrap 期望透传退出码 7：code=%d err=%v stderr=%q", code, err, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"askpass_ok":true`) || !strings.Contains(stdout.String(), `"askpass_var":"WRAP_SECRET"`) {
		t.Fatalf("Wrap 未正确注入 SSH_ASKPASS：%s", stdout.String())
	}
}

func TestCopyAndSyncEndToEndWithFakeRemoteFS(t *testing.T) {
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	remoteRoot := t.TempDir()
	localSrc := t.TempDir()
	localDst := t.TempDir()

	t.Setenv("LPT_TEST_FAKE_SSH", "1")
	t.Setenv("LPT_TEST_FAKE_MODE", "fs")
	t.Setenv("LPT_TEST_REMOTE_ROOT", remoteRoot)

	// 准备本地文件与目录
	singleFile := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(singleFile, []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(localSrc, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(localSrc, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localSrc, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localSrc, "sub", "b.txt"), []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localSrc, ".git", "HEAD"), []byte("ref: refs/heads/main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localSrc, "debug.log"), []byte("ignored"), 0o644); err != nil {
		t.Fatal(err)
	}

	common := CommonOptions{SSHBin: testExe}

	// 1. 单文件上传（重命名）
	upFileRes, err := Copy(context.Background(), CopyOptions{
		CommonOptions: common,
		Source:        singleFile,
		Dest:          "myhost:/srv/renamed.txt",
	}, nil)
	if err != nil || upFileRes.Files != 1 {
		t.Fatalf("单文件上传失败：res=%+v err=%v", upFileRes, err)
	}
	got, err := os.ReadFile(filepath.Join(remoteRoot, "srv", "renamed.txt"))
	if err != nil || string(got) != "hello world" {
		t.Fatalf("远端单文件内容不符：got=%q err=%v", string(got), err)
	}

	// 2. 单文件下载
	dlSingle := filepath.Join(t.TempDir(), "down.txt")
	dlFileRes, err := Copy(context.Background(), CopyOptions{
		CommonOptions: common,
		Source:        "myhost:/srv/renamed.txt",
		Dest:          dlSingle,
	}, nil)
	if err != nil || dlFileRes.Files != 1 {
		t.Fatalf("单文件下载失败：res=%+v err=%v", dlFileRes, err)
	}
	got, err = os.ReadFile(dlSingle)
	if err != nil || string(got) != "hello world" {
		t.Fatalf("下载单文件内容不符：got=%q err=%v", string(got), err)
	}

	// 3. 目录上传（带 --exclude）
	upDirRes, err := Copy(context.Background(), CopyOptions{
		CommonOptions: common,
		Source:        localSrc,
		Dest:          "myhost:/srv/app",
		Excludes:      []string{".git", "*.log"},
	}, nil)
	if err != nil || upDirRes.Files != 2 {
		t.Fatalf("目录上传失败：res=%+v err=%v", upDirRes, err)
	}
	if _, err := os.Stat(filepath.Join(remoteRoot, "srv", "app", ".git", "HEAD")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(".git 不应被上传")
	}

	// 4. 增量上传 Sync：未改动时应 0 传输
	syncRes1, err := Sync(context.Background(), SyncOptions{
		CommonOptions: common,
		Source:        localSrc,
		Dest:          "myhost:/srv/app",
		Excludes:      []string{".git", "*.log"},
	}, nil)
	if err != nil {
		t.Fatalf("首次幂等 Sync 失败：%v", err)
	}
	if len(syncRes1.Transferred) != 0 || syncRes1.Unchanged != 2 {
		t.Fatalf("未改动目录不应重复传输：%+v", syncRes1)
	}

	// 远端制造一个多余文件和一个被 exclude 保护的日志文件，本地修改 a.txt
	if err := os.WriteFile(filepath.Join(remoteRoot, "srv", "app", "stale.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteRoot, "srv", "app", "keep.log"), []byte("keep-me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localSrc, "a.txt"), []byte("alpha-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(filepath.Join(localSrc, "a.txt"), future, future)

	// 先 dry-run 验证不落盘
	dryRes, err := Sync(context.Background(), SyncOptions{
		CommonOptions: common,
		Source:        localSrc,
		Dest:          "myhost:/srv/app",
		Excludes:      []string{".git", "*.log"},
		DryRun:        true,
		Delete:        true,
	}, nil)
	if err != nil {
		t.Fatalf("Sync dry-run 失败：%v", err)
	}
	if len(dryRes.Transferred) != 1 || dryRes.Transferred[0] != "a.txt" || len(dryRes.Deleted) != 1 || dryRes.Deleted[0] != "stale.txt" {
		t.Fatalf("dry-run 差异计划不符合预期：%+v", dryRes)
	}
	if _, err := os.Stat(filepath.Join(remoteRoot, "srv", "app", "stale.txt")); err != nil {
		t.Fatal("dry-run 不应实际删除远端文件")
	}

	// 正式执行 Sync（带 --delete + --checksum）
	syncRes2, err := Sync(context.Background(), SyncOptions{
		CommonOptions: common,
		Source:        localSrc,
		Dest:          "myhost:/srv/app",
		Excludes:      []string{".git", "*.log"},
		Delete:        true,
		Checksum:      true,
	}, nil)
	if err != nil {
		t.Fatalf("正式 Sync 失败：%v", err)
	}
	if len(syncRes2.Transferred) != 1 || syncRes2.Transferred[0] != "a.txt" || len(syncRes2.Deleted) != 1 || syncRes2.Deleted[0] != "stale.txt" {
		t.Fatalf("正式 Sync 结果不符合预期：%+v", syncRes2)
	}
	if _, err := os.Stat(filepath.Join(remoteRoot, "srv", "app", "stale.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("--delete 应删除远端多余文件 stale.txt")
	}
	if _, err := os.Stat(filepath.Join(remoteRoot, "srv", "app", "keep.log")); err != nil {
		t.Fatal("命中 --exclude 的远端文件 keep.log 不应被 --delete 删除")
	}

	// 5. 增量下载 Sync
	dlSyncRes, err := Sync(context.Background(), SyncOptions{
		CommonOptions: common,
		Source:        "myhost:/srv/app",
		Dest:          localDst,
		Excludes:      []string{".git", "*.log"},
	}, nil)
	if err != nil || len(dlSyncRes.Transferred) != 2 {
		t.Fatalf("增量下载 Sync 失败：res=%+v err=%v", dlSyncRes, err)
	}
	gotA, err := os.ReadFile(filepath.Join(localDst, "a.txt"))
	if err != nil || string(gotA) != "alpha-v2" {
		t.Fatalf("下载同步后 a.txt 内容异常：got=%q err=%v", string(gotA), err)
	}
}
