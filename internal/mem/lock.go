package mem

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

// ErrLockBusy 表示索引扫描锁当前正由另一个存活进程持有。
var ErrLockBusy = errors.New("记忆索引正被其他进程占用")

type lockMeta struct {
	PID       int    `json:"pid"`
	Token     string `json:"token"`
	CreatedAt string `json:"createdAt"`
}

// AcquireFileLock 获取跨进程文件锁并返回释放函数，自动清理已退出进程的遗留锁。
func AcquireFileLock(cacheDir, name string, timeout time.Duration) (func(), error) {
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(cacheDir, name+".lock")
	token := uuid.NewString()
	deadline := time.Now().Add(timeout)

	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			isConflict := os.IsExist(err)
			if !isConflict && os.IsPermission(err) {
				// Windows 上文件正被创建或删除瞬间可能返回 EPERM，仅当锁文件确实存在时才按冲突重试。
				if _, serr := os.Stat(lockPath); serr == nil {
					isConflict = true
				}
			}
			if !isConflict {
				return nil, err
			}
			if raw, rerr := os.ReadFile(lockPath); rerr == nil {
				var meta lockMeta
				if json.Unmarshal(raw, &meta) == nil && meta.PID > 0 && meta.Token != "" {
					if !processAlive(meta.PID) {
						_ = os.Remove(lockPath)
						continue
					}
				} else if info, serr := os.Stat(lockPath); serr == nil && time.Since(info.ModTime()) > 30*time.Second {
					_ = os.Remove(lockPath)
					continue
				}
			} else if os.IsNotExist(rerr) {
				continue
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("%w：%s", ErrLockBusy, name)
			}
			time.Sleep(25 * time.Millisecond)
			continue
		}

		metaBytes, _ := json.Marshal(lockMeta{
			PID:       os.Getpid(),
			Token:     token,
			CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		})
		_, _ = f.Write(metaBytes)
		_ = f.Close()

		release := func() {
			if raw, rerr := os.ReadFile(lockPath); rerr == nil {
				var meta lockMeta
				if json.Unmarshal(raw, &meta) == nil && meta.Token == token {
					_ = os.Remove(lockPath)
				}
			}
		}
		return release, nil
	}
}

// withFileLock 在跨进程文件锁保护下执行回调。
func withFileLock(cacheDir, name string, timeout time.Duration, fn func() error) error {
	release, err := AcquireFileLock(cacheDir, name, timeout)
	if err != nil {
		return err
	}
	defer release()
	return fn()
}
