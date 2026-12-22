package mem

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
	"github.com/klauspost/compress/zstd"
)

func TestTokenizeAndFoldLongCode(t *testing.T) {
	toks := Tokenize("修复 Antigravity 代理端口配置 camelCaseFunc", true)
	joined := strings.Join(toks, " ")
	for _, want := range []string{"代理", "端口", "antigravity", "camelcasefunc", "camel", "func"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("分词缺少预期词 %q，实际：%v", want, toks)
		}
	}

	var lines []string
	lines = append(lines, "说明开头", "```go")
	for i := 0; i < 30; i++ {
		if i == 15 {
			lines = append(lines, "needleKeyword := 42")
		} else {
			lines = append(lines, "fmt.Println(i)")
		}
	}
	lines = append(lines, "```", "说明结尾")
	folded := FoldLongCode(strings.Join(lines, "\n"), "needleKeyword", false)
	if !strings.Contains(folded, "代码块折叠") || !strings.Contains(folded, "needleKeyword := 42") {
		t.Fatalf("折叠结果未保留关键词上下文：\n%s", folded)
	}
}

func TestMultiAgentIndexSearchAndRead(t *testing.T) {
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	piDir := filepath.Join(tmp, "pi-sessions")
	dshDir := filepath.Join(tmp, "dsh-sessions", "--proj--", "dsh-1")
	memDir := filepath.Join(tmp, "codex-mem")
	for _, d := range []string{piDir, dshDir, memDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Pi JSONL
	piJSONL := strings.Join([]string{
		`{"type":"session","id":"pi-s1","cwd":"C:/work/demo"}`,
		`{"type":"message","id":"m1","timestamp":"2026-12-10T01:00:00Z","message":{"role":"user","content":"帮我排查欣缘接口超时问题"}}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-10T01:01:00Z","message":{"role":"assistant","content":[{"type":"text","text":"已定位到上游代理端口 30808 未开启"},{"type":"toolCall","id":"tc1","name":"run_command","arguments":{"cmd":"curl -x http://127.0.0.1:30808 https://example.com"}}]}}`,
	}, "\n")
	if err := os.WriteFile(filepath.Join(piDir, "s1.jsonl"), []byte(piJSONL), 0o644); err != nil {
		t.Fatal(err)
	}

	// DSH 多帧 zstd
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	f1 := enc.EncodeAll([]byte(`{"type":"session","id":"dsh-1","cwd":"C:/work/dsh","delegationDepth":0}`+"\n"), nil)
	f2 := enc.EncodeAll([]byte(`{"type":"user/message","seq":1,"time":1765328400000,"data":{"source":{"kind":"user"},"content":[{"type":"text","text":"测试量子纠缠检索词"}]}}`+"\n"), nil)
	enc.Close()
	if err := os.WriteFile(filepath.Join(dshDir, "session.v2.jsonl.zstd"), append(f1, f2...), 0o644); err != nil {
		t.Fatal(err)
	}

	// Markdown memory
	if err := os.WriteFile(filepath.Join(memDir, "notes.md"), []byte("# 2026-12-11\n记住优先走国内镜像 goproxy.cn\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.MemConfig{
		CacheDir:         cacheDir,
		ScanIntervalSec:  60,
		FirstScanWaitSec: 10,
		Roots: []config.RootSpec{
			{Agent: "pi", Dir: piDir},
			{Agent: "dsh", Dir: filepath.Join(tmp, "dsh-sessions")},
			{Agent: "codex", Dir: memDir, Memory: true},
		},
	}
	svc, err := OpenService(cfg, logx.New(cacheDir))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	if _, err := svc.SyncNow(false); err != nil {
		t.Fatalf("SyncNow 失败：%v", err)
	}

	// 检索中文 + Pi
	res, err := svc.Search(SearchOptions{Query: "欣缘接口超时", Agent: "pi"})
	if err != nil || len(res.Matches) == 0 {
		t.Fatalf("期望命中 Pi 中文会话，err=%v res=%+v", err, res)
	}

	// 读取正文
	page, err := svc.Read(ReadOptions{ID: res.Matches[0].ID, Around: 1})
	if err != nil || !strings.Contains(page.Text, "欣缘") {
		t.Fatalf("Read 失败或内容不符：err=%v page=%+v", err, page)
	}

	// 检索 DSH 多帧 zstd
	resDsh, err := svc.Search(SearchOptions{Query: "量子纠缠", Agent: "dsh"})
	if err != nil || len(resDsh.Matches) == 0 {
		t.Fatalf("期望命中 DSH zstd 会话，err=%v res=%+v", err, resDsh)
	}

	// 检索工具参数
	resTool, err := svc.Search(SearchOptions{Query: "30808", Kind: "tool", Tool: "run_command"})
	if err != nil || len(resTool.Matches) == 0 {
		t.Fatalf("期望命中工具调用记录，err=%v res=%+v", err, resTool)
	}

	// 检索记忆笔记
	resMem, err := svc.Search(SearchOptions{Query: "goproxy.cn", Kind: "memory"})
	if err != nil || len(resMem.Matches) == 0 {
		t.Fatalf("期望命中 Markdown 记忆，err=%v res=%+v", err, resMem)
	}

	// 验证 SyncNow(true) 重建后数据完整
	if _, err := svc.SyncNow(true); err != nil {
		t.Fatalf("SyncNow(rebuild) 失败：%v", err)
	}
	resAfter, err := svc.Search(SearchOptions{Query: "量子纠缠", Agent: "dsh"})
	if err != nil || len(resAfter.Matches) == 0 {
		t.Fatalf("重建后期望仍命中 DSH 会话，err=%v res=%+v", err, resAfter)
	}
}

func TestCodexLegacyNilMessageSkipped(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "codex.jsonl")
	content := strings.Join([]string{
		`{"type":"session_meta","payload":{"session_id":"c1","cwd":"C:/demo"}}`,
		`{"type":"event_msg","payload":{"type":"user_message"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","text":"有效回答"}}`,
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	docs, err := SessionDocuments("codex", path, "2026-12-15T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if strings.Contains(d.Body, "<nil>") {
			t.Fatalf("Codex legacy 空消息不应写出 <nil>：%q", d.Body)
		}
	}
	if len(docs) != 1 || !strings.Contains(docs[0].Body, "有效回答") {
		t.Fatalf("期望仅生成 1 条有效回答文档，实际：%+v", docs)
	}
}

func TestAcquireFileLockMutualExclusionAndStaleFile(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 模拟旧版本异常退出遗留的陈旧锁文件，新锁应直接接管而不阻塞。
	stalePath := filepath.Join(cacheDir, "daemon.lock")
	if err := os.WriteFile(stalePath, []byte(`{"pid":41436,"token":"stale","createdAt":"2026-12-17T09:31:58Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	release1, err := AcquireFileLock(cacheDir, "daemon", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("存在无人持有的遗留锁文件时应直接获取成功：%v", err)
	}

	if _, err := AcquireFileLock(cacheDir, "daemon", 80*time.Millisecond); !errors.Is(err, ErrLockBusy) {
		release1()
		t.Fatalf("持锁期间再次获取应返回 ErrLockBusy，实际：%v", err)
	}

	// 重复释放应保持幂等。
	release1()
	release1()

	release2, err := AcquireFileLock(cacheDir, "daemon", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("释放后再次获取锁失败：%v", err)
	}
	release2()
}
