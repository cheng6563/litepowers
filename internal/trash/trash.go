package trash

import "github.com/cheng6563/litepowers/internal/logx"

// ItemResult 记录单个路径移入回收站的结果。
type ItemResult struct {
	Path     string `json:"path"`      // 原始或规范化后的目标路径
	OK       bool   `json:"ok"`        // 是否移入成功
	ExitCode int    `json:"exit_code"` // 0 成功，1 移动失败，2 参数无效，3 后端异常
	Message  string `json:"message"`   // 中文结果说明
}

// BatchResult 汇总一批路径的回收站移动结果。
type BatchResult struct {
	ExitCode int          `json:"exit_code"`         // 整批退出码（优先报告 3，其次 1/2）
	Results  []ItemResult `json:"results"`           // 各路径明细
	Message  string       `json:"message,omitempty"` // 顶层错误说明
}

func outcome(path string, code int, message string) ItemResult {
	return ItemResult{Path: path, OK: code == 0, ExitCode: code, Message: message}
}

func summarize(results []ItemResult) BatchResult {
	batch := BatchResult{Results: results}
	for _, r := range results {
		if r.ExitCode == 3 {
			batch.ExitCode = 3
			return batch
		}
		if !r.OK && batch.ExitCode == 0 {
			batch.ExitCode = r.ExitCode
		}
	}
	return batch
}

// Move 将一组路径安全移入当前系统的原生回收站，并记录中文语义日志。
func Move(paths []string, logger *logx.Logger) BatchResult {
	logger.Info("trash.start", "开始移入回收站", map[string]any{"paths": paths})
	if len(paths) == 0 {
		res := BatchResult{ExitCode: 2, Message: "至少需要提供一个路径参数"}
		logger.Info("trash.invalid", "回收站参数为空", map[string]any{"exit_code": res.ExitCode})
		return res
	}
	res := movePlatform(paths, logger)
	succeeded := 0
	for _, r := range res.Results {
		if r.OK {
			succeeded++
		}
	}
	logger.Info("trash.done", "移入回收站处理完成", map[string]any{
		"total":     len(paths),
		"succeeded": succeeded,
		"failed":    len(paths) - succeeded,
		"exit_code": res.ExitCode,
	})
	return res
}
