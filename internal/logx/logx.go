package logx

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Logger 将中文语义化结构日志追加写入本地 JSONL 文件，避免污染 CLI 标准输出。
type Logger struct {
	mu   sync.Mutex
	path string
}

// New 创建写入指定缓存目录 lpt.jsonl 的日志记录器。
func New(cacheDir string) *Logger {
	if strings.TrimSpace(cacheDir) == "" {
		return &Logger{}
	}
	return &Logger{path: filepath.Join(cacheDir, "lpt.jsonl")}
}

// MaskSecret 对密钥类敏感字符串做部分脱敏，保留少量前后缀便于排查。
func MaskSecret(secret string) string {
	s := strings.TrimSpace(secret)
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "***"
	}
	if len(s) <= 14 {
		return s[:3] + "***" + s[len(s)-3:]
	}
	return s[:8] + "***" + s[len(s)-4:]
}

// MaskSecrets 批量脱敏密钥列表。
func MaskSecrets(secrets []string) []string {
	out := make([]string, 0, len(secrets))
	for _, s := range secrets {
		out = append(out, MaskSecret(s))
	}
	return out
}

// Info 记录一条中文语义化结构日志。
func (l *Logger) Info(event, message string, fields map[string]any) {
	if l == nil || l.path == "" {
		return
	}
	record := map[string]any{
		"time":    time.Now().Format(time.RFC3339Nano),
		"pid":     os.Getpid(),
		"event":   event,
		"message": message,
	}
	for k, v := range fields {
		record[k] = v
	}
	data, err := json.Marshal(record)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "[lpt] 创建日志目录失败：%v\n", err)
		return
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[lpt] 打开日志文件失败：%v\n", err)
		return
	}
	defer f.Close()
	_, _ = f.Write(append(data, '\n'))
}
