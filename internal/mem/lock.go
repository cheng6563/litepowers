package mem

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrLockBusy 表示索引扫描或守护进程锁当前正由另一个存活进程持有。
var ErrLockBusy = errors.New("记忆索引正被其他进程占用")

type lockMeta struct {
	PID       int    `json:"pid"`
	CreatedAt string `json:"createdAt"`
}

// AcquireFileLock 通过操作系统原生文件锁获取跨进程排他锁，进程异常退出后由内核自动释放。
func AcquireFileLock(cacheDir, name string, timeout time.Duration) (func(), error) {
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(cacheDir, name+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	for {
		ok, lockErr := tryLockFile(f)
		if lockErr != nil {
			_ = f.Close()
			return nil, lockErr
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("%w：%s", ErrLockBusy, name)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// 写入持有者元信息仅用于排查诊断，不作为锁存活判定依据。
	if metaBytes, merr := json.Marshal(lockMeta{
		PID:       os.Getpid(),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}); merr == nil {
		_ = f.Truncate(0)
		_, _ = f.Seek(0, 0)
		_, _ = f.Write(metaBytes)
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			unlockFile(f)
			_ = f.Close()
		})
	}
	return release, nil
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
