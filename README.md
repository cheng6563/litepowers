# litepowers

[![release](https://img.shields.io/github/v/release/cheng6563/litepowers)](https://github.com/cheng6563/litepowers/releases)

Windows PowerShell 主提示词与轻量通用方法论 Skill 集。

## 主提示词与前置环境

主提示词位于 [prompts/AGENTS.powershell.md](prompts/AGENTS.powershell.md)，默认面向 Windows PowerShell 环境。使用前请先准备以下依赖：

- **命令行工具**：预装 `python3`（含 `pip3`）、`scoop`，以及 `rg`（ripgrep）、`fd`、`jq`（均可通过 `scoop install ripgrep fd jq` 安装）。
- **MCP 服务**：
  - `move_to_recycle_bin`（安全删除到系统回收站）：<https://github.com/cheng6563/move_to_recycle_bin>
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
- `python3 -m unittest discover -s skills/skill-authoring/tests`：运行技能校验、打包与评测测试。
- worktree 脚本回归见 [脚本回归测试说明](tests/README.md)。

## License

仓库默认采用 [MIT](LICENSE)。`skills/skill-authoring/` 沿用 [Apache License 2.0](skills/skill-authoring/LICENSE.txt)。
