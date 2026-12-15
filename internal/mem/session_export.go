package mem

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
	"github.com/klauspost/compress/zstd"
)

func taggedText(label, text, where string, logger *logx.Logger) string {
	if label == "user" {
		replaced := reAgentsInstrBlock.ReplaceAllString(text, "")
		if replaced != text {
			text = replaced
			if logger != nil {
				logger.Info("session.text.instructions.omitted", "已省略 AGENTS.md 指令区块", map[string]any{
					"source":               where,
					"remaining_characters": utf8.RuneCountInString(text),
				})
			}
		}
	}
	if text == "" {
		return ""
	}
	return fmt.Sprintf("[%s %s]\n%s\n\n", label, where, text)
}

func extractContentBlocks(content any, where string, warnings *[]string) string {
	if content == nil {
		return ""
	}
	switch v := content.(type) {
	case string:
		return v
	case map[string]any:
		return extractContentBlocks([]any{v}, where, warnings)
	case []any:
		var result []string
		for _, item := range v {
			switch b := item.(type) {
			case string:
				result = append(result, b)
			case map[string]any:
				kind := asString(b, "type")
				switch kind {
				case "text", "input_text", "output_text", "Text":
					result = append(result, asString(b, "text"))
				case "image", "input_image", "image_url", "document", "input_audio", "audio", "file":
					if warnings != nil {
						*warnings = append(*warnings, fmt.Sprintf("Binary attachment kept as source reference: %s", where))
					}
					result = append(result, fmt.Sprintf("[attachment: %s; use original source to inspect]", where))
				}
			}
		}
		return strings.Join(result, "\n")
	default:
		return ""
	}
}

func renderCodexItem(item map[string]any, where string, warnings *[]string, logger *logx.Logger) string {
	if inner, ok := item["item"].(map[string]any); ok {
		item = inner
	}
	kind := asString(item, "type")
	if kind == "message" || kind == "UserMessage" || kind == "AgentMessage" {
		role := asString(item, "role")
		if role == "" {
			if kind == "UserMessage" {
				role = "user"
			} else {
				role = "assistant"
			}
		}
		if role == "user" || role == "assistant" {
			content, exists := item["content"]
			if !exists {
				content = item["message"]
			}
			return taggedText(role, extractContentBlocks(content, where, warnings), where, logger)
		}
	}
	return ""
}

func codexEventMessage(row SessionRow) map[string]any {
	if asString(row.Data, "type") != "event_msg" {
		return nil
	}
	p := asMap(row.Data, "payload")
	pt := asString(p, "type")
	if pt == "item_completed" {
		return asMap(p, "item")
	}
	if pt == "user_message" || pt == "agent_message" {
		role := "assistant"
		if pt == "user_message" {
			role = "user"
		}
		content, exists := p["message"]
		if !exists {
			content = p["text"]
		}
		if content == nil {
			content = ""
		}
		return map[string]any{"type": "message", "role": role, "content": content}
	}
	return nil
}

type codexMsgKey struct {
	role string
	text string
}

func codexMessageKey(item map[string]any) (codexMsgKey, bool) {
	if item == nil {
		return codexMsgKey{}, false
	}
	if inner, ok := item["item"].(map[string]any); ok {
		item = inner
	}
	kind := asString(item, "type")
	if kind != "message" && kind != "UserMessage" && kind != "AgentMessage" {
		return codexMsgKey{}, false
	}
	role := asString(item, "role")
	if role == "" {
		if kind == "UserMessage" {
			role = "user"
		} else {
			role = "assistant"
		}
	}
	return codexMsgKey{
		role: role,
		text: extractContentBlocks(item["content"], "dedup", nil),
	}, true
}

func renderCodexRows(rows []SessionRow, warnings *[]string, scope string, logger *logx.Logger) string {
	legacyCut := 0
	if scope == "latest" {
		for _, r := range rows {
			if asString(r.Data, "type") == "compacted" {
				p := asMap(r.Data, "payload")
				if p["replacement_history"] == nil && r.Line > legacyCut {
					legacyCut = r.Line
				}
			}
		}
	}

	var groups [][]SessionRow
	var group []SessionRow
	for _, row := range rows {
		p := asMap(row.Data, "payload")
		typ := asString(row.Data, "type")
		pt := asString(p, "type")
		if typ == "compacted" || (typ == "event_msg" && (pt == "task_started" || pt == "turn_started")) {
			if len(group) > 0 {
				groups = append(groups, group)
			}
			group = nil
		}
		group = append(group, row)
	}
	if len(group) > 0 {
		groups = append(groups, group)
	}

	var b strings.Builder
	for _, g := range groups {
		authoritative := map[codexMsgKey]int{}
		completed := map[codexMsgKey]int{}
		for _, r := range g {
			if asString(r.Data, "type") == "response_item" {
				if key, ok := codexMessageKey(payloadItem(r.Data)); ok {
					authoritative[key]++
				}
			} else if asString(r.Data, "type") == "event_msg" && asString(asMap(r.Data, "payload"), "type") == "item_completed" {
				if item := codexEventMessage(r); item != nil {
					if key, ok := codexMessageKey(item); ok {
						completed[key]++
					}
				}
			}
		}
		completedQuota := make(map[codexMsgKey]int, len(authoritative))
		legacyQuota := make(map[codexMsgKey]int, len(authoritative)+len(completed))
		for k, v := range authoritative {
			completedQuota[k] = v
			legacyQuota[k] = v
		}
		for k, v := range completed {
			if v > legacyQuota[k] {
				legacyQuota[k] = v
			}
		}

		for _, row := range g {
			d := row.Data
			where := row.SourceRef
			if where == "" {
				where = fmt.Sprintf("L%d", row.Line)
			}
			typ := asString(d, "type")
			switch typ {
			case "response_item":
				b.WriteString(renderCodexItem(payloadItem(d), where, warnings, logger))
			case "compacted":
				p := asMap(d, "payload")
				if rep, ok := p["replacement_history"].([]any); ok {
					for idx, rawItem := range rep {
						itemMap, ok := rawItem.(map[string]any)
						if !ok {
							continue
						}
						if row.Line >= legacyCut || isCodexUserItem(itemMap) {
							b.WriteString(renderCodexItem(itemMap, fmt.Sprintf("%s#%d", where, idx+1), warnings, logger))
						}
					}
				} else {
					b.WriteString(taggedText("summary", asString(p, "message"), where, logger))
				}
			default:
				if item := codexEventMessage(row); item != nil {
					key, hasKey := codexMessageKey(item)
					quota := legacyQuota
					if asString(asMap(d, "payload"), "type") == "item_completed" {
						quota = completedQuota
					}
					if hasKey && quota[key] > 0 {
						quota[key]--
					} else {
						b.WriteString(renderCodexItem(item, where, warnings, logger))
					}
				}
			}
		}
	}
	return b.String()
}

