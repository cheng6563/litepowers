//go:build !windows

package daemon

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
)

// Endpoint 返回 Unix Domain Socket 路径。
func Endpoint(cfg *config.Config) string {
	if s := strings.TrimSpace(cfg.Daemon.Socket); s != "" {
		return s
	}
	return filepath.Join(cfg.Mem.CacheDir, "lpt-daemon.sock")
}

func listenIPC(endpoint string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(endpoint), 0o755); err != nil {
		return nil, err
	}
	// 探测是否已有存活实例，绝不删除正在服务的 socket。
	if conn, err := net.DialTimeout("unix", endpoint, 300*time.Millisecond); err == nil {
		_ = conn.Close()
		return nil, ErrAlreadyRunning
	}
	_ = os.Remove(endpoint)
	ln, err := net.Listen("unix", endpoint)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(endpoint, 0o600)
	return ln, nil
}

func cleanupIPC(endpoint string) {
	_ = os.Remove(endpoint)
}

func dialIPC(ctx context.Context, endpoint string) (net.Conn, error) {
	d := net.Dialer{Timeout: 1500 * time.Millisecond}
	return d.DialContext(ctx, "unix", endpoint)
}

func startDetached(exePath string, args []string) error {
	cmd := exec.Command(exePath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}
