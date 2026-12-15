package mem

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

func writeJSONLRows(t *testing.T, path string, rows []any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for _, r := range rows {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func compressZstdFrame(t *testing.T, data []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(data, nil)
}

func readExportText(t *testing.T, res *ExportResult) string {
	t.Helper()
	raw, err := os.ReadFile(res.FullFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestPiCompactionBranchEditsAndV1(t *testing.T) {
	tmp := t.TempDir()

	// 1. Pi v3：保留前缀、分支选择、仅保留最新 compaction 摘要、context_edit 替换与删除、custom_message
	piPath := filepath.Join(tmp, "pi-v3.jsonl")
	writeJSONLRows(t, piPath, []any{
		map[string]any{"type": "session", "version": 3, "id": "pi-v3-id", "cwd": "/proj/pi"},
		map[string]any{"type": "message", "id": "m1", "parentId": nil, "message": map[string]any{"role": "user", "content": "old dropped"}},
		map[string]any{"type": "compaction", "id": "c1", "parentId": "m1", "firstKeptEntryId": "m1", "summary": "earlier summary"},
		map[string]any{"type": "message", "id": "m2", "parentId": "c1", "message": map[string]any{"role": "user", "content": "kept user"}},
		map[string]any{"type": "message", "id": "sys1", "parentId": "m2", "message": map[string]any{"role": "system", "content": "hidden system"}},
		map[string]any{"type": "message", "id": "m3", "parentId": "sys1", "message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "secret"},
			map[string]any{"type": "text", "text": "kept assistant"},
			map[string]any{"type": "toolCall", "name": "bash"},
		}}},
		map[string]any{"type": "compaction", "id": "c2", "parentId": "m3", "firstKeptEntryId": "m2", "summary": "latest summary"},
		map[string]any{"type": "custom_message", "id": "cm1", "parentId": "c2", "customType": "note", "content": "orig custom"},
		map[string]any{"type": "message", "id": "m4", "parentId": "cm1", "message": map[string]any{"role": "user", "content": "after compact"}},
		map[string]any{"type": "context_edit", "id": "e1", "parentId": "m4", "targetId": "m2", "replacement": map[string]any{"content": "edited user"}},
		map[string]any{"type": "context_edit", "id": "e2", "parentId": "e1", "targetId": "cm1", "replacement": nil},
		// 另一条旁支，不传 --leaf 时主链以最后持久节点为准，但这里挂在 e2 后面做主链结尾
		map[string]any{"type": "message", "id": "m5", "parentId": "e2", "message": map[string]any{"role": "assistant", "content": "final answer"}},
	})

	res, err := ExportSession(ExportOptions{Source: piPath, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Pi latest 导出失败：%v", err)
	}
	text := readExportText(t, res)
	if !strings.Contains(text, "[summary L7]\nlatest summary") {
		t.Fatalf("缺少最新摘要：%s", text)
	}
	if strings.Contains(text, "old dropped") || strings.Contains(text, "earlier summary") || strings.Contains(text, "hidden system") || strings.Contains(text, "secret") || strings.Contains(text, "orig custom") {
		t.Fatalf("不应出现已裁剪/编辑删掉/隐藏内容：%s", text)
	}
	if !strings.Contains(text, "[user L4 edit=L10]\nedited user") || !strings.Contains(text, "final answer") {
		t.Fatalf("context_edit 或后续消息缺失：%s", text)
	}

	// segments 保留早先丢弃代并标记 latest
	segRes, err := ExportSession(ExportOptions{Source: piPath, Scope: "segments", OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Pi segments 失败：%v", err)
	}
	segText := readExportText(t, segRes)
	if !strings.Contains(segText, "old dropped") || !strings.Contains(segText, "earlier summary") || !strings.Contains(segText, "latest]") {
		t.Fatalf("Pi segments 输出不完整：%s", segText)
	}

	// raw 保留原字节（含 edited 前的 kept user）
	rawRes, err := ExportSession(ExportOptions{Source: piPath, Format: "raw", OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Pi raw 失败：%v", err)
	}
	rawText := readExportText(t, rawRes)
	if !strings.Contains(rawText, "kept user") {
		t.Fatalf("raw 应保留原始记录字节：%s", rawText)
	}

	// 指定 --leaf 到 m3（在 c2 之前，只能看到 c1）
	leafRes, err := ExportSession(ExportOptions{Source: piPath, Leaf: "m3", OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Pi --leaf 失败：%v", err)
	}
	leafText := readExportText(t, leafRes)
	if !strings.Contains(leafText, "earlier summary") || strings.Contains(leafText, "latest summary") {
		t.Fatalf("Pi --leaf 视图不符：%s", leafText)
	}

	// 2. Pi v1 线性压缩与 --leaf 报错
	v1Path := filepath.Join(tmp, "pi-v1.jsonl")
	writeJSONLRows(t, v1Path, []any{
		map[string]any{"type": "session", "version": 1, "id": "pi-v1"},
		map[string]any{"type": "message", "message": map[string]any{"role": "user", "content": "v1 old"}},
		map[string]any{"type": "message", "message": map[string]any{"role": "user", "content": "v1 kept"}},
		map[string]any{"type": "compaction", "firstKeptEntryIndex": 2, "summary": "v1 sum"},
		map[string]any{"type": "message", "message": map[string]any{"role": "assistant", "content": "v1 after"}},
	})
	v1Res, err := ExportSession(ExportOptions{Source: v1Path, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Pi v1 导出失败：%v", err)
	}
	v1Text := readExportText(t, v1Res)
	if strings.Contains(v1Text, "v1 old") || !strings.Contains(v1Text, "v1 kept") || !strings.Contains(v1Text, "v1 sum") || !strings.Contains(v1Text, "v1 after") {
		t.Fatalf("Pi v1 输出不符：%s", v1Text)
	}
	if _, err := ExportSession(ExportOptions{Source: v1Path, Leaf: "x", OutputDir: tmp}, nil, nil); err == nil {
		t.Fatal("Pi v1 传入 --leaf 应报错")
	}

	// 3. 缺失 firstKeptEntryId 报错
	badPi := filepath.Join(tmp, "pi-bad.jsonl")
	writeJSONLRows(t, badPi, []any{
		map[string]any{"type": "session", "version": 3, "id": "pi-bad"},
		map[string]any{"type": "compaction", "id": "c1", "parentId": nil, "firstKeptEntryId": "missing", "summary": "s"},
	})
	if _, err := ExportSession(ExportOptions{Source: badPi, OutputDir: tmp}, nil, nil); err == nil {
		t.Fatal("Pi 缺失 firstKeptEntryId 应报错")
	}
}

func TestClaudeCompactionBranchesAndSegments(t *testing.T) {
	tmp := t.TempDir()
	p := filepath.Join(tmp, "claude.jsonl")
	writeJSONLRows(t, p, []any{
		map[string]any{"sessionId": "cl-1", "cwd": "/proj/cl", "uuid": "u1", "parentUuid": nil, "type": "user", "message": map[string]any{"role": "user", "content": "old turn"}},
		map[string]any{"sessionId": "cl-1", "uuid": "a1", "parentUuid": "u1", "type": "assistant", "message": map[string]any{"role": "assistant", "content": "old reply"}},
		// 旁支，不应进入主链 segments
		map[string]any{"sessionId": "cl-1", "uuid": "br1", "parentUuid": "u1", "type": "user", "message": map[string]any{"role": "user", "content": "other branch"}},
		map[string]any{"sessionId": "cl-1", "uuid": "sc1", "parentUuid": "a1", "isSidechain": true, "type": "user", "message": map[string]any{"role": "user", "content": "sidechain msg"}},
		map[string]any{"sessionId": "cl-1", "uuid": "u2", "parentUuid": "a1", "type": "user", "message": map[string]any{"role": "user", "content": "kept head"}},
		map[string]any{"sessionId": "cl-1", "uuid": "a2", "parentUuid": "u2", "type": "assistant", "message": map[string]any{"role": "assistant", "content": "kept tail"}},
		map[string]any{
			"sessionId": "cl-1", "uuid": "cb1", "parentUuid": "a2", "type": "system", "subtype": "compact_boundary",
			"compactMetadata": map[string]any{
				"preservedSegment": map[string]any{"headUuid": "u2", "tailUuid": "a2", "anchorUuid": "sum1"},
			},
		},
		map[string]any{"sessionId": "cl-1", "uuid": "sum1", "parentUuid": "cb1", "isCompactSummary": true, "type": "user", "message": map[string]any{"role": "user", "content": "compact summary"}},
		// 后续消息直接挂在 anchor 上，需要拼接到 kept tail 之后
		map[string]any{"sessionId": "cl-1", "uuid": "u3", "parentUuid": "sum1", "type": "user", "message": map[string]any{"role": "user", "content": "after compact"}},
	})

	res, err := ExportSession(ExportOptions{Source: p, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Claude latest 失败：%v", err)
	}
	text := readExportText(t, res)
	if strings.Contains(text, "old turn") || strings.Contains(text, "other branch") || strings.Contains(text, "sidechain msg") {
		t.Fatalf("Claude latest 包含多余内容：%s", text)
	}
	idxSum := strings.Index(text, "[summary L8]\ncompact summary")
	idxHead := strings.Index(text, "[user L5]\nkept head")
	idxAfter := strings.Index(text, "[user L9]\nafter compact")
	if idxSum < 0 || idxHead <= idxSum || idxAfter <= idxHead {
		t.Fatalf("Claude 虚拟父链重建顺序异常：%s", text)
	}

	// segments 保留主链早期消息，但不包含旁支 other branch 或 sidechain
	segRes, err := ExportSession(ExportOptions{Source: p, Scope: "segments", OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Claude segments 失败：%v", err)
	}
	segText := readExportText(t, segRes)
	if !strings.Contains(segText, "old turn") || strings.Contains(segText, "other branch") || strings.Contains(segText, "sidechain msg") {
		t.Fatalf("Claude segments 旁支过滤异常：%s", segText)
	}
}

func TestCodexCompactionDedupRollbackAndPaginatedHistory(t *testing.T) {
	tmp := t.TempDir()

	// 1. Codex 三渠道去重、AGENTS 指令省略、replacement_history + legacy compaction
	cPath := filepath.Join(tmp, "codex-dedup.jsonl")
	instrUser := "# AGENTS.md instructions for repo\n<INSTRUCTIONS>\nsecret rules\n</INSTRUCTIONS>\nreal question"
	writeJSONLRows(t, cPath, []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": "cx-1", "cwd": "/proj/cx"}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "turn_started"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": instrUser}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "message", "role": "user", "content": instrUser}}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": instrUser}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": "hello"}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "agent_message", "message": "hello"}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "agent_message", "message": "only event reply"}},
	})
	res, err := ExportSession(ExportOptions{Source: cPath, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Codex 导出失败：%v", err)
	}
	text := readExportText(t, res)
	if strings.Contains(text, "secret rules") {
		t.Fatalf("未省略 AGENTS.md 指令块：%s", text)
	}
	if strings.Count(text, "real question") != 1 || strings.Count(text, "hello") != 1 || strings.Count(text, "only event reply") != 1 {
		t.Fatalf("Codex 三渠道去重异常：%s", text)
	}

	// 2. Codex 回滚拒绝 latest，要求 full
	rbPath := filepath.Join(tmp, "codex-rb.jsonl")
	writeJSONLRows(t, rbPath, []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": "cx-rb"}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "thread_rolled_back"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": "hi"}},
	})
	if _, err := ExportSession(ExportOptions{Source: rbPath, OutputDir: tmp}, nil, nil); err == nil {
		t.Fatal("Codex rollback 在 latest 下应报错")
	}
	if _, err := ExportSession(ExportOptions{Source: rbPath, Scope: "full", OutputDir: tmp}, nil, nil); err != nil {
		t.Fatalf("Codex rollback 在 full 下应成功：%v", err)
	}

	// 3. Codex 分页分叉 history_base 字节边界 + 同 ID 多段链定位
	segDir := filepath.Join(tmp, "codex-chain")
	parentPath := filepath.Join(segDir, "rollout-2026-01-01T10-00-00-thread-main_segA.jsonl")
	writeJSONLRows(t, parentPath, []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": "thread-main", "timestamp": "2026-01-01T10:00:00Z", "cwd": "/proj"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": "parent before fork"}},
	})
	parentPrefixBytes, err := os.ReadFile(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	prefixLen := len(parentPrefixBytes)
	// 追加分叉后父会话新消息（子会话不应看到）
	extraLine, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": "parent AFTER fork"}})
	if err := os.WriteFile(parentPath, append(parentPrefixBytes, append(extraLine, '\n')...), 0o644); err != nil {
		t.Fatal(err)
	}

	childPath := filepath.Join(segDir, "rollout-2026-01-01T11-00-00-thread-main_segB.jsonl")
	writeJSONLRows(t, childPath, []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{
			"id": "thread-main", "timestamp": "2026-01-01T11:00:00Z", "cwd": "/proj",
			"history_base": map[string]any{"thread_id": "thread-main", "end_byte_offset": prefixLen},
		}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": "child reply"}},
	})

	// 通过 codex://threads/thread-main 自动选中最新段并拼接父快照
	chainRes, err := ExportSession(ExportOptions{Source: "codex://threads/thread-main", Roots: []string{segDir}, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Codex 多段链导出失败：%v", err)
	}
	chainText := readExportText(t, chainRes)
	if !strings.Contains(chainText, "[source F1]") || !strings.Contains(chainText, "[source F2]") {
		t.Fatalf("多文件导出缺少 source legend：%s", chainText)
	}
	if !strings.Contains(chainText, "parent before fork") || strings.Contains(chainText, "parent AFTER fork") || !strings.Contains(chainText, "child reply") {
		t.Fatalf("Codex history_base 前缀拼接异常：%s", chainText)
	}
	if len(chainRes.Sources) != 2 {
		t.Fatalf("期望 2 个来源文件，实际 %v", chainRes.Sources)
	}
}