func antigravityUserTextExact(content string) string {
	if m := reAgyUserReqExact.FindStringSubmatch(content); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return strings.TrimSpace(reAgyTailTagsExact.ReplaceAllString(content, ""))
}

func renderAntigravityRows(rows []SessionRow, warnings *[]string, logger *logx.Logger) string {
	var b strings.Builder
	for _, row := range rows {
		d := row.Data
		where := row.SourceRef
		if where == "" {
			where = fmt.Sprintf("L%d", row.Line)
		}
		switch asString(d, "type") {
		case "USER_INPUT":
			var parts []string
			if text := antigravityUserTextExact(asString(d, "content")); text != "" {
				parts = append(parts, text)
			}
			if media, ok := d["media"].([]any); ok && len(media) > 0 {
				for range media {
					*warnings = append(*warnings, fmt.Sprintf("Binary attachment kept as source reference: %s", where))
					parts = append(parts, fmt.Sprintf("[attachment: %s; use original source to inspect]", where))
				}
			}
			b.WriteString(taggedText("user", strings.Join(parts, "\n"), where, logger))
		case "PLANNER_RESPONSE":
			if text := strings.TrimSpace(asString(d, "content")); text != "" {
				b.WriteString(taggedText("assistant", text, where, logger))
			}
		}
	}
	return b.String()
}

func renderDshRows(rows []SessionRow, warnings *[]string, logger *logx.Logger) string {
	var b strings.Builder
	for _, row := range rows {
		d := row.Data
		where := fmt.Sprintf("L%d", row.Line)
		data := asMap(d, "data")
		switch asString(d, "type") {
		case "user/message":
			kind := asString(asMap(data, "source"), "kind")
			text := extractContentBlocks(data["content"], where, warnings)
			if dshSummaryKinds[kind] {
				if m := reDshSummaryTag.FindStringSubmatch(text); len(m) == 2 {
					text = m[1]
				}
				b.WriteString(taggedText("summary", text, where, logger))
			} else if label, ok := dshTextKinds[kind]; ok {
				b.WriteString(taggedText(label, text, where, logger))
			}
		case "assistant/message":
			msg := asMap(data, "message")
			text := strings.TrimSpace(extractContentBlocks(msg["content"], where, warnings))
			b.WriteString(taggedText("assistant", text, where, logger))
		}
	}
	return b.String()
}

func renderSessionRows(rows []SessionRow, agent, scope string, warnings *[]string, logger *logx.Logger) string {
	switch agent {
	case "codex":
		return renderCodexRows(rows, warnings, scope, logger)
	case "antigravity":
		return renderAntigravityRows(rows, warnings, logger)
	case "dsh":
		return renderDshRows(rows, warnings, logger)
	}

	edits := map[string]SessionRow{}
	if agent == "pi" && scope == "latest" {
		for _, r := range rows {
			if asString(r.Data, "type") == "context_edit" {
				if tid := asString(r.Data, "targetId"); tid != "" {
					edits[tid] = r
				}
			}
		}
	}

	var b strings.Builder
	sawCompaction := false
	for _, row := range rows {
		d := row.Data
		kind := asString(d, "type")
		where := fmt.Sprintf("L%d", row.Line)
		if agent == "pi" && (kind == "compaction" || kind == "branch_summary") {
			if kind == "compaction" && scope == "latest" {
				if sawCompaction {
					continue
				}
				sawCompaction = true
			}
			label := "branch summary"
			if kind == "compaction" {
				label = "summary"
			}
			b.WriteString(taggedText(label, asString(d, "summary"), where, logger))
		} else if agent == "pi" && kind == "custom_message" {
			content := d["content"]
			if edit, ok := edits[asString(d, "id")]; ok {
				rep, exists := edit.Data["replacement"]
				if !exists || rep == nil {
					continue
				}
				if rm, ok := rep.(map[string]any); ok {
					if c, hasC := rm["content"]; hasC {
						content = c
					} else {
						content = rm
					}
				} else {
					content = rep
				}
				where += fmt.Sprintf(" edit=L%d", edit.Line)
			}
			label := asString(d, "customType")
			if label == "" {
				label = "custom"
			}
			b.WriteString(taggedText(label, extractContentBlocks(content, where, warnings), where, logger))
		} else if (agent == "pi" && kind == "message") || (agent == "claude" && (kind == "user" || kind == "assistant" || kind == "system")) {
			msg := asMap(d, "message")
			role := asString(msg, "role")
			if role == "" {
				role = kind
			}
			if role != "user" && role != "assistant" && role != "custom" && role != "hookMessage" {
				continue
			}
			content, exists := msg["content"]
			if !exists {
				content = d["content"]
			}
			if edit, ok := edits[asString(d, "id")]; ok {
				rep, hasRep := edit.Data["replacement"]
				if !hasRep || rep == nil {
					continue
				}
				if rm, ok := rep.(map[string]any); ok {
					if c, hasC := rm["content"]; hasC {
						content = c
					} else {
						content = rm
					}
				} else {
					content = rep
				}
				where += fmt.Sprintf(" edit=L%d", edit.Line)
			}
			label := role
			if asBool(d, "isCompactSummary") {
				label = "summary"
			}
			b.WriteString(taggedText(label, extractContentBlocks(content, where, warnings), where, logger))
		}
	}
	return b.String()
}

