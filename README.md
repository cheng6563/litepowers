# litepowers

[![release](https://img.shields.io/github/v/release/cheng6563/litepowers)](https://github.com/cheng6563/litepowers/releases)

Agent 轻量底座：单二进制工具箱 `lpt`（工具本身支持跨平台）、5 个通用方法论 Skills，以及面向 Windows 原生 PowerShell 的全局主提示词（[prompts/AGENTS.powershell.md](prompts/AGENTS.powershell.md)）。

> **一键交给 Agent 安装或更新**：在 Windows 原生 PowerShell 环境中把本仓库或本 README 交给当前 Agent，直接说 **「帮我安装这个 litepowers」** 或 **「帮我更新这个 litepowers」** 即可。

---

## 安装与接入指南（面向 Agent 与人类）

### 前置条件

执行安装前请先核对以下环境要求，不满足时先向用户确认并处理后再继续：

- **Windows 原生 PowerShell**：仅适用于 Windows，且 Agent 须直接运行在原生 PowerShell（`pwsh` 或 `powershell.exe`）环境中；**禁止在 Git Bash 中套壳调用 PowerShell**。
- **本地翻墙代理（30808 端口）**：本机须已启动可用的翻墙代理并暴露 `127.0.0.1:30808`（`http://127.0.0.1:30808`），后续下载二进制、安装 Scoop 与拉取依赖均通过该代理进行。

当收到类似「帮我安装这个 litepowers」的指令时，请按以下顺序自动完成基础环境、工具、主提示词与 Skills 的安装和接入，**始终依据当前 Agent 自身的全局配置规范定位目标路径**，不要硬编码或修改其他无关 Agent 的目录。

### 1. 安装 `lpt` 并加入 `PATH`

`lpt` 内置主提示词与全部通用 Skills，可脱离仓库独立运行。任选一种方式获取并放到 `PATH` 目录（如 `~/.local/bin`，若不在 `PATH` 中则一并加入）：

- **GitHub Release（推荐，零编译依赖）**：从 [Releases](https://github.com/cheng6563/litepowers/releases) 下载 `windows/amd64` 二进制，命名为 `lpt.exe`。
- **Go 安装**：`go install github.com/cheng6563/litepowers/cmd/lpt@latest`
- **源码构建**（在仓库根目录执行）：

  ```powershell
  $version = (Get-Content -Raw .claude-plugin/plugin.json | ConvertFrom-Json).version
  go build -ldflags="-s -w -X main.Version=v$version" -o bin/lpt.exe ./cmd/lpt
  ```

### 2. 配置代理与联网搜索密钥

复制 [lpt.toml.example](lpt.toml.example) 为 `lpt.toml`（放到仓库根目录或 `lpt` 同目录，也可用 `LPT_CONFIG` / `--config` 指定），将 `[network].proxy` 设为 `http://127.0.0.1:30808`。

**检查当前平台联网搜索能力**：
- 先检查当前 Agent 平台是否自带可用的原生联网搜索工具；如果已具备原生搜索，则无需额外配置搜索工具。
- 如果当前平台**没有**原生联网搜索能力，`lpt` 已内置支持多 Key 随机轮询与故障切换的 `lpt tavily` 工具（走统一代理，无需额外安装外部搜索 MCP）：引导用户前往 [Tavily](https://app.tavily.com/) 申请 API Key（支持填写多个免费 Key 自动轮询），填入 `lpt.toml` 的 `[tavily].keys` 中。

> 若暂未创建 `lpt.toml`，也可在下一步通过 `--proxy http://127.0.0.1:30808` 或环境变量 `HTTP_PROXY` / `HTTPS_PROXY` 传入代理。

### 3. 补齐基础工具并导出通用资产

安装和更新都先预览。执行写入前，检查目标目录中与[内置技能](#skills)同名的目录。`lpt setup` 会覆盖旧文件并清理多余文件。发现自有技能、本地改动或归属不明时，先保留现场并向用户确认。

```powershell
# 先预览计划（不写入、不安装）
lpt setup --dry-run --proxy http://127.0.0.1:30808

# 执行安装与通用资产导出（已配置 lpt.toml 时可省略 --proxy）
lpt setup --proxy http://127.0.0.1:30808
```

`lpt setup` 会自动完成（如需程序化读取结果可加 `--json`）：
- **基础 CLI 工具**：若缺少 `scoop` 会自动经代理安装并持久化写入 `scoop config proxy`，再补齐缺失的 `rg`（`ripgrep`）、`fd`、`jq`、`python3`（含 `pip3`）。
- **导出通用技能与引入扩展技能**：将 5 个内置 Skills 导出到 `~/.agents/skills/`（若检测到已由嵌套技能包托管则自动跳过）；同时自动递归扫描仓库根目录的 `extra-skills/`（已加入 `.gitignore`，可放个人或其他技能仓库）及 `lpt.toml` 中 `[skills].extra_dirs` 指定的目录，把含 `SKILL.md` 的目录以链接方式引入 `~/.agents/skills/`。
- **输出本机路径与合并提示词**：定位基线主提示词；若本机追加目录（默认 `~/.config/lpt/prompts`，可在 `lpt.toml` 的 `[prompt].local_dir` 覆盖，不进 git）中存在 `local.md` 或按工具拆分的 `<工具名>.md`，会自动合并输出到缓存目录（`AGENTS.md` / `AGENTS.<工具名>.md`），并打印主提示词路径、本机追加提示词目录与安全删除守卫 Hook 命令。

另外，**检查并补齐 `git`**（`lpt setup` 默认不装 `git`）：执行 `git --version`，若缺失则运行 `scoop install git` 一并安装。

### 4. 接入当前 Agent

请查询并遵循**当前 Agent 自身的全局配置机制**完成以下接入：

1. **按需配置本机追加提示（如轻量/low 子代理模型绑定）**：
   - 若当前 Agent 支持在委派子代理时指定模型/推理档，先向用户询问：**「是否需要为当前工具绑定固定的轻量（low）子代理模型或补充专属提示？（留空则直接沿用通用规则）」**。
   - 若用户指定了内容，将其写入 `lpt setup` 输出的「本机追加提示词目录」（默认 `~/.config/lpt/prompts`）下的 `<当前工具名>.md`（或跨工具共用的 `local.md`，均不进 git），然后重跑一次 `lpt setup` 生成合并后的 `AGENTS.<当前工具名>.md`。以后修改内容只需改该本地 `.md` 并重跑 `lpt setup`；若新增或移除 `local.md` 导致基线路径变化，按 `lpt setup` 输出的新路径核对软链即可。
2. **主提示词（`AGENTS.md`）**：
   - 若第 1 步生成了当前工具专属的合并产物（`AGENTS.<当前工具名>.md`），使用该路径；否则使用 `lpt setup` 输出的「主提示词」基线路径。
   - 将其软链、导入或合并到**当前 Agent 读取的唯一全局指令文件**，避免多处重复加载。
3. **通用 Skills**：
   - 在 `~/.agents/skills/` 核对 5 个通用技能。若提示嵌套包已托管，按原托管方式更新该包并核对实际技能。
   - 若当前 Agent 原生扫描 `~/.agents/skills/` 则无需额外操作；否则将技能目录软链或注册到当前 Agent 的全局技能目录，避免重复复制导致版本漂移。
4. **安全删除守卫 Hook（推荐）**：
   - 若当前 Agent 支持命令执行前（`PreToolUse` 类）钩子，将其指向 `lpt setup` 指引中输出的 `<lpt绝对路径> hook safe-deletion`（各参数见 `lpt hook safe-deletion --help`）。

### 5. 验证结果

确认以下项目均已就绪并向用户汇报结果：
- `scoop --version`、`lpt --help`、`git --version`、`python3 --version`、`rg --version`、`fd --version`、`jq --version` 可正常执行。
- 当前 Agent 的全局主提示词已正确链接/导入且无重复加载。
- 当前 Agent 能发现 [Skills 清单](#skills) 中的 5 个技能（以及 `extra-skills/` 中引入的扩展技能）。已有旧版安装时，按下方更新流程迁移改名技能。
- 联网搜索能力已就绪（当前平台自带原生搜索，或已配置 `[tavily].keys` 且 `lpt tavily search` 可用）。

## 更新

收到类似「帮我更新这个 litepowers」的指令时，按以下顺序就地升级，**沿用模型绑定和仍有效的软链**：

1. **停止后台进程**：先执行 `lpt daemon stop`，避免 Windows 下覆盖 `lpt.exe` 时文件被占用。
2. **更新 `lpt.exe`**（按原安装方式三选一，经 `http://127.0.0.1:30808` 代理）：
   - Release 二进制：从 [Releases](https://github.com/cheng6563/litepowers/releases) 下载最新 `windows/amd64` 二进制覆盖原 `lpt.exe`；
   - Go 安装：`go install github.com/cheng6563/litepowers/cmd/lpt@latest`；
   - 源码仓：在仓库根目录执行 `git pull`，再按安装第 1 步的源码构建命令重新编译。
3. **刷新资产**：按[安装第 3 步](#3-补齐基础工具并导出通用资产)预览并检查同名目录，再执行 `lpt setup`。保留 `~/.config/lpt/prompts/` 本机追加内容。若提示嵌套包已托管，按原托管方式更新该包。提示词路径变更时核对软链。
4. **迁移改名技能**：原有 5 个技能名统一加 `lp-` 前缀，见 [Skills 清单](#skills)。更早的旧名直接迁移到现名：`code-as-spec` → `lp-project-docs-maintenance`、`delegation` → `lp-subagent-delegation-and-review`、`skill-authoring` → `lp-skill-creation-and-maintenance`。更新对应的引用、软链和注册项，确认当前 Agent 能发现新名称后，用 `lpt trash` 清理旧版 litepowers 导出的旧名目录。遇到同名自有技能、本地改动或归属不明的目录时，保留并告知用户。
5. **确认版本**：执行 `lpt version` 确认升级生效并向用户汇报。通过 `go install` 安装时，用 `go version -m (Get-Command lpt).Source` 核对模块版本。

---

## 功能概览

### `lpt` 工具箱

| 命令 | 作用 |
|---|---|
| `lpt setup [--dry-run] [--proxy ...]` | Windows 补齐 Scoop、代理与基础 CLI，导出通用 Skills 并输出接入路径 |
| `lpt trash <path...>` | 跨平台安全移入系统回收站（Windows / Linux / WSL） |
| `lpt worktree locate \| create \| verify \| remove` | 跨平台 Git worktree 定位、创建、归属校验与清理 |
| `lpt ssh exec \| cp \| sync \| wrap` | 复用原生 OpenSSH 的远端执行（适配 PowerShell here-string）、流式拷贝、无 `rsync` 增量同步与 `SSH_ASKPASS` 密码注入 |
| `lpt hook safe-deletion` | 命令执行前安全删除守卫（从 stdin 读取 JSON 并拦截高危删除） |
| `lpt tavily search \| extract` | 网页检索与正文抓取（走主配置代理与多 Key 轮询） |
| `lpt mem search \| read \| sessions \| export` | 跨 Agent 历史检索与旧会话上下文导出 |
| `lpt daemon status \| stop \| run` | 查看或控制按需懒启动的本地后台守护进程 |
| `lpt config path \| show` | 查看当前命中的 `lpt.toml` 路径与脱敏配置 |

## Skills

| Skill | 作用 |
|---|---|
| `lp-systematic-debugging` | 对照业务期望、实际链路与关键样本定位根因，核实最小修复方向，再续接已授权修复 |
| `lp-subagent-delegation-and-review` | 防主控带偏的独立审核、页面验证与隔离委派：直传需求原话、由子代理独立加载场景规则并按产物验收 |
| `lp-project-docs-maintenance` | 选择持久业务信息与项目规则的最小承载位置，维护有独立价值的业务文档 |
| `lp-skill-creation-and-maintenance` | 创建与维护技能，把复杂操作封装为脚本，写明常用调用方式，按需评测与打包 |
| `lp-git-worktrees` | 定位并锚定 worktree、创建前处理上级仓库忽略规则，防改动落错仓 |

---

## 开发验证

- `python3 scripts/validate.py`：检查技能元数据、本地链接、清单与发布工作流。
- `go test ./...`：运行 `lpt` 单元测试。
- `python3 -B -m unittest discover -s skills/lp-skill-creation-and-maintenance/tests`：运行技能校验与评测测试。

## License

仓库默认采用 [MIT](LICENSE)。`skills/lp-skill-creation-and-maintenance/` 沿用 [Apache License 2.0](skills/lp-skill-creation-and-maintenance/LICENSE.txt)。
