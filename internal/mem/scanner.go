package mem

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
)

var reDshFile = regexp.MustCompile(`(?i)/session(?:\.v(\d+))?\.jsonl(?:\.zstd)?$`)

type catalogEntry struct {
	Path  string
	Agent string
	Kind  string
}

// ScanStatus 描述当前或最近一次扫描的状态与进度。
type ScanStatus struct {
	Indexing  bool   `json:"indexing"`
	LastScan  string `json:"lastScan,omitempty"`
	Error     string `json:"error,omitempty"`
	Processed int    `json:"processed"`
	Total     int    `json:"total"`
	Changed   int    `json:"changed"`
	Errors    int    `json:"errors"`
}

// Scanner 负责遍历各 Agent 历史目录并增量刷新 SQLite 索引，支持随时取消。
type Scanner struct {
	cfg    config.MemConfig
	store  *Store
	logger *logx.Logger

	mu       sync.Mutex
	running  chan struct{}
	cancelFn context.CancelFunc
	lastScan string
	lastErr  string
	progress ScanStatus
}

// NewScanner 创建来源目录增量扫描器。
func NewScanner(cfg config.MemConfig, store *Store, logger *logx.Logger) *Scanner {
	return &Scanner{cfg: cfg, store: store, logger: logger}
}

func latestDshFiles(paths []string) []string {
	type bestItem struct {
		path    string
		version int
	}
	best := map[string]bestItem{}
	for _, p := range paths {
		m := reDshFile.FindStringSubmatch(p)
		if m == nil {
			continue
		}
		dir := p[:strings.LastIndex(p, "/")]
		ver := 0
		if m[1] != "" {
			ver, _ = strconv.Atoi(m[1])
		}
		if cur, ok := best[dir]; !ok || ver > cur.version {
			best[dir] = bestItem{path: p, version: ver}
		}
	}
	out := make([]string, 0, len(best))
	for _, item := range best {
		out = append(out, item.path)
	}
	return out
}

func walkDir(ctx context.Context, root string, antigravityBrain bool, out *[]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	normRoot := filepath.ToSlash(root)
	inSystemGenerated := antigravityBrain && strings.HasSuffix(normRoot, "/.system_generated")
	inLogs := antigravityBrain && strings.HasSuffix(normRoot, "/.system_generated/logs")

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".tmp") || strings.Contains(name, "sync-conflict-") || name == "垃圾桶" {
			continue
		}
		full := filepath.ToSlash(filepath.Join(root, name))
		isDir := entry.IsDir()
		if !isDir && entry.Type()&os.ModeSymlink != 0 {
			if info, serr := os.Stat(full); serr == nil {
				isDir = info.IsDir()
			} else {
				continue
			}
		}
		if isDir && antigravityBrain {
			if inSystemGenerated {
				if name != "logs" {
					continue
				}
			} else if inLogs && name == "chunks" {
				continue
			} else if name == "tempmediaStorage" || name == "scratch" {
				continue
			} else if strings.HasPrefix(name, ".") && name != ".system_generated" {
				continue
			}
		} else if strings.HasPrefix(name, ".") {
			continue
		}
		if isDir {
			if err := walkDir(ctx, full, antigravityBrain, out); err != nil {
				return err
			}
		} else {
			*out = append(*out, full)
		}
	}
	return nil
}

