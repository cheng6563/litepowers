//go:build windows

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/cheng6563/litepowers/internal/config"
)

// Endpoint 返回 Windows Named Pipe 地址，按 cache_dir 哈希隔离不同实例。
func Endpoint(cfg *config.Config) string {
	if s := strings.TrimSpace(cfg.Daemon.Socket); s != "" {
		if strings.HasPrefix(s, `\\.\pipe\`) {
			return s
		}
		return `\\.\pipe\` + s
	}
	sum := sha256.Sum256([]byte(strings.ToLower(cfg.Mem.CacheDir)))
	return `\\.\pipe\lpt-daemon-` + hex.EncodeToString(sum[:6])
}

func listenIPC(endpoint string) (net.Listener, error) {
	return winio.ListenPipe(endpoint, &winio.PipeConfig{
		MessageMode:      false,
		InputBufferSize:  64 * 1024,
		OutputBufferSize: 64 * 1024,
	})
}

func cleanupIPC(_ string) {}

func dialIPC(ctx context.Context, endpoint string) (net.Conn, error) {
	timeout := 1500 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		if remain := time.Until(deadline); remain > 0 && remain < timeout {
			timeout = remain
		}
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return winio.DialPipeContext(dialCtx, endpoint)
}

func startDetached(exePath string, args []string) error {
	cmd := exec.Command(exePath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x00000008 | 0x00000200 | 0x08000000, // DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW
	}
	return cmd.Start()
}
