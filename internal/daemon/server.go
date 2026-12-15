package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
	"github.com/cheng6563/litepowers/internal/mem"
)

// ErrAlreadyRunning 表示同一缓存目录的守护进程已在运行，并发启动方可直接退出。
var ErrAlreadyRunning = errors.New("守护进程已在运行")

// HealthInfo 描述懒启动守护进程的运行健康信息。
type HealthInfo struct {
	Running        bool   `json:"running"`
	PID            int    `json:"pid,omitempty"`
	Endpoint       string `json:"endpoint"`
	ConfigPath     string `json:"config_path,omitempty"`
	StartedAt      string `json:"started_at,omitempty"`
	IdleTimeoutSec int    `json:"idle_timeout_sec,omitempty"`
	Indexing       bool   `json:"indexing,omitempty"`
}

// Server 在本地 Named Pipe / Unix Socket 上托管长驻记忆索引服务，空闲后自动退出。
type Server struct {
	cfg       *config.Config
	endpoint  string
	logger    *logx.Logger
	memSvc    *mem.Service
	startedAt time.Time

	inFlight     atomic.Int64
	lastActivity atomic.Int64
	stopOnce     sync.Once
	stopCh       chan struct{}
}

// Run 启动本地守护进程并阻塞至收到停止信号或达到空闲超时。
func Run(cfg *config.Config, logger *logx.Logger) error {
	endpoint := Endpoint(cfg)
	releaseLock, err := mem.AcquireFileLock(cfg.Mem.CacheDir, "daemon", 500*time.Millisecond)
	if err != nil {
		if errors.Is(err, mem.ErrLockBusy) {
			logger.Info("daemon.already_running", "已有同缓存目录守护进程运行，本次启动直接退出", map[string]any{"endpoint": endpoint})
			return nil
		}
		return fmt.Errorf("获取守护进程单实例锁失败：%w", err)
	}
	defer releaseLock()

	memSvc, err := mem.OpenService(cfg.Mem, logger)
	if err != nil {
		return err
	}
	ln, err := listenIPC(endpoint)
	if err != nil {
		_ = memSvc.Close()
		if errors.Is(err, ErrAlreadyRunning) {
			logger.Info("daemon.already_running", "检测到已有存活 IPC 监听，本次退出", map[string]any{"endpoint": endpoint})
			return nil
		}
		return fmt.Errorf("监听本地 IPC 失败（%s）：%w", endpoint, err)
	}
	defer cleanupIPC(endpoint)

	s := &Server{
		cfg:       cfg,
		endpoint:  endpoint,
		logger:    logger,
		memSvc:    memSvc,
		startedAt: time.Now(),
		stopCh:    make(chan struct{}),
	}
	s.touch()
	// 启动时异步触发一次增量刷新，不阻塞监听就绪。
	memSvc.TriggerBackgroundSync()

	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.wrap(s.handleHealth))
	mux.HandleFunc("/stop", s.wrap(s.handleStop))
	mux.HandleFunc("/mem/search", s.wrap(s.handleMemSearch))
	mux.HandleFunc("/mem/read", s.wrap(s.handleMemRead))
	mux.HandleFunc("/mem/status", s.wrap(s.handleMemStatus))
	mux.HandleFunc("/mem/sync", s.wrap(s.handleMemSync))

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	logger.Info("daemon.started", "懒启动守护进程已就绪", map[string]any{
		"endpoint":    endpoint,
		"idleSec":     cfg.Daemon.IdleTimeoutSec,
		"config_path": cfg.Path,
	})

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	go s.watchIdle()
	go func() {
		select {
		case <-sigCh:
			logger.Info("daemon.signal", "收到系统信号，准备关闭守护进程", nil)
			s.requestStop()
		case <-s.stopCh:
		}
		// 立即中止后台扫描，确保 scan.lock 及时释放而不阻塞关闭。
		s.memSvc.CancelScan()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	err = httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		err = nil
	}
	_ = memSvc.Close()
	logger.Info("daemon.stopped", "守护进程已退出", map[string]any{"endpoint": endpoint})
	return err
}

func (s *Server) touch() {
	s.lastActivity.Store(time.Now().UnixNano())
}

func (s *Server) requestStop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
}

func (s *Server) watchIdle() {
	idle := time.Duration(s.cfg.Daemon.IdleTimeoutSec) * time.Second
	if idle <= 0 {
		idle = 10 * time.Minute
	}
	checkEvery := min(idle/2, 5*time.Second)
	if checkEvery < 50*time.Millisecond {
		checkEvery = 50 * time.Millisecond
	}
	ticker := time.NewTicker(checkEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			if s.inFlight.Load() > 0 || s.memSvc.IsIndexing() {
				s.touch()
				continue
			}
			last := time.Unix(0, s.lastActivity.Load())
			if time.Since(last) >= idle {
				s.logger.Info("daemon.idle_exit", "守护进程空闲超时自动退出", map[string]any{"idleSec": s.cfg.Daemon.IdleTimeoutSec})
				s.requestStop()
				return
			}
		}
	}
}

func (s *Server) wrap(fn func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.inFlight.Add(1)
		s.touch()
		defer func() {
			s.touch()
			s.inFlight.Add(-1)
		}()
		fn(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"error": err.Error()})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, HealthInfo{
		Running:        true,
		PID:            os.Getpid(),
		Endpoint:       s.endpoint,
		ConfigPath:     s.cfg.Path,
		StartedAt:      s.startedAt.UTC().Format(time.RFC3339),
		IdleTimeoutSec: s.cfg.Daemon.IdleTimeoutSec,
		Indexing:       s.memSvc.IsIndexing(),
	})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, errors.New("仅支持 POST"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": true, "pid": os.Getpid()})
	go func() {
		time.Sleep(30 * time.Millisecond)
		s.requestStop()
	}()
}

func (s *Server) handleMemSearch(w http.ResponseWriter, r *http.Request) {
	var opts mem.SearchOptions
	if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	res, err := s.memSvc.Search(opts)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMemRead(w http.ResponseWriter, r *http.Request) {
	var opts mem.ReadOptions
	if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	res, err := s.memSvc.Read(opts)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMemStatus(w http.ResponseWriter, _ *http.Request) {
	res, err := s.memSvc.Status()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMemSync(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Rebuild bool `json:"rebuild"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	res, err := s.memSvc.SyncNow(req.Rebuild)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