func (sc *Scanner) catalog(ctx context.Context) ([]catalogEntry, error) {
	found := map[string]catalogEntry{}
	for _, root := range sc.cfg.Roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if root.Agent == "dsh" {
			var paths []string
			if err := walkDir(ctx, root.Dir, false, &paths); err != nil {
				return nil, err
			}
			for _, p := range latestDshFiles(paths) {
				if _, ok := found[p]; !ok {
					found[p] = catalogEntry{Path: p, Agent: "dsh", Kind: "session"}
				}
			}
			continue
		}
		agyBrain := root.Agent == "antigravity" && !root.Memory
		var paths []string
		if err := walkDir(ctx, root.Dir, agyBrain, &paths); err != nil {
			return nil, err
		}
		for _, p := range paths {
			lower := strings.ToLower(p)
			kind := ""
			if agyBrain {
				if strings.HasSuffix(lower, "/.system_generated/logs/transcript_full.jsonl") {
					kind = "session"
				} else if strings.HasSuffix(lower, ".md") && !strings.HasSuffix(lower, "/memory.md") && !strings.Contains(lower, "/.system_generated/") {
					kind = "memory"
				}
			} else {
				if strings.HasSuffix(lower, ".jsonl") && !root.Memory && !strings.Contains(p, "/subagents/") {
					kind = "session"
				} else if strings.HasSuffix(lower, ".md") && !strings.HasSuffix(lower, "/memory.md") && (root.Memory || strings.Contains(p, "/memory/")) {
					kind = "memory"
				}
			}
			if kind != "" {
				if _, ok := found[p]; !ok {
					found[p] = catalogEntry{Path: p, Agent: root.Agent, Kind: kind}
				}
			}
		}
	}
	out := make([]catalogEntry, 0, len(found))
	for _, v := range found {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path > out[j].Path })
	return out, nil
}

// StartAsync 在后台启动一次去重增量扫描，并返回本次扫描完成时关闭的通道。
func (sc *Scanner) StartAsync() (<-chan struct{}, bool) {
	sc.mu.Lock()
	if sc.running != nil {
		ch := sc.running
		sc.mu.Unlock()
		return ch, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan struct{})
	sc.running = ch
	sc.cancelFn = cancel
	sc.progress = ScanStatus{}
	sc.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			sc.mu.Lock()
			close(ch)
			sc.running = nil
			sc.cancelFn = nil
			sc.mu.Unlock()
		}()
		_ = sc.runLocked(ctx, false)
	}()
	return ch, true
}

// Cancel 主动中止正在运行的扫描任务。
func (sc *Scanner) Cancel() {
	sc.mu.Lock()
	cancel := sc.cancelFn
	sc.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// CancelAndWait 取消正在进行的扫描并在超时窗口内等待其安全释放锁与资源。
func (sc *Scanner) CancelAndWait(timeout time.Duration) {
	sc.mu.Lock()
	ch := sc.running
	cancel := sc.cancelFn
	sc.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if ch == nil {
		return
	}
	if timeout <= 0 {
		<-ch
		return
	}
	select {
	case <-ch:
	case <-time.After(timeout):
	}
}

// Sync 同步执行一次增量扫描并等待完成。
func (sc *Scanner) Sync() error {
	ch, _ := sc.StartAsync()
	<-ch
	sc.mu.Lock()
	errMsg := sc.lastErr
	sc.mu.Unlock()
	if errMsg != "" {
		return errors.New(errMsg)
	}
	return nil
}

// SyncRebuild 先中止任何正在运行的扫描，再在单进程+跨进程锁保护下原子重建索引库。
func (sc *Scanner) SyncRebuild() error {
	sc.CancelAndWait(10 * time.Second)
	sc.mu.Lock()
	for sc.running != nil {
		ch := sc.running
		sc.mu.Unlock()
		<-ch
		sc.mu.Lock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan struct{})
	sc.running = ch
	sc.cancelFn = cancel
	sc.progress = ScanStatus{}
	sc.mu.Unlock()

	defer func() {
		cancel()
		sc.mu.Lock()
		close(ch)
		sc.running = nil
		sc.cancelFn = nil
		sc.mu.Unlock()
	}()
	return sc.runLocked(ctx, true)
}

func (sc *Scanner) runLocked(ctx context.Context, rebuild bool) error {
	timeout := 2 * time.Second
	if rebuild {
		timeout = 15 * time.Second
	}
	err := withFileLock(sc.cfg.CacheDir, "scan", timeout, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if rebuild {
			if err := sc.store.Rebuild(); err != nil {
				sc.setError(err)
				return err
			}
		}
		return sc.scan(ctx)
	})
	if errors.Is(err, ErrLockBusy) {
		sc.logger.Info("mem.scan.skipped", "其他进程正在扫描索引，本次跳过", map[string]any{"rebuild": rebuild})
		if rebuild {
			return err
		}
		return nil
	}
	if errors.Is(err, context.Canceled) {
		sc.logger.Info("mem.scan.canceled", "索引扫描收到中止信号并已安全退出", nil)
		return nil
	}
	return err
}