func segmentSpan(group []SessionRow) string {
	minL, maxL := group[0].Line, group[0].Line
	for _, r := range group[1:] {
		if r.Line < minL {
			minL = r.Line
		}
		if r.Line > maxL {
			maxL = r.Line
		}
	}
	if minL == maxL {
		return fmt.Sprintf("L%d", minL)
	}
	return fmt.Sprintf("L%d-L%d", minL, maxL)
}

func renderSegmentsText(groups [][]SessionRow, agent string, warnings *[]string, logger *logx.Logger) string {
	type renderedSeg struct {
		group    []SessionRow
		body     string
		isLatest bool
	}
	var items []renderedSeg
	last := len(groups) - 1
	for idx, g := range groups {
		scope := "full"
		if idx == last {
			scope = "latest"
		}
		body := renderSessionRows(g, agent, scope, warnings, logger)
		if strings.TrimSpace(body) != "" {
			items = append(items, renderedSeg{group: g, body: body, isLatest: idx == last})
		}
	}
	var b strings.Builder
	for idx, item := range items {
		latestTag := ""
		if item.isLatest {
			latestTag = " latest"
		}
		fmt.Fprintf(&b, "[segment %d %s%s]\n\n%s", idx+1, segmentSpan(item.group), latestTag, item.body)
	}
	return b.String()
}

// resolveSessionRoots 根据 --root 或配置/环境变量返回待扫描的会话根目录列表。
func resolveSessionRoots(agent string, extra []string, configured []config.RootSpec) []string {
	if len(extra) > 0 {
		out := make([]string, 0, len(extra))
		for _, p := range extra {
			out = append(out, resolveAbsPath(p))
		}
		return out
	}
	specs := configured
	if len(specs) == 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		specs = config.DefaultRoots(home)
	}
	var out []string
	seen := map[string]bool{}
	for _, s := range specs {
		if s.Memory {
			continue
		}
		if agent != "" && s.Agent != agent {
			continue
		}
		abs := resolveAbsPath(s.Dir)
		key := canonicalFileKey(abs)
		if !seen[key] {
			seen[key] = true
			out = append(out, abs)
		}
	}
	return out
}

func latestDshSessionFiles(paths []string) []string {
	type bestItem struct {
		version int
		mtime   int64
		path    string
	}
	best := map[string]bestItem{}
	var others []string
	for _, p := range paths {
		m := reDshBaseFile.FindStringSubmatch(filepath.Base(p))
		if m == nil {
			others = append(others, p)
			continue
		}
		ver := 0
		if m[1] != "" {
			ver, _ = strconv.Atoi(m[1])
		}
		var mtime int64
		if info, err := os.Stat(p); err == nil {
			mtime = info.ModTime().UnixNano()
		}
		dirKey := canonicalFileKey(filepath.Dir(p))
		cur, exists := best[dirKey]
		if !exists || ver > cur.version || (ver == cur.version && mtime > cur.mtime) {
			best[dirKey] = bestItem{version: ver, mtime: mtime, path: p}
		}
	}
	out := make([]string, 0, len(others)+len(best))
	out = append(out, others...)
	for _, item := range best {
		out = append(out, item.path)
	}
	return out
}

func discoverSessionCandidates(agent string, extra []string, configured []config.RootSpec) []string {
	found := map[string]string{}
	for _, root := range resolveSessionRoots(agent, extra, configured) {
		info, err := os.Stat(root)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			abs := resolveAbsPath(root)
			found[canonicalFileKey(abs)] = abs
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				norm := strings.ToLower(filepath.ToSlash(p))
				name := d.Name()
				if strings.HasSuffix(norm, "/.system_generated/logs/chunks") {
					return filepath.SkipDir
				}
				if strings.Contains(norm, "/brain/") {
					if name == "tempmediaStorage" || name == "scratch" || name == "browser_sandbox" {
						return filepath.SkipDir
					}
					parentNorm := strings.ToLower(filepath.ToSlash(filepath.Dir(p)))
					if strings.HasSuffix(parentNorm, "/.system_generated") && strings.ToLower(name) != "logs" {
						return filepath.SkipDir
					}
				}
				return nil
			}
			lower := strings.ToLower(d.Name())
			if !strings.HasSuffix(lower, ".jsonl") && !strings.HasSuffix(lower, ".jsonl.zstd") {
				return nil
			}
			norm := strings.ToLower(filepath.ToSlash(p))
			if strings.Contains(norm, "/.system_generated/logs/chunks/") {
				return nil
			}
			if strings.HasSuffix(norm, "/.system_generated/logs/transcript.jsonl") {
				if fi, serr := os.Stat(filepath.Join(filepath.Dir(p), "transcript_full.jsonl")); serr == nil && !fi.IsDir() {
					return nil
				}
			}
			abs := resolveAbsPath(p)
			found[canonicalFileKey(abs)] = abs
			return nil
		})
	}

	paths := make([]string, 0, len(found))
	for _, p := range found {
		paths = append(paths, p)
	}
	paths = latestDshSessionFiles(paths)
	type timedPath struct {
		path  string
		mtime int64
	}
	timed := make([]timedPath, 0, len(paths))
	for _, p := range paths {
		var mt int64
		if info, err := os.Stat(p); err == nil {
			mt = info.ModTime().UnixNano()
		}
		timed = append(timed, timedPath{path: p, mtime: mt})
	}
	sort.Slice(timed, func(i, j int) bool {
		if timed[i].mtime != timed[j].mtime {
			return timed[i].mtime > timed[j].mtime
		}
		return timed[i].path < timed[j].path
	})
	out := make([]string, len(timed))
	for i, item := range timed {
		out[i] = item.path
	}
	return out
}

