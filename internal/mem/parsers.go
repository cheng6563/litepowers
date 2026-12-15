package mem

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

// ParserVersion 标识会话解析器版本，结构变化时递增以触发增量重扫。
const ParserVersion = 1

// ErrNotSession 表示目标文件不是合法或需索引的会话文件，扫描器会将其标记为 ignored。
var ErrNotSession = errors.New("not a session file")

// ToolCall 表示一条助手工具调用记录。
type ToolCall struct {
	ID        string
	Name      string
	Arguments any
}

// Event 表示解析后的单条会话事件。
type Event struct {
	ID          string
	Role        string // user / assistant / error
	Text        string
	Time        string
	Line        int
	UserID      string
	ToolName    string
	ToolCallID  string
	ParentEntry string
	Calls       []ToolCall
}

// ParsedSession 表示解析后的完整会话。
type ParsedSession struct {
	Session string
	Project string
	Events  []Event
}

// Document 表示写入 SQLite docs 表的一条文档分片。
type Document struct {
	ID          string
	Unit        string
	Agent       string
	Source      string
	Kind        string // session / tool / memory
	Project     string
	Session     string
	StartEntry  string
	EndEntry    string
	ParentEntry string
	GroupID     string
	Time        string
	LineStart   int
	LineEnd     int
	Title       string
	Body        string
	ContentHash string
	ToolName    string
	ToolCallID  string
	Argument    string
	Part        int
	BodyOffset  int
}

type jsonLine struct {
	Number int
	Entry  map[string]any
}

func readJSONLines(r io.Reader) []jsonLine {
	var out []jsonLine
	br := bufio.NewReaderSize(r, 256*1024)
	lineNum := 0
	for {
		raw, err := br.ReadString('\n')
		if len(raw) > 0 {
			lineNum++
			trimmed := strings.TrimSpace(strings.TrimPrefix(raw, "\uFEFF"))
			if trimmed != "" {
				var entry map[string]any
				if json.Unmarshal([]byte(trimmed), &entry) == nil && entry != nil {
					out = append(out, jsonLine{Number: lineNum, Entry: entry})
				}
			}
		}
		if err != nil {
			break
		}
	}
	return out
}

func readJSONLFile(path string) ([]jsonLine, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readJSONLines(f), nil
}

func parseArgs(value any) any {
	s, ok := value.(string)
	if !ok {
		return value
	}
	var parsed any
	if json.Unmarshal([]byte(s), &parsed) == nil {
		return parsed
	}
	return s
}

func asString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	v, _ := m[key].(map[string]any)
	return v
}

func asSlice(m map[string]any, key string) []any {
	if m == nil {
		return nil
	}
	v, _ := m[key].([]any)
	return v
}

func asBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}

func asInt(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		if v == float64(int(v)) {
			return int(v), true
		}
	case int:
		return v, true
	}
	return 0, false
}

func msToISO(v any) string {
	f, ok := v.(float64)
	if !ok || f <= 0 {
		return ""
	}
	return time.UnixMilli(int64(f)).UTC().Format(time.RFC3339Nano)
}

