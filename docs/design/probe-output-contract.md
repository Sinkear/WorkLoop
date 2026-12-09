# Probe Output Contract（探针回合产出解析契约）

> 状态：**已落地**（Issue #11 / PR #14）。本文档是 `internal/service/probe_output.go` 的权威说明。
> 目的：把所有「读取 agent 回合产出」的入口收敛到一条契约，避免各调用方各写一套兜底。

## 1. 背景

proposer / judge / case-author 以及训练探针都走同一套 goal pipeline。执行器**不保证**在
`run.result_summary` 落盘 agent 的产物：agent 可能把产物写进 workdir 的 `reports_*.json`、声明一个
`run_artifact`，或以 goal comment 的形式交付。若读取侧只认 `result_summary`，一个实际产出 18KB 用例的回合
会被判成 `finished with no output`（Issue #11 根因）。

## 2. 契约

两个入口共用同一条链：

| 入口 | 用途 | 取源维度 |
|------|------|----------|
| `CollectProbeOutput(ctx, st, goalID)` | judge / eval 读取侧（goal 级） | goal 下最新有效源 |
| `CollectProbeOutputForRun(ctx, st, goalID, runID)` | 写入侧 daemon 回填（run 级） | 仅本 run 的源 |

固定优先级（首个非空源胜出）：

```
run.result_summary → run_artifact → workdir reports_*.json → goal comment
```

全空返回空 `ProbeOutput`（**不是 error**）：失败措辞由调用方决定（judge 仍显式报 `finished with no output`）。
读取错误向上抛，避免坏源静默遮蔽后续源。

## 3. 各源取源规则（硬性）

### 3.1 result_summary

- 按 `created_at, rowid` 升序 join 所有非空 run summary（保持原 `collect()` 行为）。
- run 级入口（回填）只取 `id=runID`，杜绝多 attempt 拼接。

### 3.2 run_artifact

- **只返回单条**最新（`created_at DESC, rowid DESC`）**文本**产物，绝不把多份 JSON 用 `\n\n` 拼成非法 JSON。
- 非文本产物（`media_type` 非 `text/*`、非 `application/json`/`+json`、非 XML/YAML，或内容非合法 UTF-8）**跳过并告警**，不会挡住后面的 JSON 报告。
- `encoding=base64` 先解码再判定文本性。

### 3.3 workdir reports_*.json

- run 扫描按 `created_at DESC, rowid DESC`：**最新 attempt 优先**，返回的 `RunID` 指向产出该报告的 run，不会指错旧 run。
- 单个 run 内多份 report 按修改时间倒序（文件名兜底），取最新一份合法 JSON；损坏 JSON 告警跳过。

### 3.4 goal comment（末位兜底）

- 只取**run-scoped agent 评论**：`author_type='agent' AND run_id != ''`。
- 人工指令（`author_type='human'`）不是回合产出，直接排除。
- **leader 派发评论在数据层是 agent 身份（`subgoal.go` 派发评论署名伪造）但 `run_id=''`（触发/上下文行）**：`run_id != ''` 硬过滤把它一并排除。否则它会绕过 `rsi` 的空 probe 守卫（本该判空转的 probe 反而计入 infer shape）。
- run 级入口追加 `run_id=runID`，只认本回合产出的评论。

## 4. 写入侧（daemon 回填）范围——对 决策 4-4 revised 的显式修订

`internal/daemon/machine_dispatch.go` 的 `backfillRunSummary`：

- **仅对 `goal.execution_context='probe'` 的 completed run 生效**。
- 取源走 `CollectProbeOutputForRun`（run 级），多 attempt 不会把兄弟 attempt 的文本回填进本 run，也就不会让 judge 输入重复。
- 普通 completed run 维持 **决策 4-4 revised** 的既有语义：平台**不再**为它们抽取 `result_summary`，产物是 agent 的 goal comment，由 notify 层渲染完成卡片。本改动是对该决策在 **probe/eval 切片**上的有意修订，影响面被显式收窄，不回滚普通 run 的语义。

> 修订记录：Issue #11 审查（PR #14）要求收窄回填范围。原实现对所有 completed run 回填，等于全局反转
> 决策 4-4 revised；现改为 probe-only + run 级取源。

## 5. 禁止项

- ❌ 新增「读取 agent 产出」入口时自写一套兜底——必须复用本契约。
- ❌ 把多份产物拼接成一段文本（非法 JSON / 重复内容）。
- ❌ 把二进制产物解码后当文本交给 judge。
- ❌ 把人工/派发评论当成回合产出。
- ❌ 把旧 attempt 的报告或评论当成当前回合产出。

## 6. 回归覆盖

`internal/service/probe_output_test.go`：
- 人工/派发评论不冒充产出、run-scoped 评论优先。
- 多 run 报告取最新 run。
- run_artifact 取单条最新文本、跳过二进制。
- 空 probe（含派发/人工评论干扰）不进入 infer shape。

`internal/daemon/probe_backfill_test.go`：
- 普通 run 不回填（决策 4-4 revised 保持）。
- 多 attempt probe 回填只取本 run。