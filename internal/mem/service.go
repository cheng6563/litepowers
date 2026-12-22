package mem

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
)

const searchBudgetRunes = 6000

// SearchResponse 表示 mem search 的返回结果。
type SearchResponse struct {
	Matches []SearchHit `json:"matches"`
	Note    string      `json:"note,omitempty"`
}

// ServiceStatus 表示 mem status 的完整状态视图。
type ServiceStatus struct {
	Database  string            `json:"database"`
	Documents []CountRow        `json:"documents"`
	Sources   []CountRow        `json:"sources"`
	Pending   []PendingRow      `json:"pending"`
	Scan      ScanStatus        `json:"scan"`
	Roots     []config.RootSpec `json:"roots"`
}

// Service 协调 SQLite 索引库与后台增量扫描器，供 CLI 与 Daemon 共同调用。
type Service struct {
	cfg     config.MemConfig
	store   *Store
	scanner *Scanner
	logger  *logx.Logger

	syncMu  sync.Mutex
	mu      sync.Mutex
	scanned time.Time
}

// OpenService 打开记忆检索服务实例。
func OpenService(cfg config.MemConfig, logger *logx.Logger) (*Service, error) {
	store, err := OpenStore(cfg.CacheDir, logger)
	if err != nil {
		return nil, err
	}
	return &Service{
		cfg:     cfg,
		store:   store,
		scanner: NewScanner(cfg, store, logger),
		logger:  logger,
	}, nil
}

// CancelScan 主动请求正在运行的后台扫描尽快安全中止。
func (s *Service) CancelScan() {
	if s != nil {
		s.scanner.Cancel()
	}
}

// Close 中止正在运行的后台扫描、等待锁释放后关闭数据库连接。
func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	s.scanner.CancelAndWait(5 * time.Second)
	return s.store.Close()
}

// TriggerBackgroundSync 启动一次非阻塞后台增量扫描。
func (s *Service) TriggerBackgroundSync() {
	ch, started := s.scanner.StartAsync()
	if started {
		go func() {
			<-ch
			s.mu.Lock()
			s.scanned = time.Now()
			s.mu.Unlock()
		}()
	}
}

func (s *Service) ensureFresh() {
	empty := s.store.IsEmpty()
	s.mu.Lock()
	stale := s.scanned.IsZero() || time.Since(s.scanned) > time.Duration(s.cfg.ScanIntervalSec)*time.Second
	s.mu.Unlock()

	if !empty && !stale {
		return
	}
	ch, started := s.scanner.StartAsync()
	if started {
		go func() {
			<-ch
			s.mu.Lock()
			s.scanned = time.Now()
			s.mu.Unlock()
		}()
	}
	if empty {
		wait := time.Duration(s.cfg.FirstScanWaitSec) * time.Second
		if wait <= 0 {
			wait = 25 * time.Second
		}
		select {
		case <-ch:
		case <-time.After(wait):
		}
	}
}

// Search 检索跨 Agent 历史会话、工具调用参数与记忆笔记。
func (s *Service) Search(opts SearchOptions) (*SearchResponse, error) {
	if strings.TrimSpace(opts.Query) == "" {
		return nil, errors.New("检索关键词 query 不能为空")
	}
	if opts.After != "" {
		if err := ValidDate(opts.After); err != nil {
			return nil, err
		}
	}
	if opts.Before != "" {
		if err := ValidDate(opts.Before); err != nil {
			return nil, err
		}
	}
	s.ensureFresh()

	docs, err := s.store.Search(opts)
	if err != nil {
		return nil, err
	}

	resp := &SearchResponse{Matches: []SearchHit{}}
	st := s.scanner.Status()
	if st.Indexing {
		if st.Total > 0 {
			resp.Note = fmt.Sprintf("索引仍在更新（%d/%d），结果可能不完整。", st.Processed, st.Total)
		} else {
			resp.Note = "索引仍在更新（正在扫描来源目录），结果可能不完整。"
		}
	} else if st.Errors > 0 {
		resp.Note = "部分来源待重试，结果可能不完整。"
	}

	for _, item := range docs {
		date := item.Time
		if len(date) > 10 {
			date = date[:10]
		}
		hit := SearchHit{
			ID:      item.ID,
			Agent:   item.Agent,
			Kind:    item.Kind,
			Date:    date,
			Title:   Brief(item.Title, 80),
			Excerpt: Excerpt(item.Body, opts.Query, 240),
			Project: item.Project,
			Tool:    item.ToolName,
		}
		resp.Matches = append(resp.Matches, hit)
		if raw, err := json.Marshal(resp); err == nil && utf8.RuneCount(raw) > searchBudgetRunes && len(resp.Matches) > 1 {
			resp.Matches = resp.Matches[:len(resp.Matches)-1]
			break
		}
	}
	s.logger.Info("mem.search.ok", "完成跨 Agent 历史检索", map[string]any{
		"query": opts.Query,
		"agent": opts.Agent,
		"kind":  opts.Kind,
		"hits":  len(resp.Matches),
	})
	return resp, nil
}

// Read 按文档 ID 读取正文与可选上下文摘录。
func (s *Service) Read(opts ReadOptions) (*ReadResult, error) {
	s.ensureFresh()
	return s.store.ReadPage(opts)
}

// Status 查看索引库与扫描进度状态。
func (s *Service) Status() (*ServiceStatus, error) {
	st, err := s.store.Status()
	if err != nil {
		return nil, err
	}
	return &ServiceStatus{
		Database:  st.Database,
		Documents: st.Documents,
		Sources:   st.Sources,
		Pending:   st.Pending,
		Scan:      s.scanner.Status(),
		Roots:     s.cfg.Roots,
	}, nil
}

// SyncNow 立即同步扫描所有来源；rebuild 为 true 时先中止旧扫描并原子清空重建。
func (s *Service) SyncNow(rebuild bool) (*ServiceStatus, error) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	s.logger.Info("mem.sync.start", "执行手动索引同步", map[string]any{"rebuild": rebuild})
	var err error
	if rebuild {
		err = s.scanner.SyncRebuild()
	} else {
		err = s.scanner.Sync()
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.scanned = time.Now()
	s.mu.Unlock()
	return s.Status()
}

// IsIndexing 返回当前是否正有后台扫描任务运行。
func (s *Service) IsIndexing() bool {
	return s.scanner.Status().Indexing
}