func readPrefixRows(path string, maxLines int) ([]SessionRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var reader io.Reader = f
	var zdec *zstd.Decoder
	if isZstdPath(path) {
		zdec, err = zstd.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer zdec.Close()
		reader = zdec
	}

	br := bufio.NewReaderSize(reader, 64*1024)
	var rows []SessionRow
	for n := 0; n < maxLines; n++ {
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 {
			clean := bytes.TrimSpace(bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf}))
			if len(clean) > 0 {
				var obj map[string]any
				if json.Unmarshal(clean, &obj) == nil && obj != nil {
					rows = append(rows, SessionRow{Line: n + 1, Data: obj})
				}
			}
		}
		if rerr != nil {
			// zstd 末帧未写完或 EOF：保留已解出的开头几行用于识别。
			break
		}
	}
	return rows, nil
}

func peekSession(path string, agyCache *AgyProjectCache) (*SessionItem, error) {
	rows, err := readPrefixRows(path, 40)
	if err != nil {
		return nil, err
	}
	agent, err := detectSessionAgent(rows)
	if err != nil {
		return nil, err
	}
	sid, cwd := sessionIdentity(rows, agent, path, agyCache)
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	item := &SessionItem{
		Agent:    agent,
		ID:       sid,
		Project:  cwd,
		Path:     path,
		Bytes:    info.Size(),
		Modified: info.ModTime().UTC().Format(time.RFC3339Nano),
	}
	if agent == "codex" {
		for _, r := range rows {
			if asString(r.Data, "type") == "session_meta" {
				if p := asMap(r.Data, "payload"); p != nil {
					item.Timestamp = asString(p, "timestamp")
					item.HistoryBase = asMap(p, "history_base")
				}
				break
			}
		}
		item.SegmentID = parseRolloutSegmentID(path)
	}
	return item, nil
}

func sessionKeys(source string) []string {
	raw := strings.TrimSpace(source)
	keys := []string{raw}
	if !strings.Contains(raw, "://") {
		return keys
	}
	u, err := url.Parse(raw)
	if err != nil {
		return keys
	}
	trimmedPath := strings.TrimRight(u.Path, "/")
	if decoded, err := url.PathUnescape(trimmedPath); err == nil {
		trimmedPath = decoded
	}
	if trimmedPath != "" {
		tail := trimmedPath
		if idx := strings.LastIndex(trimmedPath, "/"); idx >= 0 {
			tail = trimmedPath[idx+1:]
		}
		if tail != "" && tail != raw {
			keys = append(keys, tail)
		}
	}
	if strings.Trim(u.Path, "/") == "" && u.Host != "" {
		host := u.Host
		if decoded, err := url.PathUnescape(host); err == nil {
			host = decoded
		}
		exists := false
		for _, k := range keys {
			if k == host {
				exists = true
				break
			}
		}
		if !exists {
			keys = append(keys, host)
		}
	}
	return keys
}

func resolveSessionSource(source, agent string, extra []string, configured []config.RootSpec, exclude map[string]bool, before *float64, agyCache *AgyProjectCache) (string, error) {
	direct := expandUserHome(source)
	if fi, err := os.Stat(direct); err == nil && !fi.IsDir() {
		abs := resolveAbsPath(direct)
		if !exclude[canonicalFileKey(abs)] {
			return abs, nil
		}
	}

	// 协议链接带明确目标 Agent 时，先限定对应 Agent 加速定位；未命中再回退全量扫描。
	if agent == "" && len(extra) == 0 {
		lower := strings.ToLower(strings.TrimSpace(source))
		hint := ""
		switch {
		case strings.HasPrefix(lower, "conversation://"):
			hint = "antigravity"
		case strings.HasPrefix(lower, "codex://"):
			hint = "codex"
		}
		if hint != "" {
			if p, err := resolveSessionSource(source, hint, nil, configured, exclude, before, agyCache); err == nil {
				return p, nil
			}
		}
	}

	keys := sessionKeys(source)
	type matchedItem struct {
		path string
		info *SessionItem
	}
	var matches []matchedItem
	for _, p := range discoverSessionCandidates(agent, extra, configured) {
		if exclude[canonicalFileKey(p)] {
			continue
		}
		info, err := peekSession(p, agyCache)
		if err != nil {
			continue
		}
		if agent != "" && info.Agent != agent {
			continue
		}
		stem := fileStem(p)
		hit := false
		for _, key := range keys {
			if key == info.ID ||
				(info.SegmentID != "" && key == info.SegmentID) ||
				strings.Contains(stem, key) ||
				(info.Agent == "dsh" && strings.Contains(info.ID, key)) {
				hit = true
				break
			}
		}
		if hit {
			matches = append(matches, matchedItem{path: p, info: info})
		}
	}

	if len(matches) == 0 {
		return "", fmt.Errorf("Expected one session for %q, found 0", source)
	}
	if len(matches) == 1 {
		m := matches[0]
		if before != nil && m.info.Agent == "codex" {
			t := codexSegmentTime(m.path, m.info.Timestamp)
			if t >= *before {
				return "", fmt.Errorf("Expected one session for %q before %v, found 0: %s", source, *before, m.path)
			}
		}
		return m.path, nil
	}

	allCodex := true
	firstID := matches[0].info.ID
	allSameID := true
	for _, m := range matches {
		if m.info.Agent != "codex" {
			allCodex = false
			break
		}
		if m.info.ID != firstID {
			allSameID = false
			break
		}
	}
	if allCodex && allSameID {
		type scored struct {
			path  string
			ts    float64
			mtime int64
		}
		var items []scored
		for _, m := range matches {
			t := codexSegmentTime(m.path, m.info.Timestamp)
			if before != nil && t >= *before {
				continue
			}
			var mt int64
			if fi, err := os.Stat(m.path); err == nil {
				mt = fi.ModTime().UnixNano()
			}
			items = append(items, scored{path: m.path, ts: t, mtime: mt})
		}
		if len(items) == 0 {
			paths := make([]string, len(matches))
			for i, m := range matches {
				paths[i] = m.path
			}
			return "", fmt.Errorf("Expected one session for %q before %v, found 0: %s", source, *before, strings.Join(paths, ", "))
		}
		best := items[0]
		for _, item := range items[1:] {
			if item.ts > best.ts || (item.ts == best.ts && item.mtime > best.mtime) {
				best = item
			}
		}
		return best.path, nil
	}

	paths := make([]string, len(matches))
	for i, m := range matches {
		paths[i] = m.path
	}
	return "", fmt.Errorf("Expected one session for %q, found %d: %s", source, len(matches), strings.Join(paths, ", "))
}

