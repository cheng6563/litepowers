//go:build !windows

package trash

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cheng6563/litepowers/internal/logx"
)

type windowsEntry struct {
	index  int
	path   string
	target string
}

func privateTrashDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("回收站目录必须归当前用户所有，且仅当前用户可访问：%s", dir)
	}
	return nil
}

func mountPoint(path string) (string, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	best := "/"
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mount := unescape.Replace(fields[4])
		if len(mount) > len(best) && (path == mount || strings.HasPrefix(path, mount+"/")) {
			best = mount
		}
	}
	return best, nil
}

func writeTrash(root, path, original string, logger *logx.Logger) error {
	for _, dir := range []string{root, filepath.Join(root, "files"), filepath.Join(root, "info")} {
		if err := privateTrashDir(dir); err != nil {
			return err
		}
	}
	contents := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n",
		(&url.URL{Path: original}).EscapedPath(), time.Now().Format("2006-01-02T15:04:05"))
	name := filepath.Base(path)
	for suffix := 0; ; suffix++ {
		entry := name
		if suffix != 0 {
			entry += "." + strconv.Itoa(suffix)
		}
		infoPath := filepath.Join(root, "info", entry+".trashinfo")
		index, err := os.OpenFile(infoPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		target := filepath.Join(root, "files", entry)
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			index.Close()
			if cleanup := os.Remove(infoPath); cleanup != nil {
				return errors.Join(err, cleanup)
			}
			if err != nil {
				return err
			}
			continue
		}
		_, writeErr := index.WriteString(contents)
		if err := errors.Join(writeErr, index.Close()); err != nil {
			return errors.Join(err, os.Remove(infoPath))
		}
		if err := os.Rename(path, target); err != nil {
			return errors.Join(err, os.Remove(infoPath))
		}
		logger.Info("trash.moved.unix", "已将路径移入 Linux 回收站", map[string]any{
			"source": path,
			"dest":   target,
			"index":  infoPath,
		})
		return nil
	}
}

func recycleOnMount(mount, path, original string, logger *logx.Logger) error {
	uid := strconv.Itoa(os.Geteuid())
	shared := filepath.Join(mount, ".Trash")
	if info, err := os.Lstat(shared); err == nil && info.IsDir() && info.Mode()&os.ModeSticky != 0 {
		userTrash := filepath.Join(shared, uid)
		if err := privateTrashDir(userTrash); err == nil {
			return writeTrash(userTrash, path, original, logger)
		}
	}
	return writeTrash(filepath.Join(mount, ".Trash-"+uid), path, original, logger)
}

func recycleLinux(home, path string, logger *logx.Logger) error {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(dataHome) {
		dataHome = filepath.Join(home, ".local", "share")
	}
	if err := os.MkdirAll(dataHome, 0o700); err != nil {
		return err
	}
	err := writeTrash(filepath.Join(dataHome, "Trash"), path, path, logger)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	mount, err := mountPoint(path)
	if err != nil {
		return err
	}
	if mount == path {
		return fmt.Errorf("拒绝移动挂载点：%s", path)
	}
	relative, err := filepath.Rel(mount, path)
	if err != nil {
		return err
	}
	return recycleOnMount(mount, path, relative, logger)
}

func translateWSL(wslpath, path string) (string, error) {
	original := filepath.Dir(path)
	mount, err := mountPoint(path)
	if err != nil {
		return "", err
	}
	if mount == path {
		original = path
	}
	output, err := exec.Command(wslpath, "-w", original).Output()
	if err != nil {
		return "", err
	}
	translated := strings.TrimSuffix(strings.TrimSuffix(string(output), "\n"), "\r")
	if original != path {
		translated = strings.TrimRight(translated, "\\/") + "\\" + filepath.Base(path)
	}
	if len(translated) >= 3 && translated[1] == ':' && (translated[2] == '\\' || translated[2] == '/') {
		return translated, nil
	}
	return "", nil
}

func findWindowsLptExe() (string, error) {
	if self, err := os.Executable(); err == nil {
		candidates := []string{filepath.Join(filepath.Dir(self), "lpt.exe")}
		if resolved, rerr := filepath.EvalSymlinks(self); rerr == nil && resolved != self {
			candidates = append(candidates, filepath.Join(filepath.Dir(resolved), "lpt.exe"))
		}
		for _, c := range candidates {
			if info, serr := os.Stat(c); serr == nil && !info.IsDir() {
				return c, nil
			}
		}
	}
	if exe, err := exec.LookPath("lpt.exe"); err == nil {
		return exe, nil
	}
	return "", fmt.Errorf("未找到 lpt.exe（请与 Linux lpt 同目录放置或加入 PATH）")
}

func recycleWSL(entries []windowsEntry, results []ItemResult, logger *logx.Logger) error {
	exe, err := findWindowsLptExe()
	if err != nil {
		return err
	}
	args := []string{"trash", "--json"}
	for _, entry := range entries {
		args = append(args, entry.target)
	}
	logger.Info("trash.wsl.forward", "WSL 转发 Windows 卷路径至 lpt.exe", map[string]any{"exe": exe, "count": len(entries)})
	output, err := exec.Command(exe, args...).Output()
	var batch BatchResult
	if jsonErr := json.Unmarshal(output, &batch); jsonErr != nil {
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
				return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
			}
			return err
		}
		return jsonErr
	}
	if len(batch.Results) != len(entries) {
		return fmt.Errorf("Windows lpt 返回的结果数与请求不符")
	}
	for i, entry := range entries {
		r := batch.Results[i]
		r.Path = entry.path
		results[entry.index] = r
	}
	return nil
}

func movePlatform(paths []string, logger *logx.Logger) BatchResult {
	results := make([]ItemResult, len(paths))
	home, err := os.UserHomeDir()
	if err == nil {
		home, err = filepath.EvalSymlinks(home)
	}
	if err != nil {
		for i, path := range paths {
			results[i] = outcome(path, 3, err.Error())
		}
		return summarize(results)
	}
	wslpath, _ := exec.LookPath("wslpath")
	var windows []windowsEntry
	for i, input := range paths {
		if strings.TrimSpace(input) == "" {
			results[i] = outcome(input, 2, "路径必须为非空字符串")
			continue
		}
		path, err := absoluteEntry(input)
		if err != nil {
			results[i] = outcome(input, 1, err.Error())
			continue
		}
		if path == home || path == "/" {
			results[i] = outcome(path, 1, "拒绝移动根目录或当前用户主目录")
			continue
		}
		if _, err := os.Lstat(path); err != nil {
			results[i] = outcome(path, 1, err.Error())
			continue
		}
		if wslpath != "" {
			target, err := translateWSL(wslpath, path)
			if err != nil {
				results[i] = outcome(path, 3, err.Error())
				continue
			}
			if target != "" {
				windows = append(windows, windowsEntry{index: i, path: path, target: target})
				continue
			}
		}
		if err := recycleLinux(home, path, logger); err != nil {
			logger.Info("trash.failed.unix", "移入 Linux 回收站失败", map[string]any{"path": path, "error": err.Error()})
			results[i] = outcome(path, 1, err.Error())
		} else {
			results[i] = outcome(path, 0, "已移入 Linux 回收站")
		}
	}
	if len(windows) != 0 {
		if err := recycleWSL(windows, results, logger); err != nil {
			for _, entry := range windows {
				results[entry.index] = outcome(entry.path, 3, fmt.Sprintf("Windows 回收站调用失败：%v", err))
			}
		}
	}
	return summarize(results)
}
