package mem

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cheng6563/litepowers/internal/logx"
)

const (
	// ReadingMark 用于识别并兼容历史导出 JSON 中的嵌套会话载荷。
	ReadingMark = "Prefer reading full_file in one call:"
	// ReadingAdvice 指导 Agent 完整阅读导出文件并处理嵌套原始记录。
	ReadingAdvice = ReadingMark + " pass only the path when supported, otherwise use the tool's maximum range. " +
		"Continue from the reported offset only if the tool indicates truncation or unread content. " +
		"When nested is non-empty and format is raw, read each nested full_file the same way."
	nestExportLimit = 8
)

var (
	sessionAgents = []string{"codex", "pi", "claude", "antigravity", "dsh"}

	reDshBaseFile       = regexp.MustCompile(`(?i)^session(?:\.v(\d+))?\.jsonl(?:\.zstd)?$`)
	reRolloutTimestamp  = regexp.MustCompile(`rollout-(\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2})`)
	reRolloutSegmentID  = regexp.MustCompile(`rollout-.*_([0-9a-zA-Z-]+)$`)
	reAgyLogPath        = regexp.MustCompile(`(?i)/brain/([^/]+)/\.system_generated/logs/transcript(?:_full)?\.jsonl$`)
	reDshSummaryTag     = regexp.MustCompile(`(?s)<compacted-summary>\s*(.*?)\s*</compacted-summary>`)
	reAgyUserReqExact   = regexp.MustCompile(`(?s)<USER_REQUEST>\r?\n?(.*?)\r?\n?</USER_REQUEST>`)
	reAgyTailTagsExact  = regexp.MustCompile(`(?s)<(?:ADDITIONAL_METADATA|USER_SETTINGS_CHANGE|SYSTEM_MESSAGE)>.*?</(?:ADDITIONAL_METADATA|USER_SETTINGS_CHANGE|SYSTEM_MESSAGE)>`)
	reAgentsInstrBlock  = regexp.MustCompile(`(?s)\A\s*# AGENTS\.md instructions[^\r\n]*\r?\n\s*<INSTRUCTIONS>.*?</INSTRUCTIONS>(?:[ \t]*\r?\n)*`)
	reDialogueHeader    = regexp.MustCompile(`(?m)^\[(?:user|assistant|summary|branch summary) [^\]\n]*\bL\d+(?:#\d+)?(?: edit=L\d+)?\]$`)
	reSegmentHeader     = regexp.MustCompile(`(?m)^\[segment \d+ L\d+(?:-L\d+)?(?: latest)?\]$`)
	dshSummaryKinds     = map[string]bool{"compact-basic": true, "compact-checkpoint": true}
	dshTextKinds        = map[string]string{"user": "user", "subagent-report": "subagent-report"}
	antigravityRowTypes = map[string]bool{"USER_INPUT": true, "PLANNER_RESPONSE": true, "GENERIC": true, "SYSTEM_MESSAGE": true}
	antigravitySources  = map[string]bool{"USER_EXPLICIT": true, "MODEL": true, "SYSTEM": true, "SYSTEM_SDK": true}
)

// SessionRow 表示会话 JSONL 中的单行记录及其原始字节与来源坐标。
type SessionRow struct {
	Line      int
	Data      map[string]any
	Raw       []byte
	SourceRef string
}

// SessionItem 描述 list 发现到的单条历史会话摘要。
type SessionItem struct {
	Agent       string         `json:"agent"`
	ID          string         `json:"id"`
	SegmentID   string         `json:"segment_id,omitempty"`
	Project     string         `json:"project"`
	Path        string         `json:"path"`
	Bytes       int64          `json:"bytes"`
	Modified    string         `json:"modified"`
	Timestamp   string         `json:"timestamp,omitempty"`
	HistoryBase map[string]any `json:"history_base,omitempty"`
}

// ListSessionsOptions 控制会话发现与筛选参数。
type ListSessionsOptions struct {
	Agent   string
	Project string
	Limit   int
	Roots   []string // 非空时覆盖默认 5 端根目录
}

// ListSessionsResult 表示会话列举结果。
type ListSessionsResult struct {
	Sessions             []SessionItem `json:"sessions"`
	UnreadableCandidates int           `json:"unreadable_candidates"`
}

// ExportOptions 控制单会话导出行为。
type ExportOptions struct {
	Source    string
	Agent     string
	Scope     string   // latest | segments | full
	Format    string   // text | raw
	OutputDir string   // 输出目录的父目录，默认系统临时目录
	Leaf      string   // Pi entry ID 或 Claude UUID
	Roots     []string // 非空时覆盖默认 5 端根目录
}