func parsePi(path string) (*ParsedSession, error) {
	lines, err := readJSONLFile(path)
	if err != nil {
		return nil, err
	}
	out := &ParsedSession{}
	parents := map[string]string{}
	nearest := map[string]string{}
	for _, item := range lines {
		e := item.Entry
		typ := asString(e, "type")
		if typ == "session" {
			out.Session = asString(e, "id")
			if out.Session == "" {
				out.Session = HashText(path)
			}
			out.Project = asString(e, "cwd")
			continue
		}
		if out.Session == "" {
			return nil, fmt.Errorf("%w: 非 Pi 会话 JSONL: %s", ErrNotSession, path)
		}
		id := asString(e, "id")
		if id == "" {
			continue
		}
		parentID := asString(e, "parentId")
		parents[id] = parents[parentID]
		parentEntry := nearest[parentID]
		nearest[id] = parentEntry
		msg := asMap(e, "message")
		if typ != "message" || msg == nil {
			continue
		}
		role := asString(msg, "role")
		if role == "user" {
			parents[id] = id
		}
		if role != "user" && role != "assistant" && role != "toolResult" {
			continue
		}
		if role == "toolResult" && !asBool(msg, "isError") {
			continue
		}
		stopReason := asString(msg, "stopReason")
		text := ""
		if !(role == "assistant" && (stopReason == "error" || stopReason == "aborted" || stopReason == "length")) {
			text = strings.TrimSpace(PlainContent(msg["content"]))
		}
		var calls []ToolCall
		if role == "assistant" {
			for _, raw := range asSlice(msg, "content") {
				cm, ok := raw.(map[string]any)
				if !ok || asString(cm, "type") != "toolCall" || asString(cm, "name") == "" {
					continue
				}
				calls = append(calls, ToolCall{
					ID:        asString(cm, "id"),
					Name:      asString(cm, "name"),
					Arguments: cm["arguments"],
				})
			}
		}
		ts := asString(e, "timestamp")
		if ts == "" {
			ts = msToISO(msg["timestamp"])
		}
		userID := parents[id]
		if userID == "" {
			userID = id
		}
		evRole := role
		if role == "toolResult" {
			evRole = "error"
		}
		out.Events = append(out.Events, Event{
			ID:          id,
			Role:        evRole,
			Text:        text,
			Time:        ts,
			Line:        item.Number,
			UserID:      userID,
			ParentEntry: parentEntry,
			ToolName:    asString(msg, "toolName"),
			ToolCallID:  asString(msg, "toolCallId"),
			Calls:       calls,
		})
		if text != "" || len(calls) > 0 {
			nearest[id] = id
		}
	}
	if out.Session == "" {
		return nil, fmt.Errorf("%w: 会话缺少 session header: %s", ErrNotSession, path)
	}
	return out, nil
}

func parseCodex(path string) (*ParsedSession, error) {
	lines, err := readJSONLFile(path)
	if err != nil {
		return nil, err
	}
	out := &ParsedSession{}
	var items, legacy, callEvents []Event
	for _, item := range lines {
		e := item.Entry
		typ := asString(e, "type")
		payload := asMap(e, "payload")
		ts := asString(e, "timestamp")
		switch typ {
		case "session_meta":
			if out.Session == "" {
				out.Session = asString(payload, "session_id")
				if out.Session == "" {
					out.Session = asString(payload, "id")
				}
			}
			if out.Project == "" {
				out.Project = asString(payload, "cwd")
			}
		case "event_msg":
			pt := asString(payload, "type")
			if pt == "item_completed" {
				if it := asMap(payload, "item"); it != nil {
					role := ""
					switch asString(it, "type") {
					case "UserMessage":
						role = "user"
					case "AgentMessage":
						role = "assistant"
					}
					if role != "" {
						id := asString(it, "id")
						if id == "" {
							id = fmt.Sprintf("l%d", item.Number)
						}
						items = append(items, Event{
							ID:   id,
							Role: role,
							Text: strings.TrimSpace(PlainContent(it["content"])),
							Line: item.Number,
							Time: ts,
						})
					}
				}
			} else if pt == "user_message" || pt == "agent_message" {
				raw := payload["message"]
				if raw == nil {
					raw = payload["text"]
				}
				if raw == nil {
					continue
				}
				text := strings.TrimSpace(fmt.Sprint(raw))
				if text == "" {
					continue
				}
				role := "user"
				if pt == "agent_message" {
					role = "assistant"
				}
				legacy = append(legacy, Event{
					ID:   fmt.Sprintf("l%d", item.Number),
					Role: role,
					Text: text,
					Line: item.Number,
					Time: ts,
				})
			}
		case "response_item":
			pt := asString(payload, "type")
			name := asString(payload, "name")
			if (pt == "function_call" || pt == "custom_tool_call") && name != "" {
				cid := asString(payload, "call_id")
				if cid == "" {
					cid = asString(payload, "id")
				}
				rawArgs := payload["arguments"]
				if rawArgs == nil {
					rawArgs = payload["input"]
				}
				callEvents = append(callEvents, Event{
					ID:   fmt.Sprintf("c%d", item.Number),
					Role: "assistant",
					Line: item.Number,
					Time: ts,
					Calls: []ToolCall{{
						ID:        cid,
						Name:      name,
						Arguments: parseArgs(rawArgs),
					}},
				})
			}
		}
	}
	if out.Session == "" && len(items) == 0 && len(legacy) == 0 && len(callEvents) == 0 {
		return nil, fmt.Errorf("%w: 非 Codex 会话 JSONL: %s", ErrNotSession, path)
	}
	if out.Session == "" {
		out.Session = HashText(path)
	}
	msgs := items
	if len(msgs) == 0 {
		msgs = legacy
	}
	events := append(append([]Event{}, msgs...), callEvents...)
	sort.SliceStable(events, func(i, j int) bool { return events[i].Line < events[j].Line })
	out.Events = events
	return out, nil
}

