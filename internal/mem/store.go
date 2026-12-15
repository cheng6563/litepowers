package mem

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/cheng6563/litepowers/internal/logx"
	_ "modernc.org/sqlite"
)

const schemaVersion = 1

const schemaSQL = `
CREATE TABLE IF NOT EXISTS sources(
  path TEXT PRIMARY KEY,
  agent TEXT,
  kind TEXT,
  size INTEGER,
  mtime REAL,
  status TEXT,
  error TEXT,
  parser_version INTEGER DEFAULT 0
);
CREATE TABLE IF NOT EXISTS docs(
  rowid INTEGER PRIMARY KEY,
  id TEXT UNIQUE NOT NULL,
  unit TEXT,
  agent TEXT NOT NULL,
  source TEXT NOT NULL,
  kind TEXT NOT NULL,
  project TEXT,
  session TEXT,
  start_entry TEXT,
  end_entry TEXT,
  parent_entry TEXT,
  group_id TEXT,
  time TEXT,
  line_start INTEGER,
  line_end INTEGER,
  title TEXT,
  body TEXT,
  content_hash TEXT,
  tool_name TEXT DEFAULT '',
  tool_call_id TEXT DEFAULT '',
  argument TEXT DEFAULT '',
  part INTEGER DEFAULT 0,
  body_offset INTEGER DEFAULT 0
);
CREATE INDEX IF NOT EXISTS docs_source ON docs(source);
CREATE INDEX IF NOT EXISTS docs_unit ON docs(unit);
CREATE INDEX IF NOT EXISTS docs_session ON docs(session);
CREATE VIRTUAL TABLE IF NOT EXISTS search USING fts5(title, body, tokenize="unicode61 tokenchars '-_./:@'");
`

// SourceRow 记录单个已扫描源文件的元数据状态。
type SourceRow struct {
	Path          string
	Agent         string
	Kind          string
	Size          int64
	Mtime         float64
	Status        string
	Error         string
	ParserVersion int
}

// SearchOptions 定义历史检索过滤条件。
type SearchOptions struct {
	Query   string `json:"query"`             // 检索关键词或短语
	Limit   int    `json:"limit,omitempty"`   // 返回条数上限（1-20）
	Agent   string `json:"agent,omitempty"`   // 按 Agent 过滤
	Kind    string `json:"kind,omitempty"`    // all / memory / session / tool
	Tool    string `json:"tool,omitempty"`    // 按历史工具名精确过滤
	Project string `json:"project,omitempty"` // 按项目路径精确过滤
	Session string `json:"session,omitempty"` // 按会话 ID 过滤
	After   string `json:"after,omitempty"`   // 最早日期 YYYY-MM-DD
	Before  string `json:"before,omitempty"`  // 最晚日期 YYYY-MM-DD
}

// ReadOptions 定义正文读取与定位参数。
type ReadOptions struct {
	ID       string `json:"id"`                 // 文档 ID
	Query    string `json:"query,omitempty"`    // 在正文内定位关键词
	Offset   *int   `json:"offset,omitempty"`   // 起始字符偏移
	Around   int    `json:"around,omitempty"`   // 同会话前后相邻条数（0-5）
	MaxChars int    `json:"maxChars,omitempty"` // 单页字符上限（1-12000）
	FoldCode *bool  `json:"foldCode,omitempty"` // 是否折叠超长代码块，默认 true
}

// SearchHit 表示单条检索命中结果。
type SearchHit struct {
	ID      string `json:"id"`
	Agent   string `json:"agent"`
	Kind    string `json:"kind"`
	Date    string `json:"date"`
	Title   string `json:"title"`
	Excerpt string `json:"excerpt"`
	Project string `json:"project,omitempty"`
	Tool    string `json:"tool,omitempty"`
}

// ContextItem 表示同会话相邻片段摘录。
type ContextItem struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Date    string `json:"date"`
	Excerpt string `json:"excerpt"`
}

// ReadContext 表示前后相邻会话上下文。
type ReadContext struct {
	Before []ContextItem `json:"before"`
	After  []ContextItem `json:"after"`
}

// ReadResult 表示正文读取返回结构。
type ReadResult struct {
	ID         string       `json:"id"`
	Agent      string       `json:"agent"`
	Kind       string       `json:"kind"`
	Date       string       `json:"date"`
	Project    string       `json:"project"`
	Session    string       `json:"session"`
	Title      string       `json:"title"`
	Offset     int          `json:"offset"`
	Text       string       `json:"text"`
	NextOffset *int         `json:"nextOffset,omitempty"`
	Tool       string       `json:"tool,omitempty"`
	Argument   string       `json:"argument,omitempty"`
	Folded     bool         `json:"folded,omitempty"`
	Context    *ReadContext `json:"context,omitempty"`
}