func (sc *Scanner) scan(ctx context.Context) error {
	started := time.Now()
	files, err := sc.catalog(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			sc.setError(err)
		}
		return err
	}
	previous, err := sc.store.Sources()
	if err != nil {
		sc.setError(err)
		return err
	}

	sc.mu.Lock()
	sc.progress = ScanStatus{Total: len(files)}
	sc.mu.Unlock()

	agyCache := NewAgyProjectCache()
	present := make(map[string]struct{}, len(files))
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		present[file.Path] = struct{}{}
		info, err := os.Stat(file.Path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			sc.setError(err)
			return err
		}
		mtimeMs := float64(info.ModTime().UnixNano()) / 1e6
		src := SourceRow{
			Path:  file.Path,
			Agent: file.Agent,
			Kind:  file.Kind,
			Size:  info.Size(),
			Mtime: mtimeMs,
		}
		prior, hasPrior := previous[file.Path]
		sc.mu.Lock()
		sc.progress.Processed++
		sc.mu.Unlock()

		unchanged := hasPrior && prior.Size == src.Size && prior.Mtime == src.Mtime
		if unchanged && (prior.Status == "ignored" || (prior.Status == "ready" && prior.ParserVersion == ParserVersion)) {
			continue
		}

		fallbackTime := info.ModTime().UTC().Format(time.RFC3339Nano)
		var docs []Document
		if file.Kind == "session" {
			docs, err = SessionDocumentsWithCache(file.Agent, file.Path, fallbackTime, agyCache)
		} else {
			raw, rerr := os.ReadFile(file.Path)
			if rerr != nil {
				err = rerr
			} else {
				docs = MemoryDocuments(file.Agent, file.Path, string(raw), fallbackTime)
			}
		}
		if err != nil {
			status := "pending"
			if errors.Is(err, ErrNotSession) {
				status = "ignored"
			}
			_ = sc.store.MarkSource(src, err.Error(), status)
			if status == "pending" {
				sc.mu.Lock()
				sc.progress.Errors++
				sc.mu.Unlock()
			}
			if !hasPrior || prior.Error != err.Error() {
				sc.logger.Info("mem.source."+status, "来源文件解析未入库", map[string]any{
					"agent": file.Agent,
					"path":  file.Path,
					"error": err.Error(),
				})
			}
			continue
		}
		if err := sc.store.ReplaceSource(src, docs); err != nil {
			sc.setError(err)
			return err
		}
		sc.mu.Lock()
		sc.progress.Changed++
		sc.mu.Unlock()
	}

	var removed []string
	for p := range previous {
		if _, ok := present[p]; !ok {
			removed = append(removed, p)
		}
	}
	if err := sc.store.RemoveSources(removed); err != nil {
		sc.setError(err)
		return err
	}

	sc.mu.Lock()
	sc.lastScan = time.Now().UTC().Format(time.RFC3339Nano)
	sc.lastErr = ""
	prog := sc.progress
	sc.mu.Unlock()

	sc.logger.Info("mem.scan.complete", "索引增量扫描完成", map[string]any{
		"total":     prog.Total,
		"processed": prog.Processed,
		"changed":   prog.Changed,
		"errors":    prog.Errors,
		"removed":   len(removed),
		"elapsedMs": time.Since(started).Milliseconds(),
	})
	return nil
}

func (sc *Scanner) setError(err error) {
	sc.mu.Lock()
	sc.lastErr = err.Error()
	sc.mu.Unlock()
	sc.logger.Info("mem.scan.failed", "索引扫描失败", map[string]any{"error": err.Error()})
}

// Status 返回当前扫描状态快照。
func (sc *Scanner) Status() ScanStatus {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	st := sc.progress
	st.Indexing = sc.running != nil
	st.LastScan = sc.lastScan
	st.Error = sc.lastErr
	return st
}