var reClaudeNoise = regexp.MustCompile(`<(?:command-name|command-message|local-command-caveat|local-command-stdout|system-reminder)>`)

func parseClaude(path string) (*ParsedSession, error) {
	if strings.Contains(filepath.ToSlash(path), "/subagents/") {
		return nil, fmt.Errorf("%w: Claude 子代理转录，忽略: %s", ErrNotSession, path)
	}
	lines, err := readJSONLFile(path)
	if err != nil {
		return nil, err
	}
	out := &ParsedSession{}
	for _, item := range lines {
		e := item.Entry
		typ := asString(e, "type")
		if typ != "user" && typ != "assistant" {
			continue
		}
		if asBool(e, "isSidechain") || asBool(e, "isMeta") {
			continue
		}
		msg := asMap(e, "message")
		if msg == nil {
			continue
		}
		if out.Session == "" {
			out.Session = asString(e, "sessionId")
		}
		if out.Project == "" {
			out.Project = asString(e, "cwd")
		}
		id := asString(e, "uuid")
		if id == "" {
			id = fmt.Sprintf("l%d", item.Number)
		}
		ts := asString(e, "timestamp")
		content := msg["content"]
		if typ == "user" {
			if s, ok := content.(string); ok {
				if !reClaudeNoise.MatchString(s) {
					out.Events = append(out.Events, Event{ID: id, Role: "user", Text: strings.TrimSpace(s), Line: item.Number, Time: ts})
				}
				continue
			}
			blocks, _ := content.([]any)
			text := strings.TrimSpace(PlainContent(blocks))
			if text != "" && !reClaudeNoise.MatchString(text) {
				out.Events = append(out.Events, Event{ID: id, Role: "user", Text: text, Line: item.Number, Time: ts})
			}
			var errTexts []string
			for _, raw := range blocks {
				bm, ok := raw.(map[string]any)
				if !ok || asString(bm, "type") != "tool_result" || !asBool(bm, "is_error") {
					continue
				}
				t := PlainContent(bm["content"])
				if t == "" {
					t, _ = bm["content"].(string)
				}
				if strings.TrimSpace(t) != "" {
					errTexts = append(errTexts, t)
				}
			}
			if len(errTexts) > 0 {
				out.Events = append(out.Events, Event{
					ID:   id + ":error",
					Role: "error",
					Text: strings.TrimSpace(strings.Join(errTexts, "\n")),
					Line: item.Number,
					Time: ts,
				})
			}
		} else {
			blocks, _ := content.([]any)
			text := strings.TrimSpace(PlainContent(blocks))
			var calls []ToolCall
			for _, raw := range blocks {
				bm, ok := raw.(map[string]any)
				if !ok || asString(bm, "type") != "tool_use" || asString(bm, "name") == "" {
					continue
				}
				calls = append(calls, ToolCall{
					ID:        asString(bm, "id"),
					Name:      asString(bm, "name"),
					Arguments: bm["input"],
				})
			}
			if text != "" || len(calls) > 0 {
				out.Events = append(out.Events, Event{ID: id, Role: "assistant", Text: text, Line: item.Number, Time: ts, Calls: calls})
			}
		}
	}
	if out.Session == "" {
		out.Session = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	return out, nil
}

var (
	reUserRequest = regexp.MustCompile(`(?s)<USER_REQUEST>\r?\n?(.*?)\r?\n?</USER_REQUEST>`)
	reMetaBlocks  = regexp.MustCompile(`(?s)<(?:ADDITIONAL_METADATA|USER_SETTINGS_CHANGE|SYSTEM_MESSAGE)>.*?</(?:ADDITIONAL_METADATA|USER_SETTINGS_CHANGE|SYSTEM_MESSAGE)>`)
	reAgySession  = regexp.MustCompile(`(?i)/brain/([^/]+)/\.system_generated/logs/transcript_full\.jsonl$`)
)

func extractUserRequest(raw string) string {
	if m := reUserRequest.FindStringSubmatch(raw); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(reMetaBlocks.ReplaceAllString(raw, ""))
}

func uriToProjectPath(rawURI string) string {
	if rawURI == "" {
		return ""
	}
	if !strings.HasPrefix(rawURI, "file://") {
		return rawURI
	}
	u, err := url.Parse(rawURI)
	if err != nil {
		return ""
	}
	p, err := url.PathUnescape(u.Path)
	if err != nil {
		return ""
	}
	if len(p) >= 4 && p[0] == '/' && ((p[1] >= 'a' && p[1] <= 'z') || (p[1] >= 'A' && p[1] <= 'Z')) && p[2] == ':' && p[3] == '/' {
		p = strings.ToUpper(p[1:2]) + p[2:]
	} else if u.Host != "" {
		p = "//" + u.Host + p
	}
	return filepath.ToSlash(p)
}

// AgyProjectCache 缓存单轮扫描中从 conversation_summaries.db 加载的会话项目路径映射。
type AgyProjectCache struct {
	loaded map[string]map[string]string
}

// NewAgyProjectCache 创建 Antigravity 会话项目路径缓存。
func NewAgyProjectCache() *AgyProjectCache {
	return &AgyProjectCache{loaded: map[string]map[string]string{}}
}

func (c *AgyProjectCache) lookup(dbPath, session string) string {
	if c == nil {
		return loadAntigravityProjectDirect(dbPath, session)
	}
	table, ok := c.loaded[dbPath]
	if !ok {
		table = loadAntigravityProjectTable(dbPath)
		c.loaded[dbPath] = table
	}
	return table[session]
}

func loadAntigravityProjectTable(dbPath string) map[string]string {
	out := map[string]string{}
	if _, err := os.Stat(dbPath); err != nil {
		return out
	}
	db, err := sql.Open("sqlite", sqliteURI(dbPath, "mode=ro&_pragma=busy_timeout(5000)"))
	if err != nil {
		return out
	}
	defer db.Close()
	rows, err := db.Query("SELECT conversation_id, workspace_uris FROM conversation_summaries WHERE workspace_uris IS NOT NULL AND workspace_uris != ''")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var cid, raw string
		if rows.Scan(&cid, &raw) != nil || cid == "" || raw == "" {
			continue
		}
		var uris []string
		if json.Unmarshal([]byte(raw), &uris) == nil && len(uris) > 0 {
			if proj := uriToProjectPath(uris[0]); proj != "" {
				out[cid] = proj
			}
		}
	}
	return out
}