// CountRow 表示按维度聚合的文档/来源计数。
type CountRow struct {
	Agent  string `json:"agent"`
	Kind   string `json:"kind,omitempty"`
	Status string `json:"status,omitempty"`
	Count  int    `json:"count"`
}

// PendingRow 表示待重试来源的错误摘要。
type PendingRow struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// IndexStatus 表示 SQLite 索引库统计信息。
type IndexStatus struct {
	Database  string       `json:"database"`
	Documents []CountRow   `json:"documents"`
	Sources   []CountRow   `json:"sources"`
	Pending   []PendingRow `json:"pending"`
}

// Store 封装基于纯 Go SQLite + FTS5 的本地记忆索引库。
type Store struct {
	db      *sql.DB
	path    string
	logger  *logx.Logger
	writeMu sync.Mutex
}

// sqliteURI 安全编码 SQLite 文件路径，避免路径中的 %/?/# 破坏 URI 参数解析。
func sqliteURI(filePath, rawQuery string) string {
	slashed := filepath.ToSlash(filePath)
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(slashed)
	if rawQuery == "" {
		return "file:" + escaped
	}
	return "file:" + escaped + "?" + rawQuery
}

// OpenStore 打开或初始化指定缓存目录下的 SQLite 索引库。
func OpenStore(cacheDir string, logger *logx.Logger) (*Store, error) {
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建缓存目录失败：%w", err)
	}
	dbPath := filepath.ToSlash(filepath.Join(cacheDir, "index.sqlite"))
	dsn := sqliteURI(dbPath, "_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开 SQLite 失败：%w", err)
	}
	// WAL 模式下允许多连接并发读，写操作通过 writeMu + BEGIN IMMEDIATE 串行化。
	db.SetMaxOpenConns(4)

	s := &Store{db: db, path: dbPath, logger: logger}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// withWriteTx 在独立连接上以 BEGIN IMMEDIATE 串行执行写事务，避免 WAL 读升级死锁与阻塞并发读。
func (s *Store) withWriteTx(fn func(*sql.Conn) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	if err := fn(conn); err != nil {
		_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		return err
	}
	_, err = conn.ExecContext(context.Background(), "COMMIT")
	return err
}

func (s *Store) initSchema() error {
	return s.withWriteTx(func(conn *sql.Conn) error {
		ctx := context.Background()
		var ver int
		if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil {
			return err
		}
		if ver != schemaVersion {
			if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS search; DROP TABLE IF EXISTS docs; DROP TABLE IF EXISTS sources;"); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, schemaSQL); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
				return err
			}
			s.logger.Info("mem.schema.created", "已初始化 SQLite FTS5 记忆索引表结构", map[string]any{"version": schemaVersion, "db": s.path})
			return nil
		}
		_, err := conn.ExecContext(ctx, schemaSQL)
		return err
	})
}

// Close 关闭 SQLite 数据库连接。
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// IsEmpty 判断文档表是否尚无任何记录。
func (s *Store) IsEmpty() bool {
	var one int
	err := s.db.QueryRow("SELECT 1 FROM docs LIMIT 1").Scan(&one)
	return errors.Is(err, sql.ErrNoRows)
}

// Sources 返回全部已记录来源元数据。
func (s *Store) Sources() (map[string]SourceRow, error) {
	rows, err := s.db.Query("SELECT path, agent, kind, size, mtime, status, error, parser_version FROM sources")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SourceRow{}
	for rows.Next() {
		var r SourceRow
		if err := rows.Scan(&r.Path, &r.Agent, &r.Kind, &r.Size, &r.Mtime, &r.Status, &r.Error, &r.ParserVersion); err != nil {
			return nil, err
		}
		out[r.Path] = r
	}
	return out, rows.Err()
}

// Rebuild 清空索引库以便全量重建。
func (s *Store) Rebuild() error {
	if err := s.withWriteTx(func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), "DELETE FROM search; DELETE FROM docs; DELETE FROM sources;")
		return err
	}); err != nil {
		return err
	}
	s.logger.Info("mem.index.rebuild", "已清空索引库准备全量重建", map[string]any{"db": s.path})
	return nil
}