// ExportResult 描述导出产物路径、体量、嵌套会话与告警信息。
type ExportResult struct {
	Source          string          `json:"source"`
	Agent           string          `json:"agent"`
	SessionID       string          `json:"session_id"`
	Project         string          `json:"project"`
	Scope           string          `json:"scope"`
	Format          string          `json:"format"`
	Sources         []string        `json:"sources"`
	SourceBytes     int64           `json:"source_bytes"`
	SelectedRecords int             `json:"selected_records"`
	Bytes           int             `json:"bytes"`
	Characters      int             `json:"characters"`
	Nested          []*ExportResult `json:"nested"`
	FullFile        string          `json:"full_file"`
	Warnings        []string        `json:"warnings"`
	Reading         string          `json:"reading"`
}

func isValidSessionAgent(agent string) bool {
	for _, a := range sessionAgents {
		if a == agent {
			return true
		}
	}
	return false
}

func isZstdPath(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".zstd")
}

func asStrictInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

func canonicalFileKey(path string) string {
	resolved := resolveAbsPath(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(resolved)
	}
	return resolved
}

func resolveAbsPath(path string) string {
	p := expandUserHome(path)
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		abs = eval
	}
	return abs
}

func expandUserHome(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func parseISOTimestamp(v any) (float64, bool) {
	switch t := v.(type) {
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, false
		}
		return t, true
	case string:
		raw := strings.TrimSpace(t)
		if raw == "" {
			return 0, false
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05.999999999",
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05",
		} {
			if parsed, err := time.Parse(layout, raw); err == nil {
				return float64(parsed.UnixNano()) / 1e9, true
			}
		}
	}
	return 0, false
}

func parseRolloutTimestamp(name string) (float64, bool) {
	m := reRolloutTimestamp.FindStringSubmatch(name)
	if len(m) != 2 {
		return 0, false
	}
	parsed, err := time.ParseInLocation("2006-01-02T15-04-05", m[1], time.Local)
	if err != nil {
		return 0, false
	}
	return float64(parsed.UnixNano()) / 1e9, true
}

func parseRolloutSegmentID(name string) string {
	base := filepath.Base(name)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if m := reRolloutSegmentID.FindStringSubmatch(stem); len(m) == 2 {
		return m[1]
	}
	if idx := strings.LastIndex(stem, "_"); idx >= 0 && idx+1 < len(stem) {
		return stem[idx+1:]
	}
	return ""
}

func codexSegmentTime(path, metaTimestamp string) float64 {
	if ts, ok := parseISOTimestamp(metaTimestamp); ok {
		return ts
	}
	if ts, ok := parseRolloutTimestamp(filepath.Base(path)); ok {
		return ts
	}
	if info, err := os.Stat(path); err == nil {
		return float64(info.ModTime().UnixNano()) / 1e9
	}
	return 0
}

func splitLinesKeepEnds(data []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			lines = append(lines, data[start:i+1])
			start = i + 1
		} else if data[i] == '\r' {
			if i+1 < len(data) && data[i+1] == '\n' {
				lines = append(lines, data[start:i+2])
				i++
				start = i + 1
			} else {
				lines = append(lines, data[start:i+1])
				start = i + 1
			}
		}
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}

func readSessionSourceBytes(path string, warnings *[]string, logger *logx.Logger) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !isZstdPath(path) {
		return raw, nil
	}
	decoded, truncFrame, err := decodeZstdFramesWithInfo(raw)
	if err != nil {
		return nil, fmt.Errorf("%v in %s", err, path)
	}
	if truncFrame > 0 {
		*warnings = append(*warnings, fmt.Sprintf("Skipped unfinished zstd frame %d; source snapshot is incomplete.", truncFrame))
		if logger != nil {
			logger.Info("session.read.zstd.truncated", "末帧未写完，已保留此前完整帧", map[string]any{
				"source":          path,
				"complete_frames": truncFrame - 1,
			})
		}
	}
	return decoded, nil
}