func loadAntigravityProjectDirect(dbPath, session string) string {
	if _, err := os.Stat(dbPath); err != nil {
		return ""
	}
	db, err := sql.Open("sqlite", sqliteURI(dbPath, "mode=ro&_pragma=busy_timeout(5000)"))
	if err != nil {
		return ""
	}
	defer db.Close()
	var raw string
	if err := db.QueryRow("SELECT workspace_uris FROM conversation_summaries WHERE conversation_id = ?", session).Scan(&raw); err != nil || raw == "" {
		return ""
	}
	var uris []string
	if json.Unmarshal([]byte(raw), &uris) == nil && len(uris) > 0 {
		return uriToProjectPath(uris[0])
	}
	return ""
}

func antigravityProject(path, session string, cache *AgyProjectCache) string {
	normPath := filepath.ToSlash(path)
	idx := strings.LastIndex(normPath, "/brain/")
	if idx < 0 || session == "" {
		return ""
	}
	dbPath := normPath[:idx] + "/conversation_summaries.db"
	return cache.lookup(dbPath, session)
}

func parseAntigravity(path string, cache *AgyProjectCache) (*ParsedSession, error) {
	lines, err := readJSONLFile(path)
	if err != nil {
		return nil, err
	}
	normPath := filepath.ToSlash(path)
	session := HashText(path)
	if m := reAgySession.FindStringSubmatch(normPath); len(m) == 2 {
		session = m[1]
	}
	out := &ParsedSession{
		Session: session,
		Project: antigravityProject(path, session, cache),
	}
	validSteps := 0
	for _, item := range lines {
		e := item.Entry
		typ := asString(e, "type")
		stepIdx, hasStep := asInt(e, "step_index")
		if typ != "USER_INPUT" && typ != "PLANNER_RESPONSE" && typ != "GENERIC" && typ != "SYSTEM_MESSAGE" && !hasStep {
			continue
		}
		validSteps++
		stepID := fmt.Sprintf("l%d", item.Number)
		if hasStep {
			stepID = fmt.Sprintf("s%d", stepIdx)
		}
		ts := asString(e, "created_at")
		switch typ {
		case "USER_INPUT":
			text := extractUserRequest(asString(e, "content"))
			if text != "" {
				out.Events = append(out.Events, Event{ID: stepID, Role: "user", Text: text, Line: item.Number, Time: ts})
			}
		case "PLANNER_RESPONSE":
			text := strings.TrimSpace(asString(e, "content"))
			var calls []ToolCall
			for _, raw := range asSlice(e, "tool_calls") {
				cm, ok := raw.(map[string]any)
				if !ok || asString(cm, "name") == "" {
					continue
				}
				calls = append(calls, ToolCall{
					Name:      asString(cm, "name"),
					Arguments: parseArgs(cm["args"]),
				})
			}
			if text != "" || len(calls) > 0 {
				out.Events = append(out.Events, Event{ID: stepID, Role: "assistant", Text: text, Line: item.Number, Time: ts, Calls: calls})
			}
		case "GENERIC":
			status := asString(e, "status")
			errVal := asString(e, "error")
			if status == "ERROR" || status == "INVALID" || errVal != "" {
				text := strings.TrimSpace(errVal)
				if text == "" {
					text = strings.TrimSpace(asString(e, "content"))
				}
				if text != "" {
					out.Events = append(out.Events, Event{ID: stepID, Role: "error", Text: text, Line: item.Number, Time: ts})
				}
			}
		}
	}
	if validSteps == 0 {
		return nil, fmt.Errorf("%w: 非 Antigravity 会话 JSONL: %s", ErrNotSession, path)
	}
	return out, nil
}