// MarkSource 记录解析忽略或失败待重试的来源状态。
func (s *Store) MarkSource(src SourceRow, errMsg, status string) error {
	return s.withWriteTx(func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			context.Background(),
			"INSERT OR REPLACE INTO sources(path,agent,kind,size,mtime,status,error,parser_version) VALUES(?,?,?,?,?,?,?,?)",
			src.Path, src.Agent, src.Kind, src.Size, src.Mtime, status, errMsg, 0,
		)
		return err
	})
}

// ReplaceSource 原子替换单个源文件的全部文档与 FTS5 索引记录。
func (s *Store) ReplaceSource(src SourceRow, docs []Document) error {
	// 在写事务外预先分词，尽量缩短数据库写锁占用时间。
	type tokenizedDoc struct {
		doc         Document
		titleTokens string
		bodyTokens  string
	}
	prepared := make([]tokenizedDoc, len(docs))
	for i, d := range docs {
		prepared[i] = tokenizedDoc{
			doc:         d,
			titleTokens: strings.Join(Tokenize(d.Title, false), " "),
			bodyTokens:  strings.Join(Tokenize(d.Body, false), " "),
		}
	}

	return s.withWriteTx(func(conn *sql.Conn) error {
		ctx := context.Background()
		if _, err := conn.ExecContext(ctx, "DELETE FROM search WHERE rowid IN (SELECT rowid FROM docs WHERE source=?)", src.Path); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "DELETE FROM docs WHERE source=?", src.Path); err != nil {
			return err
		}
		insertDoc, err := conn.PrepareContext(ctx, `INSERT OR REPLACE INTO docs(
			id,unit,agent,source,kind,project,session,start_entry,end_entry,parent_entry,
			group_id,time,line_start,line_end,title,body,content_hash,tool_name,tool_call_id,argument,part,body_offset
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer insertDoc.Close()
		insertFTS, err := conn.PrepareContext(ctx, "INSERT INTO search(rowid,title,body) VALUES(?,?,?)")
		if err != nil {
			return err
		}
		defer insertFTS.Close()

		for _, item := range prepared {
			d := item.doc
			groupID := d.GroupID
			if groupID == "" {
				groupID = d.ID
			}
			lineStart := d.LineStart
			if lineStart <= 0 {
				lineStart = 1
			}
			lineEnd := d.LineEnd
			if lineEnd <= 0 {
				lineEnd = 1
			}
			res, err := insertDoc.ExecContext(
				ctx,
				d.ID, d.Unit, d.Agent, src.Path, d.Kind, d.Project, d.Session,
				d.StartEntry, d.EndEntry, d.ParentEntry, groupID, d.Time,
				lineStart, lineEnd, d.Title, d.Body, d.ContentHash,
				d.ToolName, d.ToolCallID, d.Argument, d.Part, d.BodyOffset,
			)
			if err != nil {
				return err
			}
			rowID, err := res.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := insertFTS.ExecContext(ctx, rowID, item.titleTokens, item.bodyTokens); err != nil {
				return err
			}
		}
		_, err = conn.ExecContext(
			ctx,
			"INSERT OR REPLACE INTO sources(path,agent,kind,size,mtime,status,error,parser_version) VALUES(?,?,?,?,?,?,?,?)",
			src.Path, src.Agent, src.Kind, src.Size, src.Mtime, "ready", "", ParserVersion,
		)
		return err
	})
}

// RemoveSources 清理磁盘上已删除源文件的索引记录。
func (s *Store) RemoveSources(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	return s.withWriteTx(func(conn *sql.Conn) error {
		ctx := context.Background()
		for _, p := range paths {
			if _, err := conn.ExecContext(ctx, "DELETE FROM search WHERE rowid IN (SELECT rowid FROM docs WHERE source=?)", p); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, "DELETE FROM docs WHERE source=?", p); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, "DELETE FROM sources WHERE path=?", p); err != nil {
				return err
			}
		}
		return nil
	})
}

type scoredDoc struct {
	Document
	Rank  float64
	Score float64
}

// Search 执行 BM25 分词检索，并结合词覆盖率、记忆加权与会话去重排序。
func (s *Store) Search(opts SearchOptions) ([]Document, error) {
	words := Tokenize(opts.Query, true)
	if len(words) == 0 {
		return nil, nil
	}
	conditions := []string{"s.status='ready'"}
	args := []any{QueryExpression(words)}
	if opts.Agent != "" {
		conditions = append(conditions, "d.agent=?")
		args = append(args, opts.Agent)
	}
	if opts.Tool != "" {
		conditions = append(conditions, "d.tool_name=?")
		args = append(args, opts.Tool)
	}
	if opts.Project != "" {
		conditions = append(conditions, "d.project=?")
		args = append(args, opts.Project)
	}
	if opts.Session != "" {
		conditions = append(conditions, "d.session=?")
		args = append(args, opts.Session)
	}
	if opts.Kind != "" && opts.Kind != "all" {
		conditions = append(conditions, "d.kind=?")
		args = append(args, opts.Kind)
	}
	if opts.After != "" {
		conditions = append(conditions, "d.time >= ?")
		args = append(args, opts.After)
	}
	if opts.Before != "" {
		conditions = append(conditions, "d.time <= ?")
		args = append(args, opts.Before+"T23:59:59.999Z")
	}

	sqlStr := `SELECT d.id,d.unit,d.agent,d.source,d.kind,d.project,d.session,d.group_id,d.time,d.title,d.body,d.content_hash,d.tool_name,bm25(search, 2.0, 1.0) AS rank
FROM search
JOIN docs d ON d.rowid = search.rowid
JOIN sources s ON s.path = d.source
WHERE search MATCH ? AND ` + strings.Join(conditions, " AND ") + `
ORDER BY rank LIMIT 100`

	rows, err := s.db.Query(sqlStr, args...)
	if err != nil {
		return nil, fmt.Errorf("执行 FTS5 检索失败：%w", err)
	}
	defer rows.Close()

	var candidates []scoredDoc
	for rows.Next() {
		var item scoredDoc
		if err := rows.Scan(
			&item.ID, &item.Unit, &item.Agent, &item.Source, &item.Kind,
			&item.Project, &item.Session, &item.GroupID, &item.Time,
			&item.Title, &item.Body, &item.ContentHash, &item.ToolName, &item.Rank,
		); err != nil {
			return nil, err
		}
		indexed := make(map[string]struct{})
		for _, tok := range Tokenize(item.Title+" "+item.Body, false) {
			indexed[tok] = struct{}{}
		}
		hits := 0
		for _, w := range words {
			if _, ok := indexed[w]; ok {
				hits++
			}
		}
		coverage := float64(hits) / float64(len(words))
		boost := 1.0
		if item.Kind == "memory" {
			boost = 1.25
		}
		item.Score = -item.Rank * (0.5 + coverage) * boost
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Score > candidates[j].Score })

	limit := opts.Limit
	if limit <= 0 {
		limit = 8
	}
	if limit > 20 {
		limit = 20
	}
	groups := map[string]struct{}{}
	out := make([]Document, 0, limit)
	for _, c := range candidates {
		group := c.GroupID
		if c.Kind == "memory" {
			group = c.ContentHash
		}
		if _, exists := groups[group]; exists {
			continue
		}
		groups[group] = struct{}{}
		out = append(out, c.Document)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ReadPage 按 ID 读取文档完整正文，支持代码块折叠、关键词定位分页与同会话上下文摘录。
func (s *Store) ReadPage(opts ReadOptions) (*ReadResult, error) {
	if strings.TrimSpace(opts.ID) == "" {
		return nil, errors.New("文档 id 不能为空")
	}
	var (
		rowID      int64
		doc        Document
	)
	err := s.db.QueryRow(
		`SELECT d.rowid,d.id,d.unit,d.agent,d.source,d.kind,d.project,d.session,d.time,d.title,d.tool_name,d.argument,d.body_offset
FROM docs d JOIN sources s ON s.path = d.source
WHERE d.id = ? AND s.status = 'ready'`, opts.ID,
	).Scan(
		&rowID, &doc.ID, &doc.Unit, &doc.Agent, &doc.Source, &doc.Kind,
		&doc.Project, &doc.Session, &doc.Time, &doc.Title, &doc.ToolName, &doc.Argument, &doc.BodyOffset,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("来源不存在或尚未完成索引")
	}
	if err != nil {
		return nil, err
	}

	partRows, err := s.db.Query("SELECT body FROM docs WHERE source=? AND unit=? ORDER BY part, rowid", doc.Source, doc.Unit)
	if err != nil {
		return nil, err
	}
	var sb strings.Builder
	for partRows.Next() {
		var chunk string
		if err := partRows.Scan(&chunk); err != nil {
			partRows.Close()
			return nil, err
		}
		sb.WriteString(chunk)
	}
	partRows.Close()
	fullBody := sb.String()

	foldCode := true
	if opts.FoldCode != nil {
		foldCode = *opts.FoldCode
	}
	if foldCode {
		fullBody = FoldLongCode(fullBody, opts.Query, doc.Kind == "tool")
	}

	offset := 0
	if opts.Offset != nil {
		offset = *opts.Offset
	} else if !foldCode && strings.TrimSpace(opts.Query) == "" {
		offset = doc.BodyOffset
	}
	maxChars := opts.MaxChars
	if maxChars == 0 {
		maxChars = 4000
	}
	page, err := TextPage(fullBody, opts.Query, offset, maxChars)
	if err != nil {
		return nil, err
	}

	date := doc.Time
	if len(date) > 10 {
		date = date[:10]
	}
	res := &ReadResult{
		ID:         doc.ID,
		Agent:      doc.Agent,
		Kind:       doc.Kind,
		Date:       date,
		Project:    doc.Project,
		Session:    doc.Session,
		Title:      Brief(doc.Title, 100),
		Offset:     page.Offset,
		Text:       page.Text,
		NextOffset: page.NextOffset,
		Tool:       doc.ToolName,
		Argument:   doc.Argument,
		Folded:     foldCode,
	}

	if opts.Around > 0 {
		around := min(opts.Around, 5)
		before, err := s.neighborDocs(doc.Source, rowID, around, true)
		if err != nil {
			return nil, err
		}
		after, err := s.neighborDocs(doc.Source, rowID, around, false)
		if err != nil {
			return nil, err
		}
		res.Context = &ReadContext{Before: before, After: after}
	}
	s.logger.Info("mem.read.ok", "已读取历史文档正文", map[string]any{
		"id":         doc.ID,
		"agent":      doc.Agent,
		"kind":       doc.Kind,
		"offset":     page.Offset,
		"chars":      len([]rune(page.Text)),
		"nextOffset": page.NextOffset,
	})
	return res, nil
}

func (s *Store) neighborDocs(source string, rowID int64, limit int, before bool) ([]ContextItem, error) {
	op := ">"
	order := "ASC"
	if before {
		op = "<"
		order = "DESC"
	}
	rows, err := s.db.Query(
		fmt.Sprintf("SELECT id, kind, time, body FROM docs WHERE source=? AND part=0 AND kind='session' AND rowid %s ? ORDER BY rowid %s LIMIT ?", op, order),
		source, rowID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ContextItem
	for rows.Next() {
		var id, kind, ts, body string
		if err := rows.Scan(&id, &kind, &ts, &body); err != nil {
			return nil, err
		}
		date := ts
		if len(date) > 10 {
			date = date[:10]
		}
		out = append(out, ContextItem{
			ID:      id,
			Kind:    kind,
			Date:    date,
			Excerpt: Excerpt(body, "", 160),
		})
	}
	if before {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, rows.Err()
}

// Status 返回索引库中各 Agent 的文档、来源及待重试统计。
func (s *Store) Status() (*IndexStatus, error) {
	st := &IndexStatus{
		Database:  s.path,
		Documents: []CountRow{},
		Sources:   []CountRow{},
		Pending:   []PendingRow{},
	}
	docRows, err := s.db.Query("SELECT agent, kind, count(*) FROM docs GROUP BY agent, kind ORDER BY agent, kind")
	if err != nil {
		return nil, err
	}
	for docRows.Next() {
		var r CountRow
		if err := docRows.Scan(&r.Agent, &r.Kind, &r.Count); err != nil {
			docRows.Close()
			return nil, err
		}
		st.Documents = append(st.Documents, r)
	}
	docRows.Close()

	srcRows, err := s.db.Query("SELECT agent, status, count(*) FROM sources GROUP BY agent, status ORDER BY agent, status")
	if err != nil {
		return nil, err
	}
	for srcRows.Next() {
		var r CountRow
		if err := srcRows.Scan(&r.Agent, &r.Status, &r.Count); err != nil {
			srcRows.Close()
			return nil, err
		}
		st.Sources = append(st.Sources, r)
	}
	srcRows.Close()

	pendRows, err := s.db.Query("SELECT path, error FROM sources WHERE status='pending' LIMIT 5")
	if err != nil {
		return nil, err
	}
	for pendRows.Next() {
		var r PendingRow
		if err := pendRows.Scan(&r.Path, &r.Error); err != nil {
			pendRows.Close()
			return nil, err
		}
		st.Pending = append(st.Pending, r)
	}
	pendRows.Close()
	return st, nil
}
