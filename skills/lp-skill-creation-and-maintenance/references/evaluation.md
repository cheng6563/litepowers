# Skill 评测与触发优化

需要验证行为变化或比较版本时读取。评测工具使用 Python 3.10 及以上版本。从 `lp-skill-creation-and-maintenance` 根目录执行命令，`<workspace>` 使用本次环境约定的临时目录，`<name>` 为待评技能名。

## 行为评测

1. 选择少量代表性真实请求，写入目标技能的 `evals/evals.json`；字段为 `skill_name`、`evals`，每例含 `id`、`prompt`、`expected_output`、`files`。完整结构见 [schemas.md](schemas.md)。
2. 每轮使用独立的 `<workspace>/iteration-N/`，每例保存 `eval_metadata.json`（`eval_id`、`eval_name`、`prompt`、`assertions`）。运行产物放 `<例名>/with_skill/outputs/`，`grading.json`、`timing.json` 与 `outputs/` 同级；重复运行时将这三者一起放进 `run-N/`，用例元数据仍放在 `<例名>/eval_metadata.json`。
3. 需要比较时，以同一请求运行基线：新技能用无技能基线，已有技能用修改前 Git 版本或上一轮版本；分别存入 `without_skill/outputs/` 或 `old_skill/outputs/`。明确记录基线。
4. 有授权且平台支持委派时，给独立执行者提供技能、请求、输入文件和输出目录；主线程据产物验收。无法独立执行时，可顺序试用，说明验证方式。
5. 对可客观验证的行为设置断言，检查实际产物；主观质量结合用户评价。评分依据 [grader](../agents/grader.md)，`grading.json` 的 `expectations` 项使用 `text`、`passed`、`evidence`。可取得的耗时与用量及时写入 `timing.json`（`total_tokens`、`duration_ms`、`total_duration_seconds`）。

## 汇总与查看结果

```text
python3 '-m' 'scripts.aggregate_benchmark' '<workspace>/iteration-N' '--skill-name' '<name>'
python3 'eval-viewer/generate_review.py' '<workspace>/iteration-N' '--skill-name' '<name>' '--benchmark' '<workspace>/iteration-N/benchmark.json' '--static' '<workspace>/review.html'
```

汇总生成 `benchmark.json` 和 `benchmark.md`；检查断言是否有区分力，以及时间、用量与质量的变化。需要进一步分析时读 [analyzer](../agents/analyzer.md)。

静态展示器可供查看产物和下载 `feedback.json`。需要交互服务时省略 `--static`，按环境约定启动后台服务；后续轮次可加 `--previous-workspace '<上一轮目录>'`。用户反馈返回后读取对应文件，针对实际问题改进并重跑受影响用例，直到满足目标或没有有意义的改进。无展示能力时直接提供产物和评价。

用户要求盲比时，按 [comparator](../agents/comparator.md) 提供匿名输出给独立评价者，再分析差异。

## 触发评测

此流程依赖本机 Claude CLI。使用已配置且适用于该 CLI 的模型 ID。

1. 编写约 20 条真实查询，混合应触发与不应触发的近似场景，JSON 项为 `query`、`should_trigger`；覆盖容易混淆的相邻任务。
2. 将查询交给用户核对。需要可编辑页面时用 `assets/eval_review.html`，替换 `__EVAL_DATA_PLACEHOLDER__`、`__SKILL_NAME_PLACEHOLDER__`、`__SKILL_DESCRIPTION_PLACEHOLDER__`，保存到临时目录；读取用户导出的实际评测集。
3. 从本 Skill 根目录运行：

```text
python3 '-m' 'scripts.run_loop' '--eval-set' '<eval.json>' '--skill-path' '<目标技能目录>' '--model' '<Claude模型ID>' '--max-iterations' '5' '--verbose'
```

脚本默认每条查询运行三次，留出 40% 查询作测试集，并输出报告与 `best_description`。根据实际结果更新 description，报告触发改善和误触发情况。
