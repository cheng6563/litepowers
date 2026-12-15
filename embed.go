package litepowers

import "embed"

// EmbeddedAssets 内嵌主提示词、配置模板与通用技能资产，支持脱离仓库单二进制运行 lpt setup。
//
//go:embed prompts/AGENTS.powershell.md lpt.toml.example all:skills
var EmbeddedAssets embed.FS