// ListSessions 扫描本地 5 端历史会话目录，按修改时间倒序返回符合条件的候选列表。
func ListSessions(opts ListSessionsOptions, configured []config.RootSpec, logger *logx.Logger) (*ListSessionsResult, error) {
	if opts.Agent != "" && !isValidSessionAgent(opts.Agent) {
		return nil, fmt.Errorf("不支持的 Agent：%s（支持 codex/pi/claude/antigravity/dsh）", opts.Agent)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 20
	}
	agyCache := NewAgyProjectCache()
	items := make([]SessionItem, 0, limit)
	skipped := 0
	projFilter := strings.ToLower(strings.TrimSpace(opts.Project))

	for _, p := range discoverSessionCandidates(opts.Agent, opts.Roots, configured) {
		item, err := peekSession(p, agyCache)
		if err != nil {
			skipped++
			continue
		}
		if opts.Agent != "" && item.Agent != opts.Agent {
			continue
		}
		if projFilter != "" && !strings.Contains(strings.ToLower(item.Project), projFilter) {
			continue
		}
		items = append(items, *item)
		if len(items) >= limit {
			break
		}
	}
	sort.Slice(items, func(i, j int) bool {
		ti, _ := parseISOTimestamp(items[i].Modified)
		tj, _ := parseISOTimestamp(items[j].Modified)
		return ti > tj
	})
	if len(items) > limit {
		items = items[:limit]
	}
	if logger != nil {
		logger.Info("session.list.done", "列出本地历史会话候选完成", map[string]any{
			"agent":      opts.Agent,
			"project":    opts.Project,
			"limit":      limit,
			"count":      len(items),
			"unreadable": skipped,
		})
	}
	return &ListSessionsResult{
		Sessions:             items,
		UnreadableCandidates: skipped,
	}, nil
}

func codexHistory(path string, rows []SessionRow, warnings *[]string, searchRoots []string, configured []config.RootSpec, seen map[string]bool, agyCache *AgyProjectCache, logger *logx.Logger) ([]SessionRow, []string, error) {
	abs := resolveAbsPath(path)
	key := canonicalFileKey(abs)
	if seen == nil {
		seen = map[string]bool{}
	}
	if seen[key] {
		return nil, nil, fmt.Errorf("Cyclic Codex history_base: %s", abs)
	}
	seen[key] = true

	header, ok := findHeaderRow(rows, "session_meta")
	if !ok {
		return nil, nil, fmt.Errorf("Missing Codex session_meta in %s", abs)
	}
	payload := asMap(header.Data, "payload")
	sources := []string{abs}

	if baseRaw, exists := payload["history_base"]; exists && baseRaw != nil {
		base, ok := baseRaw.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("Invalid Codex history_base in %s", abs)
		}
		parentID, okID := base["thread_id"].(string)
		limit, okLimit := asStrictInt(base["end_byte_offset"])
		if !okID || parentID == "" || !okLimit || limit <= 0 {
			return nil, nil, fmt.Errorf("Codex history_base requires thread_id and positive end_byte_offset in %s", abs)
		}

		lookup := []string{filepath.Dir(abs)}
		if len(searchRoots) > 0 {
			lookup = append(lookup, searchRoots...)
		} else {
			lookup = append(lookup, resolveSessionRoots("codex", nil, configured)...)
		}
		currentID := asString(payload, "id")
		if currentID == "" {
			currentID = asString(payload, "session_id")
		}
		var before *float64
		if parentID == currentID {
			t := codexSegmentTime(abs, asString(payload, "timestamp"))
			before = &t
		}
		parentPath, err := resolveSessionSource(parentID, "codex", lookup, configured, seen, before, agyCache)
		if err != nil {
			if rawParent, rawErr := resolveSessionSource(parentID, "codex", lookup, configured, nil, nil, agyCache); rawErr == nil && seen[canonicalFileKey(rawParent)] {
				return nil, nil, fmt.Errorf("Cyclic Codex history_base: %s", rawParent)
			}
			return nil, nil, fmt.Errorf("Missing/ambiguous Codex history_base %s: %w", parentID, err)
		}
		parentRows, err := loadSessionRows(parentPath, warnings, limit, logger)
		if err != nil {
			return nil, nil, err
		}
		parentAgent, err := detectSessionAgent(parentRows)
		if err != nil || parentAgent != "codex" {
			return nil, nil, fmt.Errorf("Codex history_base identity mismatch: %s", parentPath)
		}
		parentSID, _ := sessionIdentity(parentRows, "codex", parentPath, agyCache)
		parentSegID := parseRolloutSegmentID(parentPath)
		if parentID != parentSID && (parentSegID == "" || parentID != parentSegID) {
			return nil, nil, fmt.Errorf("Codex history_base identity mismatch: %s", parentPath)
		}
		if logger != nil {
			logger.Info("session.history.follow", "追踪 Codex 父会话快照", map[string]any{
				"source":          abs,
				"parent":          parentPath,
				"end_byte_offset": limit,
			})
		}
		inherited, inheritedSources, err := codexHistory(parentPath, parentRows, warnings, searchRoots, configured, seen, agyCache, logger)
		if err != nil {
			return nil, nil, err
		}
		merged := make([]SessionRow, 0, len(inherited)+len(rows))
		merged = append(merged, header)
		for _, r := range inherited {
			if asString(r.Data, "type") != "session_meta" {
				merged = append(merged, r)
			}
		}
		for _, r := range rows {
			if r.Line != header.Line || r.SourceRef != header.SourceRef {
				merged = append(merged, r)
			}
		}
		rows = merged
		sources = append(inheritedSources, abs)
	}

	result := make([]SessionRow, len(rows))
	for i, r := range rows {
		ref := r.SourceRef
		if ref == "" {
			ref = fmt.Sprintf("%s:L%d", abs, r.Line)
		}
		result[i] = SessionRow{
			Line:      i + 1,
			Data:      r.Data,
			Raw:       r.Raw,
			SourceRef: ref,
		}
	}
	return result, sources, nil
}

