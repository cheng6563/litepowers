//go:build windows

package trash

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"math/big"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/cheng6563/litepowers/internal/logx"
)

var (
	reWinDriveRoot = regexp.MustCompile(`(?i)^[a-z]:$`)
	reWinUsersRoot = regexp.MustCompile(`(?i)^[a-z]:/users(?:/[^/]+)?$`)
	reWinSysRoot   = regexp.MustCompile(`(?i)^[a-z]:/windows(?:/.*)?$`)
)

func randomString(n int) string {
	const letters = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	b := make([]byte, n)
	max := big.NewInt(int64(len(letters)))
	for i := range b {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			b[i] = letters[int(time.Now().UnixNano()+int64(i))%len(letters)]
			continue
		}
		b[i] = letters[v.Int64()]
	}
	return string(b)
}

// encodeIFile 按 Windows 10/11 Version 2 格式编码回收站 $I 索引内容。
func encodeIFile(originalPath string, fileSize int64, deletedAt time.Time) ([]byte, error) {
	targetPathUTF16 := utf16.Encode([]rune(originalPath + "\x00"))
	buf := new(bytes.Buffer)
	if err := binary.Write(buf, binary.LittleEndian, int64(2)); err != nil {
		return nil, err
	}
	if err := binary.Write(buf, binary.LittleEndian, fileSize); err != nil {
		return nil, err
	}
	filetime := deletedAt.UnixNano()/100 + 116444736000000000
	if err := binary.Write(buf, binary.LittleEndian, filetime); err != nil {
		return nil, err
	}
	if err := binary.Write(buf, binary.LittleEndian, int32(len(targetPathUTF16))); err != nil {
		return nil, err
	}
	for _, ch := range targetPathUTF16 {
		if err := binary.Write(buf, binary.LittleEndian, ch); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func stripWinVerbatim(p string) string {
	if strings.HasPrefix(p, `\\?\UNC\`) {
		return `\\` + strings.TrimPrefix(p, `\\?\UNC\`)
	}
	return strings.TrimPrefix(p, `\\?\`)
}

func isProtectedWindowsPath(absPath, home string) bool {
	cleaned := stripWinVerbatim(absPath)
	norm := strings.TrimRight(filepath.ToSlash(filepath.Clean(cleaned)), "/. ")
	if reWinDriveRoot.MatchString(norm) || reWinUsersRoot.MatchString(norm) || reWinSysRoot.MatchString(norm) {
		return true
	}
	if home != "" {
		homeNorm := strings.TrimRight(filepath.ToSlash(filepath.Clean(stripWinVerbatim(home))), "/. ")
		if strings.EqualFold(norm, homeNorm) {
			return true
		}
	}
	return false
}

func isDriveVolume(vol string) bool {
	return len(vol) == 2 && ((vol[0] >= 'A' && vol[0] <= 'Z') || (vol[0] >= 'a' && vol[0] <= 'z')) && vol[1] == ':'
}

func createUniqueIndexFile(recycleBinPath, ext string, payload []byte) (iFilePath, destPath string, err error) {
	for attempt := 0; attempt < 32; attempt++ {
		randStr := randomString(6)
		candI := filepath.Join(recycleBinPath, "$I"+randStr+ext)
		candR := filepath.Join(recycleBinPath, "$R"+randStr+ext)
		f, openErr := os.OpenFile(candI, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if os.IsExist(openErr) {
			continue
		}
		if openErr != nil {
			return "", "", fmt.Errorf("创建回收站索引文件失败：%w", openErr)
		}
		if _, statErr := os.Lstat(candR); !os.IsNotExist(statErr) {
			_ = f.Close()
			_ = os.Remove(candI)
			continue
		}
		if _, werr := f.Write(payload); werr != nil {
			_ = f.Close()
			_ = os.Remove(candI)
			return "", "", fmt.Errorf("写入回收站索引文件失败：%w", werr)
		}
		if cerr := f.Close(); cerr != nil {
			_ = os.Remove(candI)
			return "", "", fmt.Errorf("关闭回收站索引文件失败：%w", cerr)
		}
		return candI, candR, nil
	}
	return "", "", fmt.Errorf("无法在回收站分配唯一索引名（重试 32 次均冲突）")
}

func moveOneWindows(srcPath, home string, logger *logx.Logger) error {
	absSrc, err := absoluteEntry(stripWinVerbatim(srcPath))
	if err != nil {
		return fmt.Errorf("无法解析绝对路径：%w", err)
	}
	absSrc = stripWinVerbatim(absSrc)
	if isProtectedWindowsPath(absSrc, home) {
		return fmt.Errorf("拒绝移动受保护的系统目录或用户主目录：%s", absSrc)
	}
	vol := filepath.VolumeName(absSrc)
	if !isDriveVolume(vol) {
		return fmt.Errorf("仅支持本地盘符路径移入 Windows 回收站，不支持 UNC 或无盘符路径：%s", absSrc)
	}
	info, err := os.Lstat(absSrc)
	if err != nil {
		return fmt.Errorf("无法访问路径：%w", err)
	}
	u, err := user.Current()
	if err != nil {
		return fmt.Errorf("无法获取当前用户 SID：%w", err)
	}
	recycleBinPath := filepath.Join(vol+`\`, "$Recycle.Bin", u.Uid)
	if err := os.MkdirAll(recycleBinPath, 0o755); err != nil {
		return fmt.Errorf("无法创建回收站 SID 目录：%w", err)
	}
	if ptr, err := syscall.UTF16PtrFromString(recycleBinPath); err == nil {
		_ = syscall.SetFileAttributes(ptr, syscall.FILE_ATTRIBUTE_HIDDEN|syscall.FILE_ATTRIBUTE_SYSTEM)
	}
	if bPtr, err := syscall.UTF16PtrFromString(filepath.Join(vol+`\`, "$Recycle.Bin")); err == nil {
		_ = syscall.SetFileAttributes(bPtr, syscall.FILE_ATTRIBUTE_HIDDEN|syscall.FILE_ATTRIBUTE_SYSTEM)
	}

	payload, err := encodeIFile(absSrc, info.Size(), time.Now())
	if err != nil {
		return fmt.Errorf("编码回收站索引失败：%w", err)
	}
	iFilePath, destPath, err := createUniqueIndexFile(recycleBinPath, filepath.Ext(absSrc), payload)
	if err != nil {
		return err
	}

	if err := os.Rename(absSrc, destPath); err != nil {
		_ = os.Remove(iFilePath)
		return fmt.Errorf("Windows 拒绝移动路径：%w", err)
	}
	logger.Info("trash.moved.windows", "已将路径移入 Windows 回收站", map[string]any{
		"source": absSrc,
		"dest":   destPath,
		"index":  iFilePath,
	})
	return nil
}

func movePlatform(paths []string, logger *logx.Logger) BatchResult {
	home, _ := os.UserHomeDir()
	results := make([]ItemResult, len(paths))
	for i, input := range paths {
		if strings.TrimSpace(input) == "" {
			results[i] = outcome(input, 2, "路径必须为非空字符串")
			continue
		}
		if err := moveOneWindows(input, home, logger); err != nil {
			logger.Info("trash.failed.windows", "移入 Windows 回收站失败", map[string]any{
				"path":  input,
				"error": err.Error(),
			})
			results[i] = outcome(input, 1, err.Error())
		} else {
			results[i] = outcome(input, 0, "已移入 Windows 回收站")
		}
	}
	return summarize(results)
}
