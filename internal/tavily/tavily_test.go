package tavily

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
)

func TestSearchKeyFallback(t *testing.T) {
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		key, _ := body["api_key"].(string)
		seen[key]++
		if key == "tvly-bad-key-1111" {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"query":  body["query"],
			"answer": "ok",
		})
	}))
	defer srv.Close()

	cfg := &config.Config{
		Network: config.NetworkConfig{TimeoutSec: 5},
		Tavily:  config.TavilyConfig{Keys: []string{"tvly-bad-key-1111", "tvly-good-key-2222"}},
	}
	client, err := NewClient(cfg, logx.New(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	client.searchURL = srv.URL

	res, err := client.Search(context.Background(), SearchRequest{
		Query:         "golang sqlite fts5",
		IncludeAnswer: true,
	})
	if err != nil {
		t.Fatalf("期望故障切换成功，实际失败：%v", err)
	}
	if res["answer"] != "ok" {
		t.Fatalf("返回结果异常：%+v", res)
	}
	if seen["tvly-good-key-2222"] != 1 {
		t.Fatalf("期望命中有效密钥，实际记录：%+v", seen)
	}
}

func TestExtractValidation(t *testing.T) {
	cfg := &config.Config{
		Network: config.NetworkConfig{TimeoutSec: 5},
		Tavily:  config.TavilyConfig{Keys: []string{"tvly-good-key-2222"}},
	}
	client, err := NewClient(cfg, logx.New(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Extract(context.Background(), nil); err == nil {
		t.Fatal("预期空 URL 报错")
	}
}