func collectStrings(value any, out *[]string) {
	switch v := value.(type) {
	case string:
		*out = append(*out, v)
	case map[string]any:
		// 按键名排序保证确定性遍历顺序。
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			collectStrings(v[k], out)
		}
	case []any:
		for _, item := range v {
			collectStrings(item, out)
		}
	}
}

func exportPayloadsFromText(text string) []map[string]any {
	if !strings.Contains(text, ReadingMark) {
		return nil
	}
	var found []map[string]any
	type span struct{ start, end int }
	seenSpans := map[span]bool{}
	start := 0
	for start < len(text) {
		rel := strings.IndexByte(text[start:], '{')
		if rel < 0 {
			return found
		}
		brace := start + rel
		if !strings.Contains(text[brace:], ReadingMark) {
			return found
		}
		dec := json.NewDecoder(strings.NewReader(text[brace:]))
		var data any
		if err := dec.Decode(&data); err != nil {
			start = brace + 1
			continue
		}
		end := brace + int(dec.InputOffset())
		if end <= brace {
			start = brace + 1
			continue
		}
		sp := span{brace, end}
		if seenSpans[sp] {
			start = brace + 1
			continue
		}
		seenSpans[sp] = true
		ownMark := false
		if obj, ok := data.(map[string]any); ok {
			src := asString(obj, "source")
			reading := asString(obj, "reading")
			if src != "" && strings.Contains(reading, ReadingMark) {
				ownMark = true
				found = append(found, obj)
			}
		}
		marks := strings.Count(text[brace:end], ReadingMark)
		threshold := 0
		if ownMark {
			threshold = 1
		}
		if marks > threshold {
			start = brace + 1
		} else {
			start = end
		}
	}
	return found
}

func inlineNestedSources(text string) []map[string]any {
	var found []map[string]any
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") || !strings.Contains(line, "nested_session_source") {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil || obj == nil {
			continue
		}
		if src := asString(obj, "nested_session_source"); src != "" {
			found = append(found, map[string]any{
				"source":     src,
				"reading":    ReadingAdvice,
				"agent":      asString(obj, "agent"),
				"session_id": asString(obj, "session_id"),
			})
		}
	}
	return found
}

func looksLikeExportText(text string) bool {
	if len(reDialogueHeader.FindAllStringIndex(text, 2)) >= 2 {
		return true
	}
	return reSegmentHeader.MatchString(text)
}

func collectNestedRefs(rows []SessionRow) ([]map[string]any, []string) {
	var texts []string
	for _, r := range rows {
		collectStrings(r.Data, &texts)
	}
	var payloads []map[string]any
	var quotes []string
	seenKeys := map[string]bool{}
	for _, text := range texts {
		found := exportPayloadsFromText(text)
		found = append(found, inlineNestedSources(text)...)
		if len(found) > 0 {
			for _, p := range found {
				key := canonicalFileKey(asString(p, "source"))
				if seenKeys[key] {
					continue
				}
				seenKeys[key] = true
				payloads = append(payloads, p)
			}
		} else if looksLikeExportText(text) {
			quotes = append(quotes, text)
		}
	}
	return payloads, quotes
}

func descendantSources(info *ExportResult, out map[string]bool) {
	for _, child := range info.Nested {
		if child.Source != "" {
			out[canonicalFileKey(child.Source)] = true
		}
		descendantSources(child, out)
	}
}

func readNestedExport(payload map[string]any, opts ExportOptions, configured []config.RootSpec, seen map[string]bool, depth int, agyCache *AgyProjectCache, logger *logx.Logger) (*ExportResult, error) {
	src := expandUserHome(asString(payload, "source"))
	if fi, err := os.Stat(src); err == nil && !fi.IsDir() {
		childOpts := opts
		childOpts.Source = src
		childOpts.Agent = ""
		childOpts.Leaf = ""
		return exportSessionInternal(resolveAbsPath(src), childOpts, configured, seen, depth+1, agyCache, logger)
	}
	archived := expandUserHome(asString(payload, "full_file"))
	if archived == "" {
		return nil, fmt.Errorf("source missing: %s", src)
	}
	if fi, err := os.Stat(archived); err != nil || fi.IsDir() {
		return nil, fmt.Errorf("source missing: %s", src)
	}
	archivedAbs := resolveAbsPath(archived)
	childOpts := opts
	childOpts.Source = archivedAbs
	childOpts.Agent = ""
	childOpts.Leaf = ""
	res, err := exportSessionInternal(archivedAbs, childOpts, configured, seen, depth+1, agyCache, logger)
	if err == nil {
		return res, nil
	}
	if opts.Format != "text" {
		return nil, fmt.Errorf("previous export is not a session file: %s", archived)
	}
	if logger != nil {
		logger.Info("session.nested.reuse", "原会话文件缺失，复用历史导出文本", map[string]any{
			"source":    src,
			"full_file": archivedAbs,
		})
	}
	return &ExportResult{
		Source:    src,
		Agent:     asString(payload, "agent"),
		SessionID: asString(payload, "session_id"),
		Scope:     opts.Scope,
		Format:    "text",
		FullFile:  archivedAbs,
		Nested:    []*ExportResult{},
		Warnings:  []string{fmt.Sprintf("Original source missing; reused previous export %s", archivedAbs)},
	}, nil
}