// loadSessionRows 读取 JSONL 或 DSH zstd 会话文件为行列表；支持 Codex history_base 字节边界限制。
func loadSessionRows(path string, warnings *[]string, byteLimit int, logger *logx.Logger) ([]SessionRow, error) {
	var (
		data []byte
		err  error
	)
	if byteLimit <= 0 {
		data, err = readSessionSourceBytes(path, warnings, logger)
		if err != nil {
			return nil, err
		}
	} else {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		buf := make([]byte, byteLimit)
		n, rerr := io.ReadFull(f, buf)
		_ = f.Close()
		if rerr != nil || n != byteLimit || (len(buf) > 0 && buf[len(buf)-1] != '\n') {
			return nil, fmt.Errorf("Invalid Codex history_base byte boundary at %s:%d", path, byteLimit)
		}
		data = buf
	}

	lines := splitLinesKeepEnds(data)
	rows := make([]SessionRow, 0, len(lines))
	for idx, raw := range lines {
		if len(bytes.TrimSpace(raw)) == 0 {
			rows = append(rows, SessionRow{Line: idx + 1, Data: map[string]any{}, Raw: raw})
			continue
		}
		clean := bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf})
		if !utf8.Valid(clean) {
			if idx == len(lines)-1 && !bytes.HasSuffix(raw, []byte{'\n'}) && !bytes.HasSuffix(raw, []byte{'\r'}) {
				*warnings = append(*warnings, fmt.Sprintf("Skipped unfinished final line %d; source snapshot is incomplete.", idx+1))
				break
			}
			return nil, fmt.Errorf("Invalid UTF-8 JSONL at %s:%d", path, idx+1)
		}
		var parsed any
		if err := json.Unmarshal(clean, &parsed); err != nil {
			if idx == len(lines)-1 && !bytes.HasSuffix(raw, []byte{'\n'}) && !bytes.HasSuffix(raw, []byte{'\r'}) {
				*warnings = append(*warnings, fmt.Sprintf("Skipped unfinished final line %d; source snapshot is incomplete.", idx+1))
				break
			}
			return nil, fmt.Errorf("Invalid UTF-8 JSONL at %s:%d: %w", path, idx+1, err)
		}
		obj, ok := parsed.(map[string]any)
		if !ok || obj == nil {
			return nil, fmt.Errorf("Expected object at %s:%d", path, idx+1)
		}
		rows = append(rows, SessionRow{Line: idx + 1, Data: obj, Raw: raw})
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("No complete JSONL records: %s", path)
	}
	return rows, nil
}

// detectSessionAgent 从前 40 条记录自动识别会话所属 Agent 格式。
func detectSessionAgent(rows []SessionRow) (string, error) {
	limit := len(rows)
	if limit > 40 {
		limit = 40
	}
	prefix := rows[:limit]
	for _, row := range prefix {
		d := row.Data
		typ := asString(d, "type")
		if typ == "session" {
			_, hasDepth := d["delegationDepth"]
			_, hasPreset := d["agentPreset"]
			dsh := hasDepth || hasPreset
			if !dsh {
				for _, r := range prefix {
					if strings.Contains(asString(r.Data, "type"), "/") {
						dsh = true
						break
					}
				}
			}
			if dsh {
				return "dsh", nil
			}
			return "pi", nil
		}
		if typ == "session_meta" {
			return "codex", nil
		}
		if asString(d, "sessionId") != "" && (asString(d, "uuid") != "" || typ == "last-prompt" || typ == "queue-operation") {
			return "claude", nil
		}
		if antigravityRowTypes[typ] {
			_, hasStep := asStrictInt(d["step_index"])
			if hasStep || antigravitySources[asString(d, "source")] {
				return "antigravity", nil
			}
		}
	}
	return "", errors.New("Unknown session format; expected Codex, Pi, Claude Code, Antigravity or DSH JSONL")
}

