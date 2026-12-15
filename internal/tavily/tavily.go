package tavily

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/cheng6563/litepowers/internal/config"
	"github.com/cheng6563/litepowers/internal/logx"
	"github.com/cheng6563/litepowers/internal/netx"
)

const (
	defaultSearchURL  = "https://api.tavily.com/search"
	defaultExtractURL = "https://api.tavily.com/extract"
)

// SearchRequest 定义 Tavily 网页检索参数。
type SearchRequest struct {
	Query             string // 检索查询词
	SearchDepth       string // basic 或 advanced
	MaxResults        int    // 返回条数（1-10）
	IncludeAnswer     bool   // 是否包含摘要回答
	IncludeRawContent bool   // 是否包含原始网页正文
	Topic             string // general 或 news
}

// Client 封装支持多 Key 轮询与统一代理的 Tavily API 客户端。
type Client struct {
	httpClient *http.Client
	keys       []string
	searchURL  string
	extractURL string
	logger     *logx.Logger
}

// NewClient 根据主配置构造 Tavily 客户端。
func NewClient(cfg *config.Config, logger *logx.Logger) (*Client, error) {
	httpClient, err := netx.NewHTTPClient(cfg.Network)
	if err != nil {
		return nil, err
	}
	return &Client{
		httpClient: httpClient,
		keys:       append([]string(nil), cfg.Tavily.Keys...),
		searchURL:  defaultSearchURL,
		extractURL: defaultExtractURL,
		logger:     logger,
	}, nil
}

// Search 调用 Tavily 搜索接口并返回原始 JSON 响应对象。
func (c *Client) Search(ctx context.Context, req SearchRequest) (map[string]any, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, errors.New("搜索关键词不能为空")
	}
	depth := strings.TrimSpace(req.SearchDepth)
	if depth == "" {
		depth = "basic"
	}
	if depth != "basic" && depth != "advanced" {
		return nil, fmt.Errorf("无效 depth=%q（仅支持 basic/advanced）", depth)
	}
	topic := strings.TrimSpace(req.Topic)
	if topic == "" {
		topic = "general"
	}
	if topic != "general" && topic != "news" {
		return nil, fmt.Errorf("无效 topic=%q（仅支持 general/news）", topic)
	}
	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = 5
	}
	if maxResults > 10 {
		return nil, fmt.Errorf("无效 max=%d（需在 1-10 之间）", maxResults)
	}
	payload := map[string]any{
		"query":               query,
		"search_depth":        depth,
		"max_results":         maxResults,
		"include_answer":      req.IncludeAnswer,
		"include_raw_content": req.IncludeRawContent,
		"topic":               topic,
	}
	c.logger.Info("tavily.search.start", "发起 Tavily 搜索请求", map[string]any{
		"query":  query,
		"depth":  depth,
		"max":    maxResults,
		"topic":  topic,
		"answer": req.IncludeAnswer,
		"raw":    req.IncludeRawContent,
	})
	return c.call(ctx, c.searchURL, payload)
}

// Extract 调用 Tavily 网页正文提取接口并返回原始 JSON 响应对象。
func (c *Client) Extract(ctx context.Context, urls []string) (map[string]any, error) {
	cleaned := make([]string, 0, len(urls))
	for _, u := range urls {
		if s := strings.TrimSpace(u); s != "" {
			cleaned = append(cleaned, s)
		}
	}
	if len(cleaned) == 0 {
		return nil, errors.New("至少需要提供一个 URL")
	}
	c.logger.Info("tavily.extract.start", "发起 Tavily 网页抓取请求", map[string]any{"urls": cleaned})
	return c.call(ctx, c.extractURL, map[string]any{"urls": cleaned})
}

func (c *Client) call(ctx context.Context, endpoint string, payload map[string]any) (map[string]any, error) {
	if len(c.keys) == 0 {
		return nil, errors.New("未配置 Tavily API Key：请在 lpt.toml 的 [tavily].keys 中填写，或设置 TAVILY_API_KEYS 环境变量")
	}
	start := rand.IntN(len(c.keys))
	var lastErr error
	for i := 0; i < len(c.keys); i++ {
		key := c.keys[(start+i)%len(c.keys)]
		bodyMap := make(map[string]any, len(payload)+1)
		for k, v := range payload {
			bodyMap[k] = v
		}
		bodyMap["api_key"] = key
		rawBody, err := json.Marshal(bodyMap)
		if err != nil {
			return nil, err
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		started := time.Now()
		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			c.logger.Info("tavily.request.error", "Tavily 网络请求失败", map[string]any{
				"endpoint":  endpoint,
				"key":       logx.MaskSecret(key),
				"elapsedMs": time.Since(started).Milliseconds(),
				"error":     err.Error(),
			})
			return nil, fmt.Errorf("请求 Tavily 失败：%w", err)
		}
		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("读取 Tavily 响应失败：%w", readErr)
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden ||
			resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == 432 {
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
			c.logger.Info("tavily.key.fallback", "Tavily 密钥受限，自动切换下一个密钥", map[string]any{
				"endpoint": endpoint,
				"key":      logx.MaskSecret(key),
				"status":   resp.StatusCode,
			})
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			c.logger.Info("tavily.response.error", "Tavily 接口返回错误状态", map[string]any{
				"endpoint": endpoint,
				"key":      logx.MaskSecret(key),
				"status":   resp.StatusCode,
				"body":     string(respBytes),
			})
			return nil, fmt.Errorf("Tavily 接口错误 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
		}
		var result map[string]any
		if err := json.Unmarshal(respBytes, &result); err != nil {
			return nil, fmt.Errorf("解析 Tavily JSON 响应失败：%w", err)
		}
		resultCount := 0
		if arr, ok := result["results"].([]any); ok {
			resultCount = len(arr)
		}
		c.logger.Info("tavily.request.ok", "Tavily 接口调用成功", map[string]any{
			"endpoint":  endpoint,
			"key":       logx.MaskSecret(key),
			"status":    resp.StatusCode,
			"results":   resultCount,
			"elapsedMs": time.Since(started).Milliseconds(),
		})
		return result, nil
	}
	return nil, fmt.Errorf("全部 Tavily 密钥均失败：%w", lastErr)
}