func expandNestedExports(rows []SessionRow, opts ExportOptions, configured []config.RootSpec, seen map[string]bool, depth int, warnings *[]string, rendered string, agyCache *AgyProjectCache, logger *logx.Logger) ([]*ExportResult, []string) {
	payloads, quotes := collectNestedRefs(rows)
	if depth >= nestExportLimit && len(payloads) > 0 {
		*warnings = append(*warnings, "Nested session export limit reached; further sessions were not read.")
		payloads = nil
	}
	expanded := []*ExportResult{}
	done := map[string]bool{}
	for _, payload := range payloads {
		abs := resolveAbsPath(asString(payload, "source"))
		key := canonicalFileKey(abs)
		if done[key] {
			continue
		}
		if seen[key] {
			*warnings = append(*warnings, fmt.Sprintf("Nested session export was not read: %s: Cyclic nested session export: %s", abs, abs))
			done[key] = true
			continue
		}
		info, err := readNestedExport(payload, opts, configured, seen, depth, agyCache, logger)
		if err != nil {
			*warnings = append(*warnings, fmt.Sprintf("Nested session export was not read: %s: %v", abs, err))
			done[key] = true
			continue
		}
		if info.Source != "" {
			done[canonicalFileKey(info.Source)] = true
		} else {
			done[key] = true
		}
		descendantSources(info, done)
		expanded = append(expanded, info)
		for _, w := range info.Warnings {
			*warnings = append(*warnings, fmt.Sprintf("Nested %s: %s", info.Source, w))
		}
		if logger != nil {
			logger.Info("session.nested.follow", "已展开嵌套会话导出", map[string]any{
				"source":    info.Source,
				"records":   info.SelectedRecords,
				"full_file": info.FullFile,
			})
		}
	}
	if len(expanded) > 0 {
		*warnings = append(*warnings, fmt.Sprintf("Expanded %d nested session export(s); embedded copies may remain in the outer transcript.", len(expanded)))
	}

	covered := map[string]bool{}
	for _, info := range expanded {
		descendantSources(info, covered)
	}
	filtered := make([]*ExportResult, 0, len(expanded))
	for _, info := range expanded {
		if info.Source != "" && covered[canonicalFileKey(info.Source)] {
			continue
		}
		filtered = append(filtered, info)
	}
	expanded = filtered

	var bodies []string
	if opts.Format == "text" {
		for _, info := range expanded {
			if raw, err := os.ReadFile(info.FullFile); err == nil {
				bodies = append(bodies, string(raw))
			}
		}
	}
	var orphans []string
	visible := false
	for _, quote := range quotes {
		foundInBody := false
		for _, body := range bodies {
			if strings.Contains(body, quote) {
				foundInBody = true
				break
			}
		}
		if foundInBody {
			continue
		}
		if rendered != "" && strings.Contains(rendered, quote) {
			visible = true
			continue
		}
		orphans = append(orphans, quote)
	}
	if len(orphans) > 0 && opts.Format == "text" {
		*warnings = append(*warnings, "Nested session export text has no readable source; copied the embedded text into the text export.")
	} else if visible && len(expanded) == 0 {
		*warnings = append(*warnings, "Nested session export text has no readable source; it remains embedded.")
	}
	return expanded, orphans
}

func formatNestedTextBlock(info *ExportResult) string {
	meta, _ := json.Marshal(map[string]any{
		"nested_session_source": info.Source,
		"agent":                 info.Agent,
		"session_id":            info.SessionID,
	})
	body, _ := os.ReadFile(info.FullFile)
	return "[nested-session]\n" + string(meta) + "\n\n" + string(body)
}

func formatEmbeddedTextBlock(quote string) string {
	meta, _ := json.Marshal(map[string]any{
		"nested_session_source": nil,
		"embedded":              true,
	})
	return "[nested-session]\n" + string(meta) + "\n\n" + quote
}

func dedupeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ExportSession 按路径、ID、文件名片段或线程/会话链接定位会话并导出到单个完整 UTF-8 文件。
func ExportSession(opts ExportOptions, configured []config.RootSpec, logger *logx.Logger) (*ExportResult, error) {
	if strings.TrimSpace(opts.Source) == "" {
		return nil, errors.New("必须指定会话路径、ID 或链接")
	}
	if opts.Agent != "" && !isValidSessionAgent(opts.Agent) {
		return nil, fmt.Errorf("不支持的 Agent：%s（支持 codex/pi/claude/antigravity/dsh）", opts.Agent)
	}
	if opts.Scope == "" {
		opts.Scope = "latest"
	}
	if opts.Scope != "latest" && opts.Scope != "segments" && opts.Scope != "full" {
		return nil, fmt.Errorf("不支持的 scope：%s（支持 latest/segments/full）", opts.Scope)
	}
	if opts.Format == "" {
		opts.Format = "text"
	}
	if opts.Format != "text" && opts.Format != "raw" {
		return nil, fmt.Errorf("不支持的 format：%s（支持 text/raw）", opts.Format)
	}

	agyCache := NewAgyProjectCache()
	resolvedPath, err := resolveSessionSource(opts.Source, opts.Agent, opts.Roots, configured, nil, nil, agyCache)
	if err != nil {
		return nil, err
	}
	return exportSessionInternal(resolvedPath, opts, configured, nil, 0, agyCache, logger)
}