const zstdMagic uint32 = 0xfd2fb528

func isSkippableZstdFrame(magic uint32) bool {
	return (magic & 0xfffffff0) == 0x184d2a50
}

func zstdFrameLength(buf []byte, at int) (int, error) {
	rem := len(buf) - at
	if rem < 4 {
		magicBytes := []byte{0x28, 0xb5, 0x2f, 0xfd}
		if bytes.Equal(buf[at:], magicBytes[:rem]) {
			return -1, nil
		}
		return 0, fmt.Errorf("DSH 会话 zstd 帧头无效（偏移 %d）", at)
	}
	magic := binary.LittleEndian.Uint32(buf[at : at+4])
	if isSkippableZstdFrame(magic) {
		if rem < 8 {
			return -1, nil
		}
		size := uint64(8) + uint64(binary.LittleEndian.Uint32(buf[at+4:at+8]))
		if uint64(at)+size <= uint64(len(buf)) {
			return int(size), nil
		}
		return -1, nil
	}
	if magic != zstdMagic {
		return 0, fmt.Errorf("DSH 会话 zstd 帧头无效（偏移 %d）", at)
	}
	if rem < 6 {
		return -1, nil
	}
	fhd := buf[at+4]
	if (fhd & 0x08) != 0 {
		return 0, fmt.Errorf("DSH 会话 zstd 帧头保留位非法（偏移 %d）", at)
	}
	single := (fhd >> 5) & 1
	checksum := (fhd >> 2) & 1
	dictSizes := [4]int{0, 1, 2, 4}
	fcsSizes := [4]int{int(single), 2, 4, 8}
	pos := at + 5
	if single == 0 {
		pos++
	}
	pos += dictSizes[fhd&3] + fcsSizes[fhd>>6]
	for {
		if pos+3 > len(buf) {
			return -1, nil
		}
		header := uint32(buf[pos]) | uint32(buf[pos+1])<<8 | uint32(buf[pos+2])<<16
		blockType := (header >> 1) & 3
		if blockType == 3 {
			return 0, fmt.Errorf("DSH 会话 zstd 块类型保留非法（偏移 %d）", pos)
		}
		blockSize := int(header >> 3)
		if blockType == 1 {
			pos += 3 + 1
		} else {
			pos += 3 + blockSize
		}
		if pos > len(buf) {
			return -1, nil
		}
		if header&1 == 1 {
			break
		}
	}
	if checksum == 1 {
		pos += 4
	}
	if pos > len(buf) {
		return -1, nil
	}
	return pos - at, nil
}

