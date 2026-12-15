# 会话格式依据

## Pi

核对本机 `@earendil-works/pi-coding-agent` 1.3.0 的 `docs/session-format.md`、`docs/compaction.md` 及 `dist/core/session-manager.js`。

- v2/v3 的 `id/parentId` 形成会话树；默认从最后持久节点回溯，`--leaf` 可指定节点。v1 按线性顺序与 `firstKeptEntryIndex` 处理。
- 最新 compaction 的摘要在前，随后是从 `firstKeptEntryId`（含）到该 compaction（不含）的保留段，再接压缩后消息。边界等于 compaction 自身表示保留段为空。`segments` 沿同一分支保留更早压缩丢掉的消息和摘要，最后一段仍是上述最新上下文。
- 该保留段内较早的 compaction 不贡献摘要；context_edit 在精简文本中应用，raw 仍保存源记录。

官方说明：https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/session-format.md

## Codex

核对官方 `rollout_reconstruction.rs` 的压缩历史恢复：
https://github.com/openai/codex/blob/main/codex-rs/core/src/session/rollout_reconstruction.rs

- `session_meta.payload.id` 为当前文件会话身份；fork 文件中的 `session_id` 可能是来源身份，因此优先 id。
- `response_item.payload` 保存消息、函数调用及结果；新版注解形式可将条目放入 `item`。
- `compacted.payload.replacement_history` 是替代上下文；缺失时，旧规则保留此前用户消息并加入 `message` 摘要。
- `event_msg` 的 user_message、agent_message、item_completed 用于不同版本兼容；按会话轮次和消息内容计数去重，保留没有对应权威记录的消息。
- 分页分叉文件的 `session_meta.payload.history_base` 通过 `thread_id` 和 `end_byte_offset` 引用父会话快照；递归读取该字节前缀，排除分叉后新增的父消息，再应用压缩选择。父文件从当前文件目录及会话搜索根目录定位，缺失、身份不匹配、循环或无效字节边界均报错。该布局已核对本机 Codex Desktop `0.163.0-alpha.10.2` 的父子 JSONL：字节前缀恰好截止于 `end_ordinal_exclusive` 对应的完整记录。
- 多文件文本导出在开头集中列出文件编号与来源路径，各记录用文件编号和原始行号定位；raw 将当前会话头置前，随后拼接父快照和当前记录，省略父会话头，保留所选记录的原始字节。raw 用于档案检查；其中头部仍保存原始父历史引用，不应作为已扁平化的运行时会话重新导入。
- 回滚会改变有效 checkpoint，latest 和 segments 遇到回滚时要求 full 档案阅读。`segments` 按每次 `compacted` 切开解析后的历史，最后一段仍是最新 replacement 或旧版摘要后的上下文。

## Claude Code

本机常见 `uuid/parentUuid` 对话链、`sessionId` 和 `message.content`。压缩引用依据官方 SDK 仓库的完整复现与 CLI 转录说明：
https://github.com/anthropics/claude-agent-sdk-typescript/issues/472

- `type: system, subtype: compact_boundary` 标记压缩；摘要记录带 `isCompactSummary: true`。
- `compactMetadata.preservedSegment` 的 `headUuid/tailUuid/anchorUuid` 指向旧保留段和新摘要；`preservedMessages` 可用 `uuids/allUuids/anchorUuid`。
- 后续消息可能挂在旧保留段尾部，也可能直接挂在摘要 anchor；两种形式都要将保留段拼入。
- 通过虚拟父链接重建文本阅读顺序，raw 按源文件顺序保存所选记录的原始字节；默认主链过滤 isSidechain，full 保留完整文件。`segments` 不纳入其他分支和 sidechain；更早压缩段来自当前叶节点的父链、保留引用，以及不从该链分支出去的先前压缩。

## Antigravity

核对本机 `~/.gemini/antigravity/brain/<conversationId>/.system_generated/logs/transcript_full.jsonl`（及精简副本 `transcript.jsonl`、`chunks/`）与 `conversation_summaries.db`：

- 每行按 `step_index`、`type`（`USER_INPUT`、`PLANNER_RESPONSE`、`GENERIC`、`SYSTEM_MESSAGE`）与 `source` 记录步骤；默认忽略 `logs/chunks/`，并在存在 `transcript_full.jsonl` 时跳过同目录的 `transcript.jsonl`。
- 文本导出提取 `USER_INPUT` 的 `<USER_REQUEST>` 正文（附加二进制 `media` 时保留引用标记并发出警告）与 `PLANNER_RESPONSE` 的 `content`，省略 `thinking`、工具中间过程 `GENERIC` 与系统注入 `SYSTEM_MESSAGE`；工具调用详情与推理需用 `--format raw` 查看。
- 从路径提取会话 ID（也支持 `conversation://<id>` 链接解析），并从 `conversation_summaries.db` 只读查询 `workspace_uris` 解析所属项目路径（库缺失或无记录时降级为空）。

## DSH

核对本机 DeepSeek Harness 0.2.2-rc.5 的 `dsh-session-persistence-jsonl`、`dsh-session-format-catalog`、`dsh-session-format-v3-to-v4` 文档，`dsh-compaction-basic` 的 `src/region.ts`、`src/summarizer.ts`，以及 `~/.dsh/sessions` 下的 v4 会话：

- 位置为 `$DSH_HOME/sessions/--<cwd>--/<id>/session.vN.jsonl.zstd`（默认 `~/.dsh`；v0 文件名为 `session.jsonl(.zstd)`）。同一目录有多个版本时，取版本号最大的一份。文件默认按 Zstandard 多帧压缩，由 `lpt` 内置纯 Go 解码器按 RFC 8878 逐帧解压。正在写入的会话末帧可能不完整，此时保留已解出的内容并给出警告。
- 第 1 行是 `type: session` 头，含 `id`、`cwd`、`version`、`delegationDepth`、`agentPreset`，靠后两个字段区分 Pi。之后每行一个事件 `{type, seq, time, data}`，记录坐标用文件行号。
- 会话视图由带顶层 `surfaceOp` 的事件构成，即 `user/message`、`assistant/message`、`system/message`、`tool/result`。`append` 表示追加。压缩依次写入四条事件：
  1. `compaction/start`
  2. `compaction/summary`：原始摘要和 `shadowedRange`
  3. 替换用的 `user/message`：`source.kind` 为 `compact-basic`（旧版为 `compact-checkpoint`），正文包在 `<compacted-summary>` 中；`surfaceOp: {op: replace, startSeq, endSeq}` 按视图位置替换这个闭区间
  4. `compaction/end`
- latest 按 seq 重放 surfaceOp。区间找不到或遇到未知 op 时报错，改用 full。`segments` 把被替换掉的消息按压缩摘要切段，最后一段是当前视图。
- 文本导出保留四类内容：`source.kind` 为 `user` 的输入、助手 `text` 块、压缩摘要、`subagent-report`。以下内容只在 raw 中：`agent-instructions`、`runtime-context`、`skill-catalog`、`time-context`、`user-approval` 等注入，系统提示，工具调用与结果。latest 的 raw 只含视图记录，不含 `tool/call` 这类没有 `surfaceOp` 的事件。
- 本机样本里没有出现压缩和子代理：压缩按源码构造测试；子代理会话的存储位置和 `subagent-report` 正文没有用真实数据核对过，暂不展开为嵌套会话。

这些持久格式随版本变化。缺引用时返回错误并保留可显式选择的 full 阅读入口。