func exportSessionInternal(path string, opts ExportOptions, configured []config.RootSpec, parentSeen map[string]bool, nestDepth int, agyCache *AgyProjectCache, logger *logx.Logger) (*ExportResult, error) {
	abs := resolveAbsPath(path)
	seen := make(map[string]bool, len(parentSeen)+1)
	for k, v := range parentSeen {
		seen[k] = v
	}
	key := canonicalFileKey(abs)
	if seen[key] {
		return nil, fmt.Errorf("Cyclic nested session export: %s", abs)
	}
	seen[key] = true

	warnings := []string{}
	rows, err := loadSessionRows(abs, &warnings, 0, logger)
	if err != nil {
		return nil, err
	}
	actual, err := detectSessionAgent(rows)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	sourceBytes := fi.Size()
	if opts.Agent != "" && opts.Agent != actual {
		return nil, fmt.Errorf("Agent mismatch: requested %s, detected %s", opts.Agent, actual)
	}

	sid, project := sessionIdentity(rows, actual, abs, agyCache)
	sources := []string{abs}
	if actual == "codex" {
		hasHistoryBase := false
		for _, r := range rows {
			if asString(r.Data, "type") == "session_meta" {
				if p := asMap(r.Data, "payload"); p != nil && p["history_base"] != nil {
					hasHistoryBase = true
					break
				}
			}
		}
		if hasHistoryBase {
			rows, sources, err = codexHistory(abs, rows, &warnings, opts.Roots, configured, nil, agyCache, logger)
			if err != nil {
				return nil, err
			}
		}
	}

	sourceLegend := ""
	if opts.Format == "text" && len(sources) > 1 {
		aliases := make(map[string]string, len(sources))
		var legendBuf strings.Builder
		for idx, src := range sources {
			alias := fmt.Sprintf("F%d", idx+1)
			aliases[src] = alias
			fmt.Fprintf(&legendBuf, "[source %s] %s\n", alias, src)
		}
		legendBuf.WriteByte('\n')
		sourceLegend = legendBuf.String()

		compact := make([]SessionRow, len(rows))
		for i, r := range rows {
			where := r.SourceRef
			if where != "" {
				if idx := strings.LastIndex(where, ":L"); idx >= 0 {
					src := where[:idx]
					line := where[idx+2:]
					if alias, ok := aliases[src]; ok {
						where = fmt.Sprintf("%s:L%s", alias, line)
					}
				}
			}
			compact[i] = SessionRow{Line: r.Line, Data: r.Data, Raw: r.Raw, SourceRef: where}
		}
		rows = compact
	}

	var (
		groups   [][]SessionRow
		selected []SessionRow
	)
	if opts.Scope == "segments" {
		groups, err = splitSessionSegments(rows, actual, opts.Leaf, logger)
		if err != nil {
			return nil, err
		}
		seenLines := map[int]bool{}
		for _, g := range groups {
			for _, r := range g {
				if !seenLines[r.Line] {
					seenLines[r.Line] = true
					selected = append(selected, r)
				}
			}
		}
	} else {
		selected, err = selectSessionRows(rows, actual, opts.Scope, opts.Leaf, logger)
		if err != nil {
			return nil, err
		}
	}

	var data []byte
	if opts.Format == "raw" {
		sorted := make([]SessionRow, len(selected))
		copy(sorted, selected)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Line < sorted[j].Line })
		var rawBuf bytes.Buffer
		for _, r := range sorted {
			rawBuf.Write(r.Raw)
		}
		data = rawBuf.Bytes()
		selected = sorted
	} else {
		var text string
		if groups != nil {
			text = renderSegmentsText(groups, actual, &warnings, logger)
		} else {
			text = renderSessionRows(selected, actual, opts.Scope, &warnings, logger)
		}
		if text != "" {
			data = []byte(sourceLegend + text)
		}
	}

	rendered := ""
	if opts.Format == "text" {
		rendered = string(data)
	}
	nested, embedded := expandNestedExports(selected, opts, configured, seen, nestDepth, &warnings, rendered, agyCache, logger)
	if opts.Format == "text" && (len(nested) > 0 || len(embedded) > 0) {
		var parts []string
		for _, info := range nested {
			parts = append(parts, formatNestedTextBlock(info))
		}
		for _, quote := range embedded {
			parts = append(parts, formatEmbeddedTextBlock(quote))
		}
		data = append(data, []byte(strings.Join(parts, "\n"))...)
	}

	if opts.Format != "raw" && len(data) == 0 {
		return nil, errors.New("No readable conversation content; try --format raw")
	}

	baseDir := os.TempDir()
	if strings.TrimSpace(opts.OutputDir) != "" {
		baseDir = resolveAbsPath(opts.OutputDir)
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return nil, err
	}
	targetDir, err := os.MkdirTemp(baseDir, "load-agents-session-")
	if err != nil {
		return nil, err
	}
	fileName := "session.txt"
	if opts.Format == "raw" {
		fileName = "session.jsonl"
	}
	fullPath := filepath.Join(targetDir, fileName)
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		return nil, err
	}

	charCount := utf8.RuneCount(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}))
	info := &ExportResult{
		Source:          abs,
		Agent:           actual,
		SessionID:       sid,
		Project:         project,
		Scope:           opts.Scope,
		Format:          opts.Format,
		Sources:         sources,
		SourceBytes:     sourceBytes,
		SelectedRecords: len(selected),
		Bytes:           len(data),
		Characters:      charCount,
		Nested:          nested,
		FullFile:        fullPath,
		Warnings:        dedupeStrings(warnings),
		Reading:         ReadingAdvice,
	}
	if logger != nil {
		logger.Info("session.export.done", "导出历史会话完成", map[string]any{
			"agent":     actual,
			"session":   sid,
			"scope":     opts.Scope,
			"format":    opts.Format,
			"bytes":     len(data),
			"full_file": fullPath,
		})
	}
	return info, nil
}