// decodeZstdFrames 按 RFC 8878 逐帧解压 DSH 追加写入的多帧 zstd，安全忽略末尾未写完帧。
func decodeZstdFrames(buf []byte) ([]byte, error) {
	data, _, err := decodeZstdFramesWithInfo(buf)
	return data, err
}

// decodeZstdFramesWithInfo 逐帧解压多帧 zstd，并返回第 1-based 未写完帧号（0 表示全部完整）。
func decodeZstdFramesWithInfo(buf []byte) ([]byte, int, error) {
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, 0, err
	}
	defer dec.Close()
	var out bytes.Buffer
	frames := 0
	for at := 0; at < len(buf); {
		size, err := zstdFrameLength(buf, at)
		if err != nil {
			return nil, 0, fmt.Errorf("Invalid zstd frame %d: %w", frames+1, err)
		}
		if size < 0 {
			return out.Bytes(), frames + 1, nil
		}
		magic := binary.LittleEndian.Uint32(buf[at : at+4])
		if !isSkippableZstdFrame(magic) {
			chunk, err := dec.DecodeAll(buf[at:at+size], nil)
			if err != nil {
				return nil, 0, fmt.Errorf("Invalid zstd frame %d: %w", frames+1, err)
			}
			out.Write(chunk)
		}
		frames++
		at += size
	}
	return out.Bytes(), 0, nil
}

