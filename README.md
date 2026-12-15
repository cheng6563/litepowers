# litepowers

[![release](https://img.shields.io/github/v/release/cheng6563/litepowers)](https://github.com/cheng6563/litepowers/releases)

Windows PowerShell 主提示词、轻量通用方法论 Skill 集与跨平台单二进制工具箱 `lpt`。

## 主提示词与前置环境

主提示词位于 [prompts/AGENTS.powershell.md](prompts/AGENTS.powershell.md)，默认面向 Windows PowerShell 环境。使用前请先准备以下依赖：

- **命令行工具**：Windows 下可直接运行内置安装器 `lpt setup`（复用 `lpt.toml` 代理并将其持久化保存到 `scoop config proxy`）一键补齐 `scoop` 及 `ripgrep`（`rg`）、`fd`、`jq`、`python`（含 `python3` / `pip3`）；也可自行预装这些工具。
- **内置工具箱 `lpt`**：本仓库自带的 Go 单二进制 CLI（含按需懒启动 daemon），提供跨平台安全回收站（`lpt trash`，支持 Windows / Linux / WSL）、PreToolUse 安全删除守卫（`lpt hook safe-deletion`）、Windows 内置 Scoop 依赖安装器（`lpt setup`）、Tavily 检索抓取（`lpt tavily`）与跨 Agent 历史检索/旧会话上下文导出（`lpt mem search|read|sessions|export`）。
  - 安装/构建：Windows 运行 `go build -ldflags="-s -w" -o bin/lpt.exe ./cmd/lpt`，Linux 运行 `CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/lpt ./cmd/lpt`（或从 GitHub Release 下载预编译二进制，或 `go install github.com/cheng6563/litepowers/cmd/lpt@latest`），并将二进制所在目录加入 `PATH`。
  - 配置：复制 [lpt.toml.example](lpt.toml.example) 为项目根目录 `lpt.toml`（已加入 `.gitignore`；若通过 `go install` 或 Release 独立放置，可放在 `lpt` 可执行文件同目录，或通过 `LPT_CONFIG` / `--config` 指定），按需配置 `[network].proxy` 与 `[tavily].keys`。
- **MCP 服务**：
  - `cascade`（SSH/Docker 远端操作与传文件）：<https://github.com/cheng6563/cascade-mcp>
- **本地网络代理**：主提示词默认本地代理监听在 `127.0.0.1:30808`（并附带 Docker Hub 镜像反代约定），请保证该端口可用，或按实际环境修改。

## Skills

| Skill | 作用 |
|-------|------|
| `systematic-debugging` | 对照业务期望、实际链路与关键样本定位根因，核实最小修复方向，再续接已授权修复 |
| `delegation` | 防主控带偏的独立审核、页面验证与隔离委派：直传需求原话、由子代理独立加载场景规则并按产物验收 |
| `code-as-spec` | 选择持久业务信息与项目规则的最小承载位置，维护有独立价值的业务文档 |
| `skill-authoring` | 创建与维护技能，把复杂操作封装为脚本，写明常用调用方式，按需评测与打包 |
| `git-worktrees` | 定位并锚定 worktree、创建前处理上级仓库忽略规则，防改动落错仓 |

## 安装与使用

- **主提示词**：将 [prompts/AGENTS.powershell.md](prompts/AGENTS.powershell.md) 链接或合并到目标 Agent 的全局提示词文件（如 `AGENTS.md` / `GEMINI.md` / `CLAUDE.md`）。
- **Skills**：将 `skills/` 下各目录软链到对应 Agent 的用户级技能目录，或通过 `gh skill install cheng6563/litepowers <skill> --scope user` 安装。

## 验证

- `python3 scripts/validate.py`：检查技能元数据、本地链接、清单与发布工作流。
- `go test ./...`：运行 `lpt` 配置、回收站、安全删除守卫、Scoop 安装器、Tavily、历史检索与守护进程单测。
- `python3 -m unittest discover -s skills/skill-authoring/tests`：运行技能校验、打包与评测测试。
- worktree 脚本回归见 [脚本回归测试说明](tests/README.md)。

## License

仓库默认采用 [MIT](LICENSE)。`skills/skill-authoring/` 沿用 [Apache License 2.0](skills/skill-authoring/LICENSE.txt)。