func fileStem(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

func sessionIdentity(rows []SessionRow, agent, path string, agyCache *AgyProjectCache) (string, string) {
	switch agent {
	case "dsh":
		for _, r := range rows {
			if asString(r.Data, "type") == "session" {
				sid := asString(r.Data, "id")
				if sid == "" {
					sid = filepath.Base(filepath.Dir(path))
				}
				return sid, asString(r.Data, "cwd")
			}
		}
	case "pi":
		for _, r := range rows {
			if asString(r.Data, "type") == "session" {
				sid := asString(r.Data, "id")
				if sid == "" {
					sid = fileStem(path)
				}
				return sid, asString(r.Data, "cwd")
			}
		}
	case "codex":
		for _, r := range rows {
			if asString(r.Data, "type") == "session_meta" {
				p := asMap(r.Data, "payload")
				sid := asString(p, "id")
				if sid == "" {
					sid = asString(p, "session_id")
				}
				if sid == "" {
					sid = fileStem(path)
				}
				return sid, asString(p, "cwd")
			}
		}
	case "antigravity":
		norm := filepath.ToSlash(path)
		sid := fileStem(path)
		if m := reAgyLogPath.FindStringSubmatch(norm); len(m) == 2 {
			sid = m[1]
		}
		return sid, antigravityProject(path, sid, agyCache)
	default:
		sid := fileStem(path)
		cwd := ""
		for _, r := range rows {
			if s := asString(r.Data, "sessionId"); s != "" {
				sid = s
				break
			}
		}
		for _, r := range rows {
			if c := asString(r.Data, "cwd"); c != "" {
				cwd = c
				break
			}
		}
		return sid, cwd
	}
	return fileStem(path), ""
}

func walkParentChain(byID map[string]SessionRow, parents map[string]string, leaf string) ([]SessionRow, error) {
	var result []SessionRow
	seen := map[string]bool{}
	cur := leaf
	for cur != "" {
		if seen[cur] {
			return nil, fmt.Errorf("Cyclic parent reference: %s", cur)
		}
		row, ok := byID[cur]
		if !ok {
			return nil, fmt.Errorf("Missing parent/retained record: %s", cur)
		}
		seen[cur] = true
		result = append(result, row)
		cur = parents[cur]
	}
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	return result, nil
}

func findHeaderRow(rows []SessionRow, typ string) (SessionRow, bool) {
	for _, r := range rows {
		if asString(r.Data, "type") == typ {
			return r, true
		}
	}
	return SessionRow{}, false
}

func piVersion(header map[string]any) int {
	if v, ok := asStrictInt(header["version"]); ok {
		return v
	}
	return 1
}

func piBranch(rows []SessionRow, leaf string) ([]SessionRow, error) {
	header, ok := findHeaderRow(rows, "session")
	if !ok {
		return nil, errors.New("Missing Pi session header")
	}
	if piVersion(header.Data) == 1 {
		if leaf != "" {
			return nil, errors.New("Pi v1 has no tree IDs for --leaf")
		}
		return rows, nil
	}
	var entries []SessionRow
	byID := map[string]SessionRow{}
	parents := map[string]string{}
	for _, r := range rows {
		id := asString(r.Data, "id")
		if asString(r.Data, "type") != "session" && id != "" {
			entries = append(entries, r)
			byID[id] = r
			parents[id] = asString(r.Data, "parentId")
		}
	}
	if len(entries) == 0 {
		return rows, nil
	}
	target := leaf
	if target == "" {
		target = asString(entries[len(entries)-1].Data, "id")
	}
	return walkParentChain(byID, parents, target)
}

func piLatest(rows []SessionRow, leaf string) ([]SessionRow, error) {
	header, ok := findHeaderRow(rows, "session")
	if !ok {
		return nil, errors.New("Missing Pi session header")
	}
	path, err := piBranch(rows, leaf)
	if err != nil {
		return nil, err
	}
	if piVersion(header.Data) == 1 {
		cut := -1
		for i, r := range path {
			if asString(r.Data, "type") == "compaction" {
				cut = i
			}
		}
		if cut < 0 {
			return path, nil
		}
		start, ok := asStrictInt(path[cut].Data["firstKeptEntryIndex"])
		if !ok || start < 1 || start > cut {
			return nil, errors.New("Invalid Pi v1 firstKeptEntryIndex")
		}
		out := make([]SessionRow, 0, 1+(cut-start)+(len(path)-cut-1))
		out = append(out, path[cut])
		out = append(out, path[start:cut]...)
		out = append(out, path[cut+1:]...)
		return out, nil
	}

	cut := -1
	for i, r := range path {
		if asString(r.Data, "type") == "compaction" {
			cut = i
		}
	}
	if cut < 0 {
		return path, nil
	}
	boundary := path[cut]
	kept := asString(boundary.Data, "firstKeptEntryId")
	start := -1
	if kept == asString(boundary.Data, "id") {
		start = cut
	} else {
		for i, r := range path[:cut] {
			if asString(r.Data, "id") == kept {
				start = i
				break
			}
		}
		if start < 0 {
			return nil, fmt.Errorf("Missing Pi firstKeptEntryId: %s", kept)
		}
	}
	out := make([]SessionRow, 0, len(path)-start+1)
	out = append(out, boundary)
	for _, r := range path[start:cut] {
		if asString(r.Data, "type") == "message" && asString(asMap(r.Data, "message"), "role") == "system" {
			continue
		}
		out = append(out, r)
	}
	out = append(out, path[cut+1:]...)
	return out, nil
}

func claudeEntries(rows []SessionRow) ([]SessionRow, map[string]SessionRow, error) {
	var entries []SessionRow
	byID := map[string]SessionRow{}
	for _, r := range rows {
		id := asString(r.Data, "uuid")
		if id != "" && !asBool(r.Data, "isSidechain") {
			entries = append(entries, r)
			byID[id] = r
		}
	}
	if len(entries) == 0 {
		return nil, nil, errors.New("No Claude conversation records")
	}
	return entries, byID, nil
}

func claudeLatest(rows []SessionRow, leaf string) ([]SessionRow, error) {
	entries, byID, err := claudeEntries(rows)
	if err != nil {
		return nil, err
	}
	end := leaf
	if end == "" {
		end = asString(entries[len(entries)-1].Data, "uuid")
	}
	endRow, ok := byID[end]
	if !ok {
		return nil, fmt.Errorf("Unknown Claude leaf: %s", end)
	}
	parents := make(map[string]string, len(byID))
	for k, r := range byID {
		parents[k] = asString(r.Data, "parentUuid")
	}
	var boundaries []SessionRow
	for _, r := range entries {
		if r.Line <= endRow.Line && asString(r.Data, "subtype") == "compact_boundary" {
			boundaries = append(boundaries, r)
		}
	}
	for i := len(boundaries) - 1; i >= 0; i-- {
		boundary := boundaries[i]
		bid := asString(boundary.Data, "uuid")
		meta := asMap(boundary.Data, "compactMetadata")
		segment := asMap(meta, "preservedSegment")
		preserved := asMap(meta, "preservedMessages")
		anchor := asString(segment, "anchorUuid")
		if anchor == "" {
			anchor = asString(preserved, "anchorUuid")
		}
		if anchor == "" {
			for _, r := range entries {
				if r.Line > boundary.Line && asBool(r.Data, "isCompactSummary") && asString(r.Data, "parentUuid") == bid {
					anchor = asString(r.Data, "uuid")
					break
				}
			}
		}
		if anchor == "" {
			return nil, fmt.Errorf("Missing Claude compact summary/anchor after line %d", boundary.Line)
		}
		if _, exists := byID[anchor]; !exists {
			return nil, fmt.Errorf("Missing Claude compact summary/anchor after line %d", boundary.Line)
		}

		var keepIDs []string
		if len(segment) > 0 {
			head := asString(segment, "headUuid")
			tail := asString(segment, "tailUuid")
			cursor := tail
			seen := map[string]bool{}
			for cursor != "" {
				if seen[cursor] {
					return nil, fmt.Errorf("Invalid Claude preservedSegment reference: %s", cursor)
				}
				if _, ok := byID[cursor]; !ok {
					return nil, fmt.Errorf("Invalid Claude preservedSegment reference: %s", cursor)
				}
				seen[cursor] = true
				keepIDs = append(keepIDs, cursor)
				if cursor == head {
					break
				}
				cursor = parents[cursor]
			}
			if len(keepIDs) == 0 || keepIDs[len(keepIDs)-1] != head {
				return nil, fmt.Errorf("Missing Claude preservedSegment head: %s", head)
			}
			for a, b := 0, len(keepIDs)-1; a < b; a, b = a+1, b-1 {
				keepIDs[a], keepIDs[b] = keepIDs[b], keepIDs[a]
			}
		} else if len(preserved) > 0 {
			rawList := preserved["allUuids"]
			if rawList == nil {
				rawList = preserved["uuids"]
			}
			if rawList != nil {
				arr, ok := rawList.([]any)
				if !ok {
					return nil, errors.New("Missing Claude preservedMessages reference")
				}
				for _, item := range arr {
					s, ok := item.(string)
					if !ok || s == "" {
						return nil, errors.New("Missing Claude preservedMessages reference")
					}
					if _, exists := byID[s]; !exists {
						return nil, errors.New("Missing Claude preservedMessages reference")
					}
					keepIDs = append(keepIDs, s)
				}
			}
		}

		virtual := make(map[string]string, len(parents))
		for k, v := range parents {
			virtual[k] = v
		}
		virtual[bid] = ""
		virtual[anchor] = bid
		if len(keepIDs) > 0 {
			keepSet := make(map[string]bool, len(keepIDs))
			for idx, key := range keepIDs {
				keepSet[key] = true
				if idx == 0 {
					virtual[key] = anchor
				} else {
					virtual[key] = keepIDs[idx-1]
				}
			}
			tail := keepIDs[len(keepIDs)-1]
			for _, r := range entries {
				key := asString(r.Data, "uuid")
				if r.Line > boundary.Line && !keepSet[key] && virtual[key] == anchor {
					virtual[key] = tail
				}
			}
		}
		path, err := walkParentChain(byID, virtual, end)
		if err != nil {
			return nil, err
		}
		for _, r := range path {
			if asString(r.Data, "uuid") == bid {
				return path, nil
			}
		}
	}
	return walkParentChain(byID, parents, end)
}

func splitAfter(rows []SessionRow, isBoundary func(SessionRow) bool) [][]SessionRow {
	var groups [][]SessionRow
	var current []SessionRow
	for _, row := range rows {
		current = append(current, row)
		if isBoundary(row) {
			groups = append(groups, current)
			current = nil
		}
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups
}

func withLatestGroup(groups [][]SessionRow, latest []SessionRow) [][]SessionRow {
	out := make([][]SessionRow, 0, len(groups)+1)
	for _, g := range groups {
		if len(g) > 0 {
			out = append(out, g)
		}
	}
	out = append(out, latest)
	return out
}

func piSegments(rows []SessionRow, leaf string) ([][]SessionRow, error) {
	latest, err := piLatest(rows, leaf)
	if err != nil {
		return nil, err
	}
	path, err := piBranch(rows, leaf)
	if err != nil {
		return nil, err
	}
	latestLines := make(map[int]bool, len(latest))
	boundaryLine := -1
	for _, r := range latest {
		latestLines[r.Line] = true
		if boundaryLine < 0 && asString(r.Data, "type") == "compaction" {
			boundaryLine = r.Line
		}
	}
	var historical []SessionRow
	for _, r := range path {
		earlierSummary := asString(r.Data, "type") == "compaction" && (boundaryLine < 0 || r.Line != boundaryLine)
		if latestLines[r.Line] && !earlierSummary {
			continue
		}
		historical = append(historical, r)
	}
	groups := splitAfter(historical, func(r SessionRow) bool {
		return asString(r.Data, "type") == "compaction"
	})
	return withLatestGroup(groups, latest), nil
}

func claudeSegments(rows []SessionRow, leaf string) ([][]SessionRow, error) {
	latest, err := claudeLatest(rows, leaf)
	if err != nil {
		return nil, err
	}
	entries, byID, err := claudeEntries(rows)
	if err != nil {
		return nil, err
	}
	parents := make(map[string]string, len(byID))
	for k, r := range byID {
		parents[k] = asString(r.Data, "parentUuid")
	}
	latestIDs := make(map[string]bool, len(latest))
	var boundary *SessionRow
	for i := range latest {
		id := asString(latest[i].Data, "uuid")
		latestIDs[id] = true
		if boundary == nil && asString(latest[i].Data, "subtype") == "compact_boundary" {
			boundary = &latest[i]
		}
	}
	if boundary == nil {
		return [][]SessionRow{latest}, nil
	}

	end := leaf
	if end == "" {
		end = asString(entries[len(entries)-1].Data, "uuid")
	}
	lineage := map[string]bool{}
	for cursor := end; cursor != "" && !lineage[cursor]; cursor = parents[cursor] {
		if _, ok := byID[cursor]; !ok {
			break
		}
		lineage[cursor] = true
	}

	include := map[string]bool{}
	branchesOff := func(key string) bool {
		seen := map[string]bool{}
		for key != "" && !seen[key] {
			row, ok := byID[key]
			if !ok {
				return false
			}
			if lineage[key] {
				return false
			}
			if lineage[parents[key]] || asString(row.Data, "subtype") == "compact_boundary" {
				return true
			}
			seen[key] = true
			key = parents[key]
		}
		return false
	}
	walkUp := func(key string) {
		for key != "" && !include[key] && !latestIDs[key] && !branchesOff(key) {
			if _, ok := byID[key]; !ok {
				break
			}
			include[key] = true
			key = parents[key]
		}
	}
	for _, r := range latest {
		id := asString(r.Data, "uuid")
		if lineage[id] || !branchesOff(id) {
			walkUp(parents[id])
		}
	}

	collectPreserved := func(r SessionRow) {
		meta := asMap(r.Data, "compactMetadata")
		segment := asMap(meta, "preservedSegment")
		preserved := asMap(meta, "preservedMessages")
		var seeds []string
		for _, k := range []string{"headUuid", "tailUuid", "anchorUuid"} {
			if s := asString(segment, k); s != "" {
				seeds = append(seeds, s)
			}
		}
		rawList := preserved["allUuids"]
		if rawList == nil {
			rawList = preserved["uuids"]
		}
		if arr, ok := rawList.([]any); ok {
			for _, item := range arr {
				if s, ok := item.(string); ok && s != "" {
					seeds = append(seeds, s)
				}
			}
		}
		if s := asString(preserved, "anchorUuid"); s != "" {
			seeds = append(seeds, s)
		}
		for _, seed := range seeds {
			if seed == "" || branchesOff(seed) {
				continue
			}
			if _, ok := byID[seed]; !ok {
				continue
			}
			if !latestIDs[seed] {
				include[seed] = true
			}
			walkUp(parents[seed])
		}
	}
	collectPreserved(*boundary)

	seenBoundaries := map[string]bool{}
	changed := true
	for changed {
		changed = false
		for _, r := range entries {
			if asString(r.Data, "subtype") != "compact_boundary" {
				continue
			}
			key := asString(r.Data, "uuid")
			if latestIDs[key] || seenBoundaries[key] {
				continue
			}
			referenced := include[key]
			if !referenced {
				for item := range include {
					if parents[item] == key {
						referenced = true
						break
					}
				}
			}
			if !referenced {
				continue
			}
			seenBoundaries[key] = true
			include[key] = true
			walkUp(parents[key])
			collectPreserved(r)
			changed = true
		}
	}

	historical := make([]SessionRow, 0, len(include))
	for k := range include {
		historical = append(historical, byID[k])
	}
	sort.Slice(historical, func(i, j int) bool { return historical[i].Line < historical[j].Line })
	groups := splitAfter(historical, func(r SessionRow) bool {
		return asString(r.Data, "subtype") == "compact_boundary"
	})
	return withLatestGroup(groups, latest), nil
}

func payloadItem(d map[string]any) map[string]any {
	val := d
	if p, ok := d["payload"].(map[string]any); ok {
		val = p
	}
	if inner, ok := val["item"].(map[string]any); ok {
		return inner
	}
	return val
}

func isCodexUserItem(item map[string]any) bool {
	if inner, ok := item["item"].(map[string]any); ok {
		item = inner
	}
	typ := asString(item, "type")
	return (typ == "message" && asString(item, "role") == "user") || typ == "UserMessage"
}

func codexIsUserRow(r SessionRow) bool {
	typ := asString(r.Data, "type")
	p := payloadItem(r.Data)
	switch typ {
	case "compacted":
		if arr, ok := p["replacement_history"].([]any); ok {
			for _, raw := range arr {
				if m, ok := raw.(map[string]any); ok && isCodexUserItem(m) {
					return true
				}
			}
		}
		return false
	case "response_item":
		return isCodexUserItem(p)
	case "event_msg":
		pt := asString(p, "type")
		return pt == "user_message" || pt == "UserMessage"
	default:
		return false
	}
}

func codexLatest(rows []SessionRow) ([]SessionRow, error) {
	for _, r := range rows {
		if asString(r.Data, "type") == "event_msg" && asString(asMap(r.Data, "payload"), "type") == "thread_rolled_back" {
			return nil, errors.New("Codex rollback history requires --scope full for archival reading")
		}
	}
	var selected []SessionRow
	for _, r := range rows {
		if asString(r.Data, "type") != "compacted" {
			selected = append(selected, r)
			continue
		}
		p := asMap(r.Data, "payload")
		if rep, exists := p["replacement_history"]; exists && rep != nil {
			if _, ok := rep.([]any); !ok {
				return nil, fmt.Errorf("Invalid Codex replacement_history at line %d", r.Line)
			}
			selected = []SessionRow{r}
		} else {
			kept := make([]SessionRow, 0, len(selected)+1)
			for _, s := range selected {
				if codexIsUserRow(s) {
					kept = append(kept, s)
				}
			}
			kept = append(kept, r)
			selected = kept
		}
	}
	return selected, nil
}

func codexSegments(rows []SessionRow) ([][]SessionRow, error) {
	latest, err := codexLatest(rows)
	if err != nil {
		return nil, err
	}
	latestLines := make(map[int]bool, len(latest))
	for _, r := range latest {
		latestLines[r.Line] = true
	}
	var compacted []int
	for i, r := range rows {
		if asString(r.Data, "type") == "compacted" {
			compacted = append(compacted, i)
		}
	}
	if len(compacted) == 0 {
		return [][]SessionRow{latest}, nil
	}
	var groups [][]SessionRow
	prev := 0
	for _, idx := range compacted[:len(compacted)-1] {
		groups = append(groups, rows[prev:idx+1])
		prev = idx + 1
	}
	var between []SessionRow
	for _, r := range rows[prev:compacted[len(compacted)-1]] {
		if !latestLines[r.Line] {
			between = append(between, r)
		}
	}
	if len(between) > 0 {
		groups = append(groups, between)
	}
	return withLatestGroup(groups, latest), nil
}

func dshIsSummaryRow(r SessionRow) bool {
	if asString(r.Data, "type") != "user/message" {
		return false
	}
	kind := asString(asMap(asMap(r.Data, "data"), "source"), "kind")
	return dshSummaryKinds[kind]
}

func seqKey(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	if i, ok := asStrictInt(v); ok {
		return "i:" + strconv.Itoa(i), true
	}
	if s, ok := v.(string); ok {
		return "s:" + s, true
	}
	return fmt.Sprintf("v:%v", v), true
}

func dshLatest(rows []SessionRow, logger *logx.Logger) ([]SessionRow, error) {
	header, ok := findHeaderRow(rows, "session")
	if !ok {
		return nil, errors.New("Missing DSH session header")
	}
	var surface []SessionRow
	for _, row := range rows {
		op, exists := row.Data["surfaceOp"]
		if !exists || op == nil {
			continue
		}
		if s, ok := op.(string); ok && s == "append" {
			surface = append(surface, row)
			continue
		}
		if m, ok := op.(map[string]any); ok && asString(m, "op") == "replace" {
			firstKey, ok1 := seqKey(m["startSeq"])
			lastKey, ok2 := seqKey(m["endSeq"])
			start, end := -1, -1
			if ok1 && ok2 {
				for i, sr := range surface {
					k, ok := seqKey(sr.Data["seq"])
					if !ok {
						continue
					}
					if start < 0 && k == firstKey {
						start = i
					}
					if end < 0 && k == lastKey {
						end = i
					}
				}
			}
			if start < 0 || end < 0 || start > end {
				return nil, fmt.Errorf("Missing DSH surface range %v-%v at line %d; use --scope full", m["startSeq"], m["endSeq"], row.Line)
			}
			if logger != nil {
				logger.Info("session.dsh.surface.replace", "已按压缩替换会话视图区间", map[string]any{
					"line":      row.Line,
					"start_seq": m["startSeq"],
					"end_seq":   m["endSeq"],
					"replaced":  end - start + 1,
				})
			}
			updated := make([]SessionRow, 0, len(surface)-(end-start))
			updated = append(updated, surface[:start]...)
			updated = append(updated, row)
			updated = append(updated, surface[end+1:]...)
			surface = updated
			continue
		}
		return nil, fmt.Errorf("Unsupported DSH surfaceOp at line %d: %v; use --scope full", row.Line, op)
	}
	out := make([]SessionRow, 0, len(surface)+1)
	out = append(out, header)
	out = append(out, surface...)
	return out, nil
}

func dshSegments(rows []SessionRow, logger *logx.Logger) ([][]SessionRow, error) {
	latest, err := dshLatest(rows, logger)
	if err != nil {
		return nil, err
	}
	latestLines := make(map[int]bool, len(latest))
	for _, r := range latest {
		latestLines[r.Line] = true
	}
	var historical []SessionRow
	for _, r := range rows {
		if r.Data["surfaceOp"] != nil && !latestLines[r.Line] {
			historical = append(historical, r)
		}
	}
	return withLatestGroup(splitAfter(historical, dshIsSummaryRow), latest), nil
}

func splitSessionSegments(rows []SessionRow, agent, leaf string, logger *logx.Logger) ([][]SessionRow, error) {
	switch agent {
	case "pi":
		return piSegments(rows, leaf)
	case "claude":
		return claudeSegments(rows, leaf)
	default:
		if leaf != "" {
			return nil, errors.New("--leaf is supported for Pi and Claude only")
		}
		switch agent {
		case "antigravity":
			return [][]SessionRow{rows}, nil
		case "dsh":
			return dshSegments(rows, logger)
		default:
			return codexSegments(rows)
		}
	}
}

func selectSessionRows(rows []SessionRow, agent, scope, leaf string, logger *logx.Logger) ([]SessionRow, error) {
	if scope == "full" {
		if leaf != "" {
			return nil, errors.New("--leaf applies only to --scope latest or segments")
		}
		return rows, nil
	}
	if scope == "segments" {
		return nil, errors.New("segments are rendered by ExportSession")
	}
	switch agent {
	case "pi":
		return piLatest(rows, leaf)
	case "claude":
		return claudeLatest(rows, leaf)
	default:
		if leaf != "" {
			return nil, errors.New("--leaf is supported for Pi and Claude only")
		}
		switch agent {
		case "antigravity":
			return rows, nil
		case "dsh":
			return dshLatest(rows, logger)
		default:
			return codexLatest(rows)
		}
	}
}