func dshText(blocks any) string {
	arr, ok := blocks.([]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, raw := range arr {
		m, ok := raw.(map[string]any)
		if !ok || asString(m, "type") != "text" {
			continue
		}
		if txt := asString(m, "text"); txt != "" {
			parts = append(parts, txt)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func parseDsh(path string) (*ParsedSession, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	data := raw
	if strings.HasSuffix(strings.ToLower(path), ".zstd") {
		data, err = decodeZstdFrames(raw)
		if err != nil {
			return nil, err
		}
	}
	lines := readJSONLines(bytes.NewReader(data))
	out := &ParsedSession{}
	toolNames := map[string]string{}
	hasHeader := false
	for _, item := range lines {
		e := item.Entry
		if !hasHeader {
			_, hasDepth := e["delegationDepth"]
			_, hasPreset := e["agentPreset"]
			if asString(e, "type") != "session" || (!hasDepth && !hasPreset) {
				return nil, fmt.Errorf("%w: 非 DSH 会话: %s", ErrNotSession, path)
			}
			if depth, ok := asInt(e, "delegationDepth"); ok && depth > 0 {
				return nil, fmt.Errorf("%w: DSH 子代理会话，忽略: %s", ErrNotSession, path)
			}
			hasHeader = true
			out.Session = asString(e, "id")
			if out.Session == "" {
				out.Session = HashText(path)
			}
			out.Project = asString(e, "cwd")
			continue
		}
		d := asMap(e, "data")
		seq, ok := asInt(e, "seq")
		if !ok {
			seq = item.Number
		}
		id := fmt.Sprintf("s%d", seq)
		ts := msToISO(e["time"])
		switch asString(e, "type") {
		case "user/message":
			if asString(asMap(d, "source"), "kind") != "user" {
				continue
			}
			if text := dshText(d["content"]); text != "" {
				out.Events = append(out.Events, Event{ID: id, Role: "user", Text: text, Line: item.Number, Time: ts})
			}
		case "assistant/message":
			content := asMap(d, "message")["content"]
			text := dshText(content)
			var calls []ToolCall
			if arr, ok := content.([]any); ok {
				for _, rawBlock := range arr {
					bm, ok := rawBlock.(map[string]any)
					if !ok || asString(bm, "type") != "tool-call" || asString(bm, "name") == "" {
						continue
					}
					c := ToolCall{
						ID:        asString(bm, "id"),
						Name:      asString(bm, "name"),
						Arguments: parseArgs(bm["arguments"]),
					}
					calls = append(calls, c)
					if c.ID != "" {
						toolNames[c.ID] = c.Name
					}
				}
			}
			if text != "" || len(calls) > 0 {
				out.Events = append(out.Events, Event{ID: id, Role: "assistant", Text: text, Line: item.Number, Time: ts, Calls: calls})
			}
		case "tool/call":
			cid := asString(d, "callId")
			name := asString(d, "name")
			if cid != "" && name != "" {
				toolNames[cid] = name
			}
		case "tool/result":
			msg := asMap(d, "message")
			errObj := asMap(d, "error")
			if !asBool(msg, "isError") && errObj == nil {
				continue
			}
			cid := asString(msg, "toolCallId")
			text := dshText(msg["content"])
			if text == "" && errObj != nil {
				text = strings.TrimSpace(asString(errObj, "message"))
				if text == "" {
					text = strings.TrimSpace(asString(errObj, "code"))
				}
			}
			if text != "" {
				out.Events = append(out.Events, Event{
					ID:         id,
					Role:       "error",
					Text:       text,
					Line:       item.Number,
					Time:       ts,
					ToolName:   toolNames[cid],
					ToolCallID: cid,
				})
			}
		}
	}
	if !hasHeader {
		return nil, fmt.Errorf("%w: DSH 会话缺少 session header: %s", ErrNotSession, path)
	}
	return out, nil
}

// BuildDocs 将解析后的会话事件归组为可检索的对话与工具文档分片。
func BuildDocs(agent, path string, parsed *ParsedSession, fallbackTime string) []Document {
	tag := HashText(path)[:8]
	used := map[string]struct{}{}
	unique := func(id string) string {
		val := id
		for n := 1; ; n++ {
			if _, ok := used[val]; !ok {
				used[val] = struct{}{}
				return val
			}
			val = fmt.Sprintf("%s~%d", id, n)
		}
	}
	type turnInfo struct {
		ID   string
		Text string
		Line int
	}
	var current turnInfo
	users := map[string]turnInfo{}
	var docs []Document
	for _, ev := range parsed.Events {
		if ev.Role == "user" {
			current = turnInfo{ID: ev.ID, Text: ev.Text, Line: ev.Line}
			users[ev.ID] = current
		}
		turn := current
		if ev.UserID != "" {
			if u, ok := users[ev.UserID]; ok {
				turn = u
			}
		}
		turnID := ev.UserID
		if turnID == "" {
			turnID = current.ID
		}
		if turnID == "" {
			turnID = ev.ID
		}
		evTime := ev.Time
		if evTime == "" {
			evTime = fallbackTime
		}
		lineStart := turn.Line
		if lineStart == 0 {
			lineStart = ev.Line
		}
		if ev.Text != "" {
			label := "用户"
			switch ev.Role {
			case "assistant":
				label = "助手"
			case "error":
				label = strings.TrimSpace("工具错误 " + ev.ToolName)
			}
			prefix := ""
			if ev.Role != "user" && turn.Text != "" {
				prefix = fmt.Sprintf("[用户问题]\n%s\n\n", Clip(turn.Text, 1600))
			}
			unit := unique(fmt.Sprintf("%s:%s:%s:%s", agent, tag, parsed.Session, ev.ID))
			titleSrc := turn.Text
			if titleSrc == "" {
				titleSrc = ev.Text
			}
			title := Clip(titleSrc, 100)
			for part, body := range Chunks(fmt.Sprintf("%s[%s]\n%s", prefix, label, ev.Text), 6000) {
				docs = append(docs, Document{
					ID:          fmt.Sprintf("%s:%d", unit, part),
					Unit:        unit,
					Agent:       agent,
					Source:      path,
					Kind:        "session",
					Project:     parsed.Project,
					Session:     parsed.Session,
					StartEntry:  turnID,
					EndEntry:    ev.ID,
					ParentEntry: ev.ParentEntry,
					GroupID:     fmt.Sprintf("%s:%s", parsed.Session, turnID),
					Time:        evTime,
					LineStart:   lineStart,
					LineEnd:     ev.Line,
					Title:       title,
					Body:        body,
					ContentHash: HashText(body),
					ToolName:    ev.ToolName,
					ToolCallID:  ev.ToolCallID,
					Part:        part,
					BodyOffset:  part * 6000,
				})
			}
		}
		for callIdx, call := range ev.Calls {
			for fieldIdx, field := range ArgumentFields(call.Arguments) {
				unit := unique(fmt.Sprintf("%s:%s:%s:%s:t%d.%d", agent, tag, parsed.Session, ev.ID, callIdx, fieldIdx))
				title := Clip(fmt.Sprintf("%s %s — %s", call.Name, field.Path, turn.Text), 140)
				for part, chunk := range ArgumentChunks(field.Text, 6000) {
					docs = append(docs, Document{
						ID:          fmt.Sprintf("%s:%d", unit, part),
						Unit:        unit,
						Agent:       agent,
						Source:      path,
						Kind:        "tool",
						Project:     parsed.Project,
						Session:     parsed.Session,
						StartEntry:  turnID,
						EndEntry:    ev.ID,
						ParentEntry: ev.ParentEntry,
						GroupID:     unit,
						Time:        evTime,
						LineStart:   lineStart,
						LineEnd:     ev.Line,
						Title:       title,
						Body:        chunk.Text,
						ContentHash: HashText(chunk.Text),
						ToolName:    call.Name,
						ToolCallID:  call.ID,
						Argument:    field.Path,
						Part:        part,
						BodyOffset:  chunk.Offset,
					})
				}
			}
		}
	}
	return docs
}

// SessionDocuments 解析指定 Agent 的会话文件并生成文档列表。
func SessionDocuments(agent, path, fallbackTime string) ([]Document, error) {
	return SessionDocumentsWithCache(agent, path, fallbackTime, nil)
}

// SessionDocumentsWithCache 解析会话文件并复用可选的 Antigravity 项目路径缓存。
func SessionDocumentsWithCache(agent, path, fallbackTime string, agyCache *AgyProjectCache) ([]Document, error) {
	var (
		parsed *ParsedSession
		err    error
	)
	switch agent {
	case "pi":
		parsed, err = parsePi(path)
	case "codex":
		parsed, err = parseCodex(path)
	case "claude":
		parsed, err = parseClaude(path)
	case "antigravity":
		parsed, err = parseAntigravity(path, agyCache)
	case "dsh":
		parsed, err = parseDsh(path)
	default:
		return nil, fmt.Errorf("未知 Agent：%s", agent)
	}
	if err != nil {
		return nil, err
	}
	return BuildDocs(agent, path, parsed, fallbackTime), nil
}

// MemoryDocuments 将 Markdown 记忆文件切分为可索引文档。
func MemoryDocuments(agent, path, text, fallbackTime string) []Document {
	body := strings.TrimSpace(strings.TrimPrefix(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\uFEFF"))
	if body == "" {
		return nil
	}
	unit := fmt.Sprintf("%s:m:%s", agent, HashText(path)[:12])
	ts := reDateISO.FindString(body)
	if ts == "" {
		ts = fallbackTime
	}
	lineEnd := strings.Count(body, "\n") + 1
	title := filepath.Base(path)
	parts := Chunks(body, 6000)
	docs := make([]Document, 0, len(parts))
	for part, chunk := range parts {
		docs = append(docs, Document{
			ID:          fmt.Sprintf("%s:%d", unit, part),
			Unit:        unit,
			Agent:       agent,
			Source:      path,
			Kind:        "memory",
			GroupID:     unit,
			Time:        ts,
			LineStart:   1,
			LineEnd:     lineEnd,
			Title:       title,
			Body:        chunk,
			ContentHash: HashText(chunk),
			Part:        part,
			BodyOffset:  part * 6000,
		})
	}
	return docs
}
