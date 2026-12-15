# litepowers

[![release](https://img.shields.io/github/v/release/cheng6563/litepowers)](https://github.com/cheng6563/litepowers/releases)

跨平台 Agent 轻量底座：单二进制工具箱 `lpt`、5 个通用方法论 Skills，以及 Windows PowerShell 全局主提示词。

> **交给任意 Agent 安装**：打开你的编码 Agent（如 Kiro、Claude Code、Codex、Pi、Antigravity、Cursor），把本仓库或本 README 交给它并说：
> **「帮我安装 litepowers，按 README 和 `lpt setup` 输出的指导完成配置。」**

---

## 快速安装

### 1. 获取 `lpt` 并加入 `PATH`

任选一种方式获取单二进制 `lpt`（内置主提示词与全部通用技能，支持脱离仓库独立运行）：

- **GitHub Release（推荐，零编译依赖）**：从 [Releases](https://github.com/cheng6563/litepowers/releases) 下载对应平台二进制（`windows/amd64`、`linux/amd64`、`linux/arm64`），重命名为 `lpt.exe` / `lpt` 并放入 `PATH` 目录（如 `~/.local/bin`）。
- **Go 安装**：`go install github.com/cheng6563/litepowers/cmd/lpt@latest`
- **源码构建**：
  - Windows：`go build -ldflags="-s -w" -o bin/lpt.exe ./cmd/lpt`
  - Linux：`CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/lpt ./cmd/lpt`

### 2. 配置代理与密钥（可选）

复制 [lpt.toml.example](lpt.toml.example) 为 `lpt.toml`（已加入 `.gitignore`），放到仓库根目录或 `lpt` 可执行文件同目录（亦可通过 `LPT_CONFIG` / `--config` 指定），按需填写 `[network].proxy` 与 `[tavily].keys`。

> 若未创建 `lpt.toml`，也可在下一步通过 `--proxy http://127.0.0.1:30808` 或系统环境变量 `HTTP_PROXY` / `HTTPS_PROXY` 传入代理。

### 3. 运行 `lpt setup`

```powershell
# 先预览计划（不写入、不安装）
lpt setup --dry-run

# 执行安装与通用资产导出（可加 --proxy 临时覆盖）
lpt setup
```

`lpt setup` 会自动完成以下跨工具通用步骤：
1. **补齐常用 CLI（Windows）**：未装 `scoop` 时自动走代理安装，并将同款代理持久化写入 `scoop config proxy`，再补齐缺失的 `ripgrep`（`rg`）、`fd`、`jq`、`python`（含 `python3` / `pip3`）。Linux/macOS 会跳过 Scoop 并提示按系统包管理器安装。
2. **部署通用技能**：将 5 个内置技能导出到 `~/.agents/skills/`（若检测到该目录已通过嵌套技能包托管则自动跳过，避免重复写入）。
3. **输出接入指引**：打印本机主提示词的绝对路径与安全删除守卫 Hook 命令，供第 4 步按当前 Agent 完成接入。

### 4. 按 `lpt setup` 指引接入当前 Agent

不同 Agent 读取全局提示词、技能与 Hook 的位置各不相同，`lpt setup` 不会篡改各工具私有配置，也不会写入 `~/.agents/AGENTS.md` 以避免重复加载。请按 `lpt setup` 输出的实际路径完成以下三项（或交给当前 Agent 自动完成）：

- **主提示词**（源文件：[prompts/AGENTS.powershell.md](prompts/AGENTS.powershell.md)，独立二进制运行由 `lpt setup` 输出导出路径）：
  仅软链、导入或合并到当前 Agent 读取的**唯一全局提示词文件**：
  - Kiro：`~/.kiro/steering/AGENTS.md`
  - Claude Code：在 `~/.claude/CLAUDE.md` 中使用 `@<主提示词路径>` 导入
  - Codex：`~/.codex/AGENTS.md`
  - Pi：`~/.pi/agent/AGENTS.md`
  - Antigravity：`~/.gemini/config/GEMINI.md`
  - DeepSeek Harness：`~/.dsh/AGENTS.md`
- **通用技能**：已落在 `~/.agents/skills/`；若当前 Agent 不原生扫描该目录（例如 Kiro 读 `~/.kiro/skills/`、Claude Code 读 `~/.claude/skills/`），将其软链或添加到对应全局技能目录。
- **安全删除守卫 Hook**：在当前 Agent 的 Shell / PowerShell / Bash `PreToolUse` 钩子中配置：
  - 通用（Claude 风格 JSON）：`<lpt绝对路径> hook safe-deletion`
  - Antigravity：`<lpt绝对路径> hook safe-deletion --agy`
- **可选 MCP**：如需 SSH / Docker 远端操作与传文件，可搭配 [cascade-mcp](https://github.com/cheng6563/cascade-mcp)。

---

## `lpt` 常用子命令

| 命令 | 作用 |
|---|---|
| `lpt setup [--dry-run] [--proxy ...]` | Windows 补齐 Scoop/代理/CLI 工具、导出通用技能到 `~/.agents/skills` 并输出接入指引 |
| `lpt trash <path...>` | 跨平台安全移入系统回收站（Windows / Linux / WSL） |
| `lpt worktree locate \| create \| verify \| remove` | 跨平台 Git worktree 定位、创建、归属校验与安全清理 |
| `lpt hook safe-deletion [--agy]` | PreToolUse 安全删除守卫（从 stdin 读取 JSON 并拦截高危删除命令） |
| `lpt tavily search \| extract` | 网页检索与正文抓取（统一走主配置代理与多 Key 轮询） |
| `lpt mem search \| read \| sessions \| export` | 跨 Agent（Pi / Codex / Claude / Antigravity / DSH）历史检索与旧会话上下文导出 |
| `lpt daemon status \| stop \| run` | 查看或控制按需懒启动的本地后台守护进程 |
| `lpt config path \| show` | 查看当前命中的 `lpt.toml` 路径与脱敏配置 |

---

## Skills

| Skill | 作用 |
|---|---|
| `systematic-debugging` | 对照业务期望、实际链路与关键样本定位根因，核实最小修复方向，再续接已授权修复 |
| `delegation` | 防主控带偏的独立审核、页面验证与隔离委派：直传需求原话、由子代理独立加载场景规则并按产物验收 |
| `code-as-spec` | 选择持久业务信息与项目规则的最小承载位置，维护有独立价值的业务文档 |
| `skill-authoring` | 创建与维护技能，把复杂操作封装为脚本，写明常用调用方式，按需评测与打包 |
| `git-worktrees` | 定位并锚定 worktree、创建前处理上级仓库忽略规则，防改动落错仓 |

---

## 验证

- `python3 scripts/validate.py`：检查技能元数据、本地链接、清单与发布工作流。
- `go test ./...`：运行 `lpt` 配置、回收站、worktree、安全删除守卫、安装器、Tavily、历史检索与守护进程单测。
- `python3 -B -m unittest discover -s skills/skill-authoring/tests`：运行技能校验、打包与评测测试。

## License

仓库默认采用 [MIT](LICENSE)。`skills/skill-authoring/` 沿用 [Apache License 2.0](skills/skill-authoring/LICENSE.txt)。
