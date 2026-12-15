package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
)

// ErrUnavailable 表示守护进程不可达或传输中断，调用方可降级本地直连执行。
var ErrUnavailable = errors.New("本地守护进程暂不可用")

// Client 通过本地 IPC 与懒启动守护进程通信。
type Client struct {
	cfg        *config.Config
	endpoint   string
	configFlag string
	httpClient *http.Client
	longClient *http.Client
	logger     *logx.Logger
}

// NewClient 创建本地守护进程客户端。
func NewClient(cfg *config.Config, configFlag string, logger *logx.Logger) *Client {
	ep := Endpoint(cfg)
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialIPC(ctx, ep)
		},
	}
	return &Client{
		cfg:        cfg,
		endpoint:   ep,
		configFlag: configFlag,
		httpClient: &http.Client{Transport: tr, Timeout: 60 * time.Second},
		longClient: &http.Client{Transport: tr, Timeout: 30 * time.Minute},
		logger:     logger,
	}
}

// Health 查询守护进程是否正在运行（带短超时保护）。
func (c *Client) Health(ctx context.Context) (*HealthInfo, error) {
	hCtx, cancel := withDefaultTimeout(ctx, 2*time.Second)
	defer cancel()
	var info HealthInfo
	if err := c.doJSON(hCtx, c.httpClient, http.MethodGet, "/health", nil, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// Stop 请求正在运行的守护进程优雅退出。
func (c *Client) Stop(ctx context.Context) (bool, error) {
	sCtx, cancel := withDefaultTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := c.Health(sCtx); err != nil {
		return false, nil
	}
	var resp map[string]any
	if err := c.doJSON(sCtx, c.httpClient, http.MethodPost, "/stop", map[string]any{}, &resp); err != nil {
		return false, err
	}
	c.logger.Info("daemon.stop.requested", "已发送守护进程停止指令", map[string]any{"endpoint": c.endpoint})
	return true, nil
}

// EnsureRunning 确保本地守护进程已就绪；未启动时自动在后台懒启动。
func (c *Client) EnsureRunning(ctx context.Context) error {
	probeCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	_, err := c.Health(probeCtx)
	cancel()
	if err == nil {
		return nil
	}

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("%w：%v", ErrUnavailable, err)
	}
	args := []string{}
	cfgPath := c.configFlag
	if cfgPath == "" && c.cfg.Loaded {
		cfgPath = c.cfg.Path
	}
	if cfgPath != "" {
		args = append(args, "--config", cfgPath)
	}
	args = append(args, "daemon", "run")

	c.logger.Info("daemon.autostart", "守护进程未运行，后台懒启动中", map[string]any{"exe": exePath, "endpoint": c.endpoint})
	if err := startDetached(exePath, args); err != nil {
		c.logger.Info("daemon.autostart.failed", "后台懒启动守护进程失败", map[string]any{"error": err.Error()})
		return fmt.Errorf("%w：%v", ErrUnavailable, err)
	}

	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		time.Sleep(80 * time.Millisecond)
		pCtx, pCancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_, herr := c.Health(pCtx)
		pCancel()
		if herr == nil {
			return nil
		}
	}
	return fmt.Errorf("%w：等待就绪超时", ErrUnavailable)
}

// Call 确保守护进程就绪后发起常规 IPC 请求；若恰逢空闲退出则重试一次。
func (c *Client) Call(ctx context.Context, method, path string, reqBody, out any) error {
	return c.callWithClient(ctx, c.httpClient, method, path, reqBody, out)
}

// CallLong 面向长耗时任务（如全量索引同步/重建）发起 IPC 请求，不受 60 秒短超时限制。
func (c *Client) CallLong(ctx context.Context, method, path string, reqBody, out any) error {
	return c.callWithClient(ctx, c.longClient, method, path, reqBody, out)
}

func (c *Client) callWithClient(ctx context.Context, hc *http.Client, method, path string, reqBody, out any) error {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.EnsureRunning(ctx); err != nil {
			return err
		}
		err := c.doJSON(ctx, hc, method, path, reqBody, out)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrUnavailable) {
			return err
		}
		lastErr = err
	}
	return lastErr
}

func (c *Client) doJSON(ctx context.Context, hc *http.Client, method, path string, reqBody, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://lpt.local"+path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("%w：%v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%w：%v", ErrUnavailable, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &errObj) == nil && errObj.Error != "" {
			return errors.New(errObj.Error)
		}
		return fmt.Errorf("守护进程返回 HTTP %d: %s", resp.StatusCode, string(data))
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, has := ctx.Deadline(); has {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}
