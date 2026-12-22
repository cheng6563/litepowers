---
name: lp-skill-creation-and-maintenance
description: Use when creating or revising reusable agent skills, turning commands into tested scripts with direct usage instructions, or evaluating skill behavior and triggering.
---

# 创建与维护 Skill

沿用用户已说明的用途、触发场景、交付位置和授权；只询问会改变结果且无法从现有材料确定的信息。小修改直接编辑并检查；新建或明显改变行为时，用代表性任务验证。

## 选择实现方式

- 分析、判断和取舍写进 `SKILL.md`。已有工具用少量稳定参数即可完成的操作，直接给出命令。
- 先考虑下次调用要重复做什么。需要拼装长命令、串联步骤、处理转义、适配环境、转换数据或解析结果时，主动把固定逻辑封装到 `scripts/`。让调用者选择操作、传入业务参数并判断结果。
- 创建时核实依赖与实际版本，验证常用路径。确有版本差异时在脚本中处理，或明确支持条件。通用脚本用 Python，或同时提供 PowerShell 和 shell 版本。

## 写什么

- `SKILL.md` 的 YAML 保留 `name`、`description` 和适用的已有字段。名称用小写字母、数字与连字符。
- **仅凭技能名就能判断主要用途，并与相近技能区分。** 优先用简短自然的词语点明任务对象和操作。`description` 补充触发场景、适用范围和容易混淆的边界。
- 正文说明关键决策和非显然约束。每种常用操作给出可直接执行的短命令，注明运行目录、必要依赖、参数含义、必填项、输出位置和失败后的处理。区分脚本省略参数时的默认值与调用者须代填的值。平台专属语法分别标明。
- 常规调用按正文直接执行。低频选项可查 `--help` 或按需读取 `references/`；环境变化、说明缺失或执行异常时再核查版本与实现。模板、图片等交付资源放 `assets/`。
- 默认保留已有名称，遵循用户选择和任务范围。从实际失败提炼通用原因，避免为单次案例累加规则。

## 怎么改

1. 阅读现有技能和相关资源，明确要改善的行为。排查漏触发或误选时，先核实模型看到了哪些技能信息、选了哪个技能、读了哪些文件。
2. 做最小必要修改，核对引用并执行结构校验。新增或修改脚本时实际运行验证。改名时同步更新引用和安装流程，验证全新安装和旧版升级后都只显示新名称。
3. 新建或改名时，隐藏描述和插件前缀，用代表性请求检查能否仅凭本名从同类技能中选对目标。按正文试用常规路径，检查能否选对操作、直接执行并读懂结果。将仍需临时编程或反复探查的固定步骤补入脚本或调用说明。
4. 说明实际结果和验证范围。用户要求安装包时再打包。

## 校验与打包

从 `lp-skill-creation-and-maintenance` 目录运行，依赖 Python 3 和 PyYAML。传入含 `SKILL.md` 的目标目录，路径相对当前目录或用绝对路径。

```text
python3 scripts/quick_validate.py '<目标技能目录>'
python3 -m scripts.package_skill '<目标技能目录>' '<输出目录>'
```

校验检查 YAML 元数据，失败时按输出修正后重跑。打包会先校验，成功后输出 `<目标目录名>.skill` 的路径。省略输出目录时写入当前目录，打包本技能时指定技能目录外的位置。

## 按需验证

- 需要行为评测、版本对比或结果展示时，读 [评测流程](references/evaluation.md)，用有代表性的任务验证产物与行为。
- 需要优化触发描述时，读该参考中的“触发评测”；它使用 Claude CLI，结果适用于对应运行环境。
- 评测数据结构见 [schemas.md](references/schemas.md)；评分、盲比和分析分别见 [grader](agents/grader.md)、[comparator](agents/comparator.md)、[analyzer](agents/analyzer.md)，按实际评测需要读取。