func TestAntigravityDiscoveryProjectAndExport(t *testing.T) {
	tmp := t.TempDir()
	agyRoot := filepath.Join(tmp, ".gemini", "antigravity")
	convID := "11111111-2222-3333-4444-555555555555"
	logsDir := filepath.Join(agyRoot, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(filepath.Join(logsDir, "chunks"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 创建 conversation_summaries.db
	dbPath := filepath.Join(agyRoot, "conversation_summaries.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, workspace_uris TEXT);
		INSERT INTO conversation_summaries VALUES (?, '["file:///C:/work/my-app"]');`, convID)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	fullLog := filepath.Join(logsDir, "transcript_full.jsonl")
	compactLog := filepath.Join(logsDir, "transcript.jsonl")
	chunkLog := filepath.Join(logsDir, "chunks", "001.jsonl")
	writeJSONLRows(t, fullLog, []any{
		map[string]any{"step_index": 1, "type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "<USER_REQUEST>\n帮我修一下\n</USER_REQUEST>", "media": []any{map[string]any{"mime": "image/png"}}},
		map[string]any{"step_index": 2, "type": "GENERIC", "source": "SYSTEM", "content": "tool detail"},
		map[string]any{"step_index": 3, "type": "PLANNER_RESPONSE", "source": "MODEL", "content": "已修复完成"},
	})
	writeJSONLRows(t, compactLog, []any{
		map[string]any{"step_index": 1, "type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "compact duplicate"},
	})
	writeJSONLRows(t, chunkLog, []any{
		map[string]any{"step_index": 1, "type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "chunk ignored"},
	})

	listRes, err := ListSessions(ListSessionsOptions{Agent: "antigravity", Roots: []string{filepath.Join(agyRoot, "brain")}}, nil, nil)
	if err != nil {
		t.Fatalf("Antigravity list 失败：%v", err)
	}
	if len(listRes.Sessions) != 1 || listRes.Sessions[0].ID != convID || listRes.Sessions[0].Project != "C:/work/my-app" {
		t.Fatalf("Antigravity 发现或项目解析不符：%+v", listRes.Sessions)
	}

	// 通过 conversation://<id> 链接导出
	expRes, err := ExportSession(ExportOptions{Source: "conversation://" + convID, Roots: []string{filepath.Join(agyRoot, "brain")}, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Antigravity conversation:// 导出失败：%v", err)
	}
	text := readExportText(t, expRes)
	if !strings.Contains(text, "帮我修一下") || !strings.Contains(text, "[attachment: L1;") || !strings.Contains(text, "已修复完成") || strings.Contains(text, "tool detail") {
		t.Fatalf("Antigravity 文本导出不符：%s", text)
	}
	if len(expRes.Warnings) == 0 {
		t.Fatalf("带 media 附件应产生警告")
	}
}

func TestDshSurfaceReplayZstdTruncatedAndVersionPick(t *testing.T) {
	tmp := t.TempDir()
	sessDir := filepath.Join(tmp, "dsh-sessions", "--proj--", "dsh-sess-1")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// v1 旧版本文件（不应被选中）
	v1Path := filepath.Join(sessDir, "session.v1.jsonl")
	writeJSONLRows(t, v1Path, []any{
		map[string]any{"type": "session", "id": "dsh-sess-1", "cwd": "/proj/dsh", "version": 1, "delegationDepth": 0},
		map[string]any{"type": "user/message", "seq": 1, "surfaceOp": "append", "data": map[string]any{"source": map[string]any{"kind": "user"}, "content": "old v1"}},
	})

	// v4 多帧 zstd + 末尾未写完截断帧
	frame1Rows := []any{
		map[string]any{"type": "session", "id": "dsh-sess-1", "cwd": "/proj/dsh", "version": 4, "delegationDepth": 0, "agentPreset": "default"},
		map[string]any{"type": "user/message", "seq": 1, "surfaceOp": "append", "data": map[string]any{"source": map[string]any{"kind": "agent-instructions"}, "content": "injected ignored"}},
		map[string]any{"type": "user/message", "seq": 2, "surfaceOp": "append", "data": map[string]any{"source": map[string]any{"kind": "user"}, "content": "first ask"}},
		map[string]any{"type": "assistant/message", "seq": 3, "surfaceOp": "append", "data": map[string]any{"message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "first ans"}}}}},
	}
	frame2Rows := []any{
		map[string]any{"type": "user/message", "seq": 4, "surfaceOp": map[string]any{"op": "replace", "startSeq": 2, "endSeq": 3}, "data": map[string]any{
			"source":  map[string]any{"kind": "compact-basic"},
			"content": "<compacted-summary>dsh summary text</compacted-summary>",
		}},
		map[string]any{"type": "user/message", "seq": 5, "surfaceOp": "append", "data": map[string]any{"source": map[string]any{"kind": "user"}, "content": "follow up"}},
	}
	toBytes := func(rows []any) []byte {
		var buf bytes.Buffer
		for _, r := range rows {
			b, _ := json.Marshal(r)
			buf.Write(b)
			buf.WriteByte('\n')
		}
		return buf.Bytes()
	}
	f1 := compressZstdFrame(t, toBytes(frame1Rows))
	f2 := compressZstdFrame(t, toBytes(frame2Rows))
	f3Full := compressZstdFrame(t, []byte(`{"type":"user/message","seq":6,"surfaceOp":"append","data":{"source":{"kind":"user"},"content":"truncated"}}`+"\n"))
	f3Trunc := f3Full[:len(f3Full)/2]

	v4Path := filepath.Join(sessDir, "session.v4.jsonl.zstd")
	var multi bytes.Buffer
	multi.Write(f1)
	multi.Write(f2)
	multi.Write(f3Trunc)
	if err := os.WriteFile(v4Path, multi.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	// 故意把 v1 mtime 设晚一点，确认仍按版本号最大选 v4
	later := time.Now().Add(time.Minute)
	_ = os.Chtimes(v1Path, later, later)

	listRes, err := ListSessions(ListSessionsOptions{Agent: "dsh", Roots: []string{filepath.Join(tmp, "dsh-sessions")}}, nil, nil)
	if err != nil {
		t.Fatalf("DSH list 失败：%v", err)
	}
	if len(listRes.Sessions) != 1 || filepath.Base(listRes.Sessions[0].Path) != "session.v4.jsonl.zstd" {
		t.Fatalf("DSH 应选中最高版本 v4：%+v", listRes.Sessions)
	}

	expRes, err := ExportSession(ExportOptions{Source: "dsh-sess-1", Roots: []string{filepath.Join(tmp, "dsh-sessions")}, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("DSH latest 导出失败：%v", err)
	}
	text := readExportText(t, expRes)
	if strings.Contains(text, "injected ignored") || strings.Contains(text, "first ask") || !strings.Contains(text, "[summary L5]\ndsh summary text") || !strings.Contains(text, "follow up") {
		t.Fatalf("DSH surfaceOp 重放不符：%s", text)
	}
	foundTruncWarn := false
	for _, w := range expRes.Warnings {
		if strings.Contains(w, "Skipped unfinished zstd frame 3") {
			foundTruncWarn = true
		}
	}
	if !foundTruncWarn {
		t.Fatalf("DSH 截断末帧应输出告警，实际：%v", expRes.Warnings)
	}

	// segments 保留被替换掉的 first ask / first ans
	segRes, err := ExportSession(ExportOptions{Source: v4Path, Scope: "segments", OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("DSH segments 失败：%v", err)
	}
	segText := readExportText(t, segRes)
	if !strings.Contains(segText, "first ask") || !strings.Contains(segText, "dsh summary text") {
		t.Fatalf("DSH segments 缺少被替换历史：%s", segText)
	}

	// 坏 surface range 报错要求 full
	badDsh := filepath.Join(tmp, "bad-dsh.jsonl")
	writeJSONLRows(t, badDsh, []any{
		map[string]any{"type": "session", "id": "dsh-bad", "version": 4, "delegationDepth": 0},
		map[string]any{"type": "user/message", "seq": 2, "surfaceOp": map[string]any{"op": "replace", "startSeq": 99, "endSeq": 100}, "data": map[string]any{"source": map[string]any{"kind": "compact-basic"}, "content": "s"}},
	})
	if _, err := ExportSession(ExportOptions{Source: badDsh, OutputDir: tmp}, nil, nil); err == nil {
		t.Fatal("DSH 坏 surfaceOp 区间在 latest 下应报错")
	}
}

func TestNestedExportCycleLimitAndOrphanQuote(t *testing.T) {
	tmp := t.TempDir()

	// 子会话
	childPath := filepath.Join(tmp, "child.jsonl")
	writeJSONLRows(t, childPath, []any{
		map[string]any{"type": "session", "version": 3, "id": "child-id"},
		map[string]any{"type": "message", "id": "c1", "parentId": nil, "message": map[string]any{"role": "user", "content": "from child session"}},
	})
	childExport, err := ExportSession(ExportOptions{Source: childPath, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	childPayloadJSON, _ := json.Marshal(childExport)

	// 父会话工具输出中引用了子会话的导出 JSON，以及一段无源的孤立导出文本
	parentPath := filepath.Join(tmp, "parent.jsonl")
	orphanQuote := "[user L2]\norphan question\n\n[assistant L3]\norphan answer\n\n"
	writeJSONLRows(t, parentPath, []any{
		map[string]any{"type": "session", "version": 3, "id": "parent-id"},
		map[string]any{"type": "message", "id": "p1", "parentId": nil, "message": map[string]any{"role": "user", "content": "load previous"}},
		map[string]any{"type": "message", "id": "p2", "parentId": "p1", "message": map[string]any{"role": "toolResult", "content": string(childPayloadJSON)}},
		map[string]any{"type": "message", "id": "p3", "parentId": "p2", "message": map[string]any{"role": "toolResult", "content": orphanQuote}},
		map[string]any{"type": "message", "id": "p4", "parentId": "p3", "message": map[string]any{"role": "assistant", "content": "done"}},
	})

	parentExport, err := ExportSession(ExportOptions{Source: parentPath, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("嵌套导出失败：%v", err)
	}
	text := readExportText(t, parentExport)
	if len(parentExport.Nested) != 1 || parentExport.Nested[0].SessionID != "child-id" {
		t.Fatalf("期望展开 1 个嵌套子会话，实际 %+v", parentExport.Nested)
	}
	if !strings.Contains(text, "from child session") || !strings.Contains(text, "orphan question") {
		t.Fatalf("嵌套正文或孤立内嵌文本未拼入：%s", text)
	}

	// 循环嵌套：A 引用 B，B 引用 A，不死循环且产出告警
	cycA := filepath.Join(tmp, "cycA.jsonl")
	cycB := filepath.Join(tmp, "cycB.jsonl")
	refB, _ := json.Marshal(map[string]any{"source": cycB, "reading": ReadingAdvice})
	refA, _ := json.Marshal(map[string]any{"source": cycA, "reading": ReadingAdvice})
	writeJSONLRows(t, cycA, []any{
		map[string]any{"type": "session", "version": 3, "id": "cycA"},
		map[string]any{"type": "message", "id": "a1", "parentId": nil, "message": map[string]any{"role": "user", "content": string(refB)}},
	})
	writeJSONLRows(t, cycB, []any{
		map[string]any{"type": "session", "version": 3, "id": "cycB"},
		map[string]any{"type": "message", "id": "b1", "parentId": nil, "message": map[string]any{"role": "user", "content": string(refA)}},
	})
	cycRes, err := ExportSession(ExportOptions{Source: cycA, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("循环嵌套应告警而非崩溃：%v", err)
	}
	hasCycleWarn := false
	for _, w := range cycRes.Warnings {
		if strings.Contains(w, "Cyclic nested session export") {
			hasCycleWarn = true
		}
	}
	if !hasCycleWarn {
		t.Fatalf("循环嵌套缺少告警：%v", cycRes.Warnings)
	}
}

func TestRawExactBytesAndUnfinishedTailLine(t *testing.T) {
	tmp := t.TempDir()
	// 1. BOM + CRLF + 空行 + 末尾无换行符在 raw full 下原样保留
	rawPath := filepath.Join(tmp, "exact.jsonl")
	content := "\xef\xbb\xbf{\"type\":\"session\",\"version\":3,\"id\":\"raw-1\"}\r\n\r\n{\"type\":\"message\",\"id\":\"m1\",\"parentId\":null,\"message\":{\"role\":\"user\",\"content\":\"你好\"}}"
	if err := os.WriteFile(rawPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	rawRes, err := ExportSession(ExportOptions{Source: rawPath, Scope: "full", Format: "raw", OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("raw full 失败：%v", err)
	}
	gotRaw, err := os.ReadFile(rawRes.FullFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotRaw) != content {
		t.Fatalf("raw full 字节未原样保留：\ngot:  %q\nwant: %q", string(gotRaw), content)
	}

	// 2. 末尾未写完行告警，中间损坏行报错
	tailPath := filepath.Join(tmp, "partial-tail.jsonl")
	partial := "{\"type\":\"session\",\"version\":3,\"id\":\"tail-1\"}\n{\"type\":\"message\",\"id\":\"m1\",\"parentId\":null,\"message\":{\"role\":\"user\",\"content\":\"ok\"}}\n{\"broken"
	if err := os.WriteFile(tailPath, []byte(partial), 0o644); err != nil {
		t.Fatal(err)
	}
	tailRes, err := ExportSession(ExportOptions{Source: tailPath, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("末尾未完结行应告警跳过：%v", err)
	}
	if len(tailRes.Warnings) == 0 || !strings.Contains(tailRes.Warnings[0], "Skipped unfinished final line") {
		t.Fatalf("缺少末尾未完结行告警：%v", tailRes.Warnings)
	}

	midBadPath := filepath.Join(tmp, "mid-bad.jsonl")
	midBad := "{\"type\":\"session\",\"version\":3,\"id\":\"mid-1\"}\n{bad-json\n{\"type\":\"message\",\"id\":\"m1\",\"parentId\":null,\"message\":{\"role\":\"user\",\"content\":\"ok\"}}\n"
	if err := os.WriteFile(midBadPath, []byte(midBad), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportSession(ExportOptions{Source: midBadPath, OutputDir: tmp}, nil, nil); err == nil {
		t.Fatal("中间损坏行必须报错")
	}
}

func TestAmbiguousIDWrongAgentMissingSourceReuseAndSiblings(t *testing.T) {
	tmp := t.TempDir()

	// 1. 同名歧义 ID 报错（非 Codex 同 ID 分段）
	dupDir := filepath.Join(tmp, "dup")
	p1 := filepath.Join(dupDir, "a.jsonl")
	p2 := filepath.Join(dupDir, "b.jsonl")
	writeJSONLRows(t, p1, []any{
		map[string]any{"type": "session", "version": 3, "id": "shared-id"},
		map[string]any{"type": "message", "id": "m1", "parentId": nil, "message": map[string]any{"role": "user", "content": "one"}},
	})
	writeJSONLRows(t, p2, []any{
		map[string]any{"type": "session", "version": 3, "id": "shared-id"},
		map[string]any{"type": "message", "id": "m1", "parentId": nil, "message": map[string]any{"role": "user", "content": "two"}},
	})
	if _, err := ExportSession(ExportOptions{Source: "shared-id", Roots: []string{dupDir}, OutputDir: tmp}, nil, nil); err == nil {
		t.Fatal("歧义 Pi ID 应报错")
	}

	// 2. 错误 --agent 报错
	if _, err := ExportSession(ExportOptions{Source: p1, Agent: "codex", OutputDir: tmp}, nil, nil); err == nil {
		t.Fatal("指定错误 --agent 应报错")
	}

	// 3. 缺失源文件的嵌套导出，复用已存在的历史导出文本并告警
	vanishSrc := filepath.Join(tmp, "vanish.jsonl")
	writeJSONLRows(t, vanishSrc, []any{
		map[string]any{"type": "session", "version": 3, "id": "vanish-id"},
		map[string]any{"type": "message", "id": "v1", "parentId": nil, "message": map[string]any{"role": "user", "content": "archived body"}},
	})
	vanishExport, err := ExportSession(ExportOptions{Source: vanishSrc, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(vanishSrc); err != nil {
		t.Fatal(err)
	}
	vanishPayload, _ := json.Marshal(vanishExport)

	// 4. 同深度两个兄弟嵌套（一个有效源，一个缺失源复用历史导出）
	sib2 := filepath.Join(tmp, "sib2.jsonl")
	writeJSONLRows(t, sib2, []any{
		map[string]any{"type": "session", "version": 3, "id": "sib2-id"},
		map[string]any{"type": "message", "id": "s1", "parentId": nil, "message": map[string]any{"role": "user", "content": "sibling two body"}},
	})
	sib2Payload, _ := json.Marshal(map[string]any{"source": sib2, "reading": ReadingAdvice})

	outer := filepath.Join(tmp, "outer.jsonl")
	writeJSONLRows(t, outer, []any{
		map[string]any{"type": "session", "version": 3, "id": "outer-id"},
		map[string]any{"type": "message", "id": "o1", "parentId": nil, "message": map[string]any{"role": "user", "content": "combine both"}},
		map[string]any{"type": "message", "id": "o2", "parentId": "o1", "message": map[string]any{"role": "toolResult", "content": string(vanishPayload)}},
		map[string]any{"type": "message", "id": "o3", "parentId": "o2", "message": map[string]any{"role": "toolResult", "content": string(sib2Payload)}},
	})
	outerRes, err := ExportSession(ExportOptions{Source: outer, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("兄弟嵌套导出失败：%v", err)
	}
	if len(outerRes.Nested) != 2 {
		t.Fatalf("期望展开 2 个兄弟嵌套，实际 %d", len(outerRes.Nested))
	}
	outerText := readExportText(t, outerRes)
	if !strings.Contains(outerText, "archived body") || !strings.Contains(outerText, "sibling two body") {
		t.Fatalf("兄弟嵌套正文缺失：%s", outerText)
	}
}

func TestHighRiskCompactionChainNestLimitAndEnvRoots(t *testing.T) {
	tmp := t.TempDir()

	// 1. Codex replacement_history 后接 legacy compacted：仅保留前置嵌套 user 消息 + legacy summary + 后续消息
	mixPath := filepath.Join(tmp, "codex-mix.jsonl")
	writeJSONLRows(t, mixPath, []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": "cx-mix"}},
		map[string]any{"type": "compacted", "payload": map[string]any{
			"replacement_history": []any{
				map[string]any{"type": "message", "role": "user", "content": "nested user kept"},
				map[string]any{"type": "message", "role": "assistant", "content": "nested assistant dropped"},
			},
		}},
		map[string]any{"type": "compacted", "payload": map[string]any{"message": "legacy summary body"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": "after legacy"}},
	})
	mixRes, err := ExportSession(ExportOptions{Source: mixPath, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Codex replacement+legacy 导出失败：%v", err)
	}
	mixText := readExportText(t, mixRes)
	if !strings.Contains(mixText, "nested user kept") || strings.Contains(mixText, "nested assistant dropped") || !strings.Contains(mixText, "legacy summary body") || !strings.Contains(mixText, "after legacy") {
		t.Fatalf("Codex replacement+legacy 输出不符：%s", mixText)
	}

	// 2. Codex 3 段链（通过 segment_id 的 history_base）+ 非法字节边界 & 循环 history_base 报错
	chainDir := filepath.Join(tmp, "codex-3seg")
	s1 := filepath.Join(chainDir, "rollout-2026-01-01T10-00-00-main_seg1.jsonl")
	writeJSONLRows(t, s1, []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{"id": "main", "timestamp": "2026-01-01T10:00:00Z"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": "turn one"}},
	})
	s1Bytes, _ := os.ReadFile(s1)
	s2 := filepath.Join(chainDir, "rollout-2026-01-01T11-00-00-main_seg2.jsonl")
	writeJSONLRows(t, s2, []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{
			"id": "main", "timestamp": "2026-01-01T11:00:00Z",
			"history_base": map[string]any{"thread_id": "seg1", "end_byte_offset": len(s1Bytes)},
		}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": "turn two"}},
	})
	s2Bytes, _ := os.ReadFile(s2)
	s3 := filepath.Join(chainDir, "rollout-2026-01-01T12-00-00-main_seg3.jsonl")
	writeJSONLRows(t, s3, []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{
			"id": "main", "timestamp": "2026-01-01T12:00:00Z",
			"history_base": map[string]any{"thread_id": "seg2", "end_byte_offset": len(s2Bytes)},
		}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": "turn three"}},
	})
	res3, err := ExportSession(ExportOptions{Source: s3, Roots: []string{chainDir}, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Codex 3 段链失败：%v", err)
	}
	text3 := readExportText(t, res3)
	if len(res3.Sources) != 3 || !strings.Contains(text3, "turn one") || !strings.Contains(text3, "turn two") || !strings.Contains(text3, "turn three") {
		t.Fatalf("Codex 3 段链输出异常：sources=%v text=%s", res3.Sources, text3)
	}
	badBound := filepath.Join(chainDir, "rollout-2026-01-01T13-00-00-bad_segBad.jsonl")
	writeJSONLRows(t, badBound, []any{
		map[string]any{"type": "session_meta", "payload": map[string]any{
			"id":           "bad",
			"history_base": map[string]any{"thread_id": "seg1", "end_byte_offset": len(s1Bytes) - 3},
		}},
	})
	if _, err := ExportSession(ExportOptions{Source: badBound, Roots: []string{chainDir}, OutputDir: tmp}, nil, nil); err == nil {
		t.Fatal("非法字节边界应报错")
	}

	// 3. Claude preservedMessages（allUuids）+ 旁支自带 compact_boundary 隔离
	clPath := filepath.Join(tmp, "claude-pm.jsonl")
	writeJSONLRows(t, clPath, []any{
		map[string]any{"sessionId": "cl-pm", "uuid": "u1", "parentUuid": nil, "type": "user", "message": map[string]any{"role": "user", "content": "root msg"}},
		// 旁支及旁支压缩边界，不应渗入主链 segments
		map[string]any{"sessionId": "cl-pm", "uuid": "b1", "parentUuid": "u1", "type": "user", "message": map[string]any{"role": "user", "content": "side branch msg"}},
		map[string]any{
			"sessionId": "cl-pm", "uuid": "bcb", "parentUuid": "b1", "type": "system", "subtype": "compact_boundary",
			"compactMetadata": map[string]any{"preservedMessages": map[string]any{"uuids": []any{"b1"}, "anchorUuid": "bsum"}},
		},
		map[string]any{"sessionId": "cl-pm", "uuid": "bsum", "parentUuid": "bcb", "isCompactSummary": true, "type": "user", "message": map[string]any{"role": "user", "content": "side branch summary"}},
		// 主链
		map[string]any{"sessionId": "cl-pm", "uuid": "u2", "parentUuid": "u1", "type": "user", "message": map[string]any{"role": "user", "content": "main kept"}},
		map[string]any{
			"sessionId": "cl-pm", "uuid": "mcb", "parentUuid": "u2", "type": "system", "subtype": "compact_boundary",
			"compactMetadata": map[string]any{"preservedMessages": map[string]any{"allUuids": []any{"u2"}, "anchorUuid": "msum"}},
		},
		map[string]any{"sessionId": "cl-pm", "uuid": "msum", "parentUuid": "mcb", "isCompactSummary": true, "type": "user", "message": map[string]any{"role": "user", "content": "main summary"}},
		map[string]any{"sessionId": "cl-pm", "uuid": "u3", "parentUuid": "msum", "type": "user", "message": map[string]any{"role": "user", "content": "main after"}},
	})
	clSeg, err := ExportSession(ExportOptions{Source: clPath, Scope: "segments", OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("Claude preservedMessages segments 失败：%v", err)
	}
	clText := readExportText(t, clSeg)
	if !strings.Contains(clText, "root msg") || !strings.Contains(clText, "main kept") || !strings.Contains(clText, "main summary") || strings.Contains(clText, "side branch") {
		t.Fatalf("Claude 旁支隔离异常：%s", clText)
	}

	// 4. 嵌套深度上限（nestExportLimit=8）告警 + --format raw 保持外层原字节
	var prevFile string
	for depth := 0; depth <= nestExportLimit+1; depth++ {
		f := filepath.Join(tmp, "nest-"+string(rune('a'+depth))+".jsonl")
		content := "leaf text"
		if prevFile != "" {
			ref, _ := json.Marshal(map[string]any{"source": prevFile, "reading": ReadingAdvice})
			content = string(ref)
		}
		writeJSONLRows(t, f, []any{
			map[string]any{"type": "session", "version": 3, "id": "nest-" + string(rune('a'+depth))},
			map[string]any{"type": "message", "id": "m1", "parentId": nil, "message": map[string]any{"role": "user", "content": content}},
		})
		prevFile = f
	}
	limRes, err := ExportSession(ExportOptions{Source: prevFile, OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("深层嵌套导出失败：%v", err)
	}
	foundLimit := false
	for _, w := range limRes.Warnings {
		if strings.Contains(w, "Nested session export limit reached") {
			foundLimit = true
		}
	}
	if !foundLimit {
		t.Fatalf("超过嵌套上限应告警：%v", limRes.Warnings)
	}
	rawOuterRes, err := ExportSession(ExportOptions{Source: prevFile, Scope: "full", Format: "raw", OutputDir: tmp}, nil, nil)
	if err != nil {
		t.Fatalf("嵌套 raw 导出失败：%v", err)
	}
	origOuterBytes, _ := os.ReadFile(prevFile)
	gotOuterBytes, _ := os.ReadFile(rawOuterRes.FullFile)
	if !bytes.Equal(origOuterBytes, gotOuterBytes) || len(rawOuterRes.Nested) != 1 {
		t.Fatalf("raw 嵌套导出不应篡改外层原字节且需返回 nested")
	}

	// 5. 5 端环境变量覆盖 + uriToProjectPath UNC 与跨平台盘符
	envPiDir := filepath.Join(tmp, "env-pi")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", envPiDir)
	envPiFile := filepath.Join(envPiDir, "env-sess.jsonl")
	writeJSONLRows(t, envPiFile, []any{
		map[string]any{"type": "session", "version": 3, "id": "env-pi-1", "cwd": "/env/proj"},
		map[string]any{"type": "message", "id": "m1", "parentId": nil, "message": map[string]any{"role": "user", "content": "via env"}},
	})
	envList, err := ListSessions(ListSessionsOptions{Agent: "pi"}, nil, nil)
	if err != nil || len(envList.Sessions) != 1 || envList.Sessions[0].ID != "env-pi-1" {
		t.Fatalf("环境变量 PI_CODING_AGENT_SESSION_DIR 未生效：err=%v list=%+v", err, envList)
	}
	if got := uriToProjectPath("file://fileserver/share/repo"); got != "//fileserver/share/repo" {
		t.Fatalf("UNC URI 解析异常：%q", got)
	}
	if got := uriToProjectPath("file:///c:/work/app"); got != "C:/work/app" {
		t.Fatalf("盘符 URI 解析异常：%q", got)
	}
}
