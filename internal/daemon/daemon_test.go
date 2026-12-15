package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
	"github.com/cheng6563/litepowers/internal/mem"
)

func TestServerAndClientIPC(t *testing.T) {
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	cfg := &config.Config{
		Mem: config.MemConfig{
			CacheDir:         cacheDir,
			ScanIntervalSec:  60,
			FirstScanWaitSec: 5,
			Roots:            []config.RootSpec{},
		},
		Daemon: config.DaemonConfig{
			IdleTimeoutSec: 30,
		},
	}
	logger := logx.New(cacheDir)

	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(cfg, logger)
	}()

	client := NewClient(cfg, "", logger)
	var health *HealthInfo
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		health, err = client.Health(context.Background())
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil || health == nil || !health.Running {
		t.Fatalf("守护进程健康检查失败：err=%v health=%+v", err, health)
	}

	var status mem.ServiceStatus
	if err := client.Call(context.Background(), "GET", "/mem/status", nil, &status); err != nil {
		t.Fatalf("通过 IPC 查询 mem status 失败：%v", err)
	}
	if status.Database == "" {
		t.Fatalf("期望返回数据库路径，实际：%+v", status)
	}

	stopped, err := client.Stop(context.Background())
	if err != nil || !stopped {
		t.Fatalf("停止守护进程失败：stopped=%v err=%v", stopped, err)
	}

	select {
	case runErr := <-errCh:
		if runErr != nil {
			t.Fatalf("守护进程异常退出：%v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待守护进程退出超时")
	}
}
