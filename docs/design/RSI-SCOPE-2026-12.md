# 本次修改范围：RSI 迭代机制（2026-12）

> 状态：**待确认**。确认后按 P0 → P1 → P2 顺序落代码，每阶段独立可验收。
> 上游文档：`docs/BLUEPRINT-PROPOSAL.md` §12.4 / §14.1–14.4、`docs/RSI.md`、`rsi-iteration-mechanics-2026-11.md`。
> 本文件只定义**范围与验收**，不写实现细节；实现细节另开 PRD。

---

## 0. 一句话范围

把「标签、提案、判读、准入、评测、收敛」六个环节从**靠人盯**改成**靠确定性检查 + 一次性人工契约**：

```
项目定标签 → 创建时一次确认 → 分析器出 finding → proposer 出 patch（闭枚举）
   → 平台校验写草稿 → judge 逐点评质量 → 规则准入（AND）→ 人发布 → 账本记一轮
   → suite 冻结与版本化 → 三条件收敛
```

**非目标**：不训练模型权重、不自动发布、不让 agent 写版本、不引入申诉通道。

---

## 1. 决策清单（已讨论定稿）

| # | 决策 | 结论 | 依据 |
|---|---|---|---|
| D1 | 标签归属 | **项目级不变量** `domain.acceptance_level`；goal 继承，不允许单 goal 覆盖 | 混合承诺必须是两个项目 |
| D2 | gate 与 HOOTL | HOOTL 项目 ⇒ 蓝图**不得含 `gate` 节点**（gate 默认语义是人工决策） | 第 5 小点：HOOTL 不在中途等人 |
| D3 | 标签派生显示 | UI 显示由图的 gate 数派生，不做可勾选开关 | 标签是事实投影，不是承诺 |
| D4 | 变更方向 | `hootl→hitl` 免确认（放松）；`hitl→hootl` 需确认 + 无 in-flight goal/含 gate 的已发布蓝图 | 收紧可即时，放松需证明无违例 |
| D5 | 三方分工 | 分析=确定性规则；提案=agent 只产 patch 对象；写版本=平台；判质量=judge agent；准入=规则；发布=人 | agent 不得有写版本能力 |
| D6 | 准入语义 | **`rule_pass ∧ judge_pass`**（合取）；judge 只能收紧，不能翻转失败 | 规则一旦可覆盖即降级为提示 |
| D7 | judge 边界 | 独立上下文、盲评、逐点 `pass/fail/unknown + 证据`，**无 score、无总分、无裁决** | judge 输出分数即成为第二目标 |
| D8 | 约束保证 | 约束在**声明时**必须绑定 `check`，绑不上标 `unenforced` 并**禁止开训练** | 准入无法保证未绑定的约束 |
| D9 | 本轮不做申诉 | 被规则拒掉即拒；只统计 `rejected_novel_count` | 开放形态最贵，先度量 |
| D10 | 评测集两族 | `capability`（agent 读工作流生成）+ `regression`（历史 goal 反向生成） | 变强与不变弱是两个问题 |
| D11 | 建集纪律 | case 双向校验（参考实现过 / 劣化变体挂）、rubric 对执行者隐藏、suite 版本化不可跨版比、人确认后冻结 | 没有双向校验的 case 判不出好坏 |
| D12 | A/B 策略 | 每轮 `rsi.max_patches_per_round` 个 patch（**默认 2**：1 主 1 备）→ smoke 3 条 → 幸存者跑全量配对（复用 `min_pairs≥5` 符号检验） | 成本 3+N vs 2N；备用只在主被拒后才跑全量 |
| D13 | 收敛 | 三条件合取：结构 ∧ 质量 ∧ 测量；近似固化**降级**为结构稳定性信号，不再单独作为收敛判据 | L0 恰好剥掉了质量载体 |
| D14 | 刷分 | 效率分 `Δscore/Δeval_budget` 进 selector；每 K 个采纳版本开一次 holdout；auto-accept 抽 5–10% 审计 | 反垄断只挡血统，不挡过拟合 |

---

## 2. P0：标签与创建契约（安全前提，不做则 P1 无意义）

### 2.1 数据与语义

| 项 | 现状 | 目标 |
|---|---|---|
| `domain.acceptance_level` | `""/hitl/hootl`，仅作为 goal 创建时的**默认值**回落 | 升级为**不变量**：`""` 按 `hitl` 处理；不可与 goal 冲突 |
| `goal.category` | 每 goal 独立可选 `hitl/hootl` | 派生字段：创建/更新时强制 `= domain 的有效标签`；直接改判 400 |
| `goal.execution_mode` | `infer/train` | 保持；`train` 额外要求项目有已冻结 suite（P1） |

### 2.2 V7 校验（新增）

`ValidateSpec` 是静态的 V1–V5，不感知模式。新增独立函数：

```
ValidateAgainstAcceptance(spec, acceptanceLevel) []string
  V7: acceptanceLevel == "hootl" ∧ spec 含 gate 节点 → 拒绝
```

调用点两处（缺一不可）：
1. **goal 绑定版本时**（`GoalService.Create`）：挡「hootl 项目钉了含 gate 的版本」，让 goal 根本建不出来；
2. **激活/编译时**（`compileBlueprintTx`，覆盖 Activate 与 active 创建）：挡「先建成 hitl、之后项目翻成 hootl」的竞态与历史数据。

> **P0 实现偏离（已定，代码为准）**：原计划第 1 处是「发布/写版本」（`validateContent` 之后），但 `blueprint` 表没有 `project_id` 列（`internal/store/store.go:234-244`，蓝图归 squad 所有）——发布期无法知道蓝图会被哪个项目使用，那条检查在 owner 模型下没有定义。故 V7 落在上述两个**可判定点**；发布期只保留 V1–V6。

错误信息必须带**可执行修复建议**（换蓝图 / 改项目标签 / 去掉 gate 后重新发布），而不是只报 code。

### 2.3 选择期过滤

`GET /blueprints`（以及 goal 创建时的蓝图下拉）在 hootl 项目下**不列出**含 gate 的蓝图。过滤是体验，V7 是保证——两者都要。

### 2.4 创建契约（skill + CLI）

`workloop-chat-create` 现行规则是“只问缺失字段”，改为“**只问缺失字段 + 必须确认项**”。

| 字段 | 默认 | 必须确认 |
|---|---|---|
| 所属项目 | 从上下文/最近同类 goal 推断 | ✅（错了不可自动修复） |
| 钉蓝图版本 | best 版本；无 best 取 latest | ✅（钉版本=冻结演进） |
| execution_mode | `infer` | ✅（直接决定花钱） |
| 是否开迭代（rsi rounds） | 0（只分析不提案） | ✅（触及自动起草） |
| 是否建评测集 | 否 | ✅（重操作，需人审 case） |
| budget_usd / sample_rate | 项目上次值 | ❌（展示可改） |
| content_capture | `redacted` | ❌（展示可改） |

三条附加纪律：
- 确认只发生在**改成本 / 改安全承诺 / 不可逆**的字段，避免“每步弹窗”；
- 建议必须带**理由与出处**（“本项目最近 3 个 goal 都钉了 v3”），无理由的建议不得展示；
- 确认只发生在**创建边界**，loop 内零询问（与 D2 一致）。

### 2.5 验收

- A1 `hootl` 项目建 goal → `goal.category` 派生为 `hootl`；建 goal 时显式给相反值返回 400（没有 PATCH /goals/{id} 路由，所以"改判"只可能发生在 create 边界）。
- A2 `hootl` 项目绑定含 gate 蓝图 → 创建与激活都被拒，错误含修复建议（发布期不判 V7，见 §2.2 偏离说明）。
- A3 `hootl` 项目的蓝图下拉不含含 gate 的蓝图。
- A4 `hitl→hootl` 在存在 in-flight goal 时被拒；`hootl→hitl` 直接通过。定时任务的 `category` 同样从项目派生，显式冲突在 create/update 返回 400。
- A5 对话里建 goal，确认卡出现上表 5 个 ✅ 字段，且每个建议带理由；其余字段不出现。

> **P0 交付状态（2026-12-01）**：A1–A5 均已实现并有测试——`internal/service/acceptance.go`（V7/派生/过滤/漂移审计）、`goal.go`（派生 + 绑定 V7 + 默认工作流降级）、`blueprint.go`（`compileBlueprintTx` V7 + `ListBySquadForDomain`）、`domain.go`（D4 切级守卫）、`schedule.go`（派生 + 一致性）、`daemon.go`（漂移审计日志 + 定时触发派生）、CLI/`new-goal-form`/`schedules` 前端去覆盖、`workloop-chat-create` skill 的 5 项确认契约。验证：`go build ./...`、`go test ./...` 全绿、`npx tsc --noEmit` 通过。

---

## 3. P1：评测集 + 训练循环

### 3.1 数据模型（新增 4 表 + 2 处加列）

```
eval_suite   id, project_id, squad_id, blueprint_id?, version, source(conversation|history),
             status(draft|frozen|retired), case_count, content_hash, created_at, frozen_at
eval_case    id, suite_id, title, prompt, attachments_json, domain_tags_json,
             smoke(0/1), holdout(0/1), status(draft|validated|rejected),
             validation_json, created_at
eval_point   id, case_id, kind(functional|constraint|efficiency), text,
             mandatory(0/1), check_kind(rule|judge|both), check_ref, evidence_hint
eval_run     id, suite_id, case_id, blueprint_version_id, phase(smoke|full),
             repeat_idx, seed, status, cost_ms, cost_usd, result_json, judge_json, created_at

constraint   id, project_id, text, check_ref, enforced(0/1),
             source(user|system), created_at
```

加列：
- `rsi_round`：`suite_version`、`quality_delta_json`、`convergence_state(none|structural|quality|converged)`、`rejected_novel_count`；
- `training_session`：`eval_suite_id`、`round_no`、`patch_status(none|smoke|full|admitted|rejected)`。

`eval_suite.content_hash` 与 `blueprint_version.content_hash` 同构：冻结后不可改，改 = 新 version。评测集归属小队（`squad_id` 由钉住的工作流派生并校验），`project_id` 只决定用例在哪里执行；建集时省略 `project_id` 且小队只有一个项目会自动带入。

### 3.2 建集流程（对话式）

```
读工作流 → 生成 case 草稿（问题描述 + 评分点 + 附件）
   → 自动双向校验（参考实现应过 / 劣化变体应挂）
        ├─ 不通过 → status=rejected，丢弃并记录原因
        └─ 通过   → status=validated
   → 用户对话确认/修改
   → 冻结进 suite（content_hash 落库，version+1）
```

评分点三类：`functional`（功能是否达成）、`constraint`（边界未越）、`efficiency`（代价）。每点必须有**可定位证据**（`file:line` / artifact id / log 行 / run id），否则不可复核。

生成 agent **不得直接写入生效集**：只能产 `draft`。

`regression` 族从历史 `infer` goal 反向生成，只收“曾经做对过”的题。

### 3.3 训练循环

```
baseline（suite 冻结时跑一次，缓存）
  → proposer 出 1 主 + 0..1 备 patch（闭枚举 op + expected_effect + retest_plan）
  → 平台 V1–V6 校验 → 写 blueprint_version 草稿（不发布）
  → smoke：每个候选 3 条定向 case（改动 domain/节点类型最近失败过优先），单次串行，失败即停
  → 主提案 smoke 过 → 全量配对（同 case 两版各一次，min_pairs≥5 符号检验）
  → 准入：rule_pass ∧ judge_pass ∧ 回归集不挂 ∧ 效率不劣化 ∧ 显著
       └─ 被拒且存在备用 → 备用走同一流程（smoke → 全量）
  → 人发布 → 账本追加一行
```

**候选数配置**（`app_settings`，见 §3.7）：`rsi.max_patches_per_round` 默认 **2**，取值 1–3。
语义是「**1 主 + 1 备**」，不是「2 个候选一起排序」——**smoke 只有 3 条 case，用它排名等于用噪声排名**，
所以 smoke 只承担「快速淘汰明显坏候选」，从不承担排序；备用只有在主提案被拒后才继续，避免无谓的全量开销。

准入条件（四条全过，缺一不可，**不设加权总分**）：
1. 所有 `mandatory` 的 functional 点 pass；
2. efficiency 不劣化（硬门，如 `cost ≤ 1.2×`、`critical_path` 不涨超过噪声带）；
3. regression suite 不挂；
4. 配对检验显著。

### 3.4 judge 契约

输入：产物 / 评分点 / 工具输出。**不含**：提案理由、作者、上轮分数、历史评价。

输出（schema 封死，无 score 字段）：
```json
{"points":[{"point_id":"p1","verdict":"pass|fail|unknown","evidence":["file:12","run:abc"],"note":""}]}
```

- `unknown` 默认按 **不通过** 处理（fail-closed），并计入 `unknown_count`；
- 双 judge 分歧不取平均，走升级（人工抽样）；
- 同模型可用，但必须是**干净上下文**；能换模型就换（成本≈0）。

### 3.5 准入执行器

```
for c in constraints(domain): if !c.enforced → 拒绝开训练
accept = all(rule_checks) ∧ all(mandatory judge points pass)
escalate = any(unknown) ∨ any(constraint unenforced)
```

每条硬约束必须有**正负 fixture 各一**（CI 内跑）。从未拒绝过任何东西的规则视为无规则——`holes = weak_gate_accepts - strong_gate_accepts` 写进报告。

### 3.6 验收

- A6 生成 case 未通过双向校验 → 不入有效集，且原因可见。
- A7 执行者 trace 中**不出现** rubric 文本（grep 断言）。
- A8 训练一轮候选数 ≤ `rsi.max_patches_per_round`（默认 2）；smoke 失败的候选不产生 `phase=full` 的 `eval_run` 行；备用仅在主提案被拒后才进入全量。

> **P1 阶段 1 交付状态（2026-12-01）**：数据模型 + 服务层已落库（`internal/store/schema.sql` 5 表、`store.go` 迁移 7 列；`internal/service/eval.go`、`eval_admission.go`）。
> - 已过：A6（双向校验不过 → `rejected` 且原因留在 `validation_json`，不入冻结集）、A10（suite 冻结后不可改，`content_hash` 覆盖 validated case 集，历史 run 永远指向产生它的版本）、A11（`Admit` 只吃布尔合取，`AdmissionInput` 无任何 score/权字段，测试用反射断言）。
> - 实现偏离：表名 `eval_constraint`（`CONSTRAINT` 是 SQLite 保留字）；`PairedSignTest` 用**单侧**精确二项——双侧在 `min_pairs=5` 下最好情况 5-0 也只有 p=0.0625，永远无法显著（方向由"只接受更好者"的决策规则预先固定，故单侧合法；防 α 膨胀靠冻结 case 集 + 一轮跑定，不靠改成双侧）。
> - `content_hash` 是**内容指纹**而非行指纹：只覆盖 validated case 的 `title/prompt/附件/标签/smoke/holdout` 与每个点的 `(kind,text,mandatory,check_kind,check_ref,evidence_hint)`，不含任何 id/时间戳，全序排序后 sha256。因此"重新冻结但内容一字未改"会被 `FreezeSuite` 拒绝并指向已有版本（`byte-identical to vN — reuse that version`），避免白跑基线 + 无意义地把历史分数标不可比。附件/标签纳入是必须的：prompt 与评分点相同但附件不同的两个 case，执行结果不同，旧实现会撞同一 hash。
> - **P1 阶段 2 交付状态（2026-12-01）**：训练循环核心已落库（`internal/service/eval_training.go`、`eval_round` 表）。
>   - 状态机按"行写在哪里"强制执行：`none → smoke → full → admitted|rejected`；smoke 失败只留 `phase=smoke` 行、**不产生任何 `phase=full` 行**（A8，测试 `TestRoundSmokeFailureWritesNoFullRows` 直接查 DB 断言）。
>   - A7 变成**类型级**保证：`CaseExecutor` 只收 `CaseInput`（prompt/附件/标签/版本），**没有 Points 字段**；rubric 只进 `CaseJudge`。`TestExecutorInputCarriesNoRubric` 用反射锁死，任何人把评分点加回执行器输入都会 test fail。
>   - 配对：非 smoke 的 validated case 全量双跑，`PairedSignTest`（单侧）判显著，`EfficiencyGate` 做"不更贵"门，带 `regression` 标签的 case 由 pass→fail 直接否掉准入。
>   - 训练门（D8）在任何执行前结算：有未 enforced 约束则不建 round 行、不跑任何 case。
>   - 工作流版本在 suite 上钉死（`eval_suite.blueprint_version_id`，建套时必填）：否则同一份 rubric 今天过、明天挂。
>   - **P1 阶段 3 交付状态（2026-12-01）**：patch 流水线 + 主/备调度已落库（`internal/service/eval_patch.go`）。
>     - proposer 只能交 `RSIPatch{ops, expected_effect, retest_plan}`：ops 复用蓝图提案的闭枚举（add/update/delete node、add/delete edge），平台负责"应用 → V1–V6 → V7 → 建草稿版本"。agent 不挑基版、不写版本、不发布。
>     - `expected_effect` 与 `retest_plan` 缺一即拒：一个说不出预期效果、也说不出怎么验的补丁不可证伪，不该占预算。
>     - 基版必须等于套所钉版本（`eval_suite.blueprint_version_id`），否则拒绝——拿别的版本当起点，等于换个没人测过的基线。
>     - `StageCandidates` 按 `rsi.max_patches_per_round`（默认 2）截断：主提案必须过校验，否则整轮不动；备提案校验失败只记录 `rejected_reason`，不消耗主提案的轮次。
>     - `RunPatchRound`：主提案跑完整轮（smoke→full）；**只有主提案在准入被拒时才测备提案**。结构非法是 proposer 的错，不是失败实验，不烧备用。
>     - 基线复用：`phase=full` 的 (suite, case, 版本) 行已存在则直接复用（`reusableRun`），既省预算又避免唯一键冲突——基版是发布版，同一份 rubric 下它的表现不会变。
>     - **P1 阶段 4a 交付状态（2026-12-01）**：确定性规则检查器 `internal/service/eval_rules.go`。
>       - `check_ref` 语法收敛为闭集：`rule:nonempty` / `rule:contains=<text>` / `rule:absent=<text>` / `rule:regex=<pattern>`；写入评分点时即解析，解析失败直接拒绝（不等到跑轮才发现）。
>       - 规则结果经 `MergeVerdicts` 压过 judge：`rule` 点不看 judge，`both` 点需双过；已存的历史 ref 解析失败按 unknown 处理（fail-closed，绝不静默通过）。
>       - 取舍：把"能否确定性判定"的东西从 LLM 手里拿回来——judge 只该判语义完成度，不该判子串。
>     - **P1 阶段 4b 交付状态（2026-12-01）**：`internal/service/eval_executors.go`。
>       - `ReplayExecutor`：从已有 `eval_run` 行取 artifact 重放；没有记录就报错，**不许凭空造证据**。`StoredJudge` 回放同一行的 verdicts，配合使用。
>       - `RejudgeSuite(suite, version, judge)`：用存住的 artifact 跑新 judge，逐点比对"当时判的 vs 现在判的"，只出漂移报告、**不写 run 行**——用来回答"改 rubric 会不会翻结论"，且零成本。
>       - `LiveExecutor`：把 `WorkflowRunner` 适配成 `CaseExecutor`；三条硬规则在适配层就卡住（无预算上限拒绝、超预算按事故处理、空 artifact 报错）。
>       - `GoalWorkflowRunner`：真实走 goal 生命周期（Create → Activate → 轮询到 done/failed/cancelled），artifact 取该 goal 全部 run 的 `result_summary` 拼接；`Status=review` 直接报错——训练不能等人；provenance 写 `source_ref="rsi:training"`，不混入人工看板。
>       - 配置：`rsi.max_patches_per_round` 已接 `app_settings`（1–3，越界/脏值回落 2；0 不会静默关掉备用提案，99 不会把一轮变成扫描）。
>     - **P1 阶段 4b 补充：训练队列隔离（2026-12-01）**。`RunService.Claim` 增加 training 分支：探针（`goal.source_ref LIKE 'rsi:training:%'`）只有在「运行中探针数 < `rsi.max_training_runs`」且「没有更早的生产 run 在排队」时才可领取；`ORDER BY` 生产优先。`rsi.max_training_runs` 默认 1，0=关闭训练领取，越界/脏值回落默认。`ClaimFriction` 对探针单独报两条原因（上限命中 / 让位给生产），避免"排队但看不见原因"。
>       - 坑：cap 必须在 `BeginTx` **之前**读取——store 是单连接 sqlite，事务内再查询会自己等自己的连接（与审计 drift 那次同一类死锁）。
>       - 坑：`goal.source_ref` 与 `connection_id` 联合唯一，所以探针标记必须带后缀（`rsi:training:<version>:<nonce>`），否则同一版本第二次探针直接撞唯一键。
>     - **P1 阶段 4c 交付状态（2026-12-01）**：HTTP 面 + 界面 + 训练配置。
      - `internal/server/handler/eval.go`（13 条路由：`/eval/suites` CRUD 读、`/eval/suites/{id}/cases`、`freeze`、`runs`、`rounds`、`rejudge`、`/eval/constraints`、`/eval/cases/{id}/validate`、`GET/PUT /eval/training`）。读与编辑永远可用；执行类端点缺 executor/judge 时返回 **409 并点名缺哪一半**；执行器只来自 daemon 配置，客户端不能注入（`runEvalRound` 解码到匿名 wire 结构）。
      - 训练配置：`rsi.training_assignee_type`（默认 agent）、`rsi.training_assignee_id`、`rsi.case_budget_usd`（默认 1.0）。`LoadTrainingConfig` 把"没配"与"配错"分开：缺 identity/预算 → `MissingReason()` 直接写进日志与 `GET /eval/training`；预算解析失败标 -1（不回落默认，打错字不能继承预算）。
      - 界面：`/training/eval`（套件列表/详情、用例与评分点、运行记录、冻结；训练配置缺失原因显示在页头）。
      - **未完成：judge provider**。仓库内没有任何 LLM 客户端（`internal/` 下 grep 不到 anthropic/openai/chat.completions），因此 `rejudge`/`rounds`/`validate` 目前 409。接 ACP agent 或引入 provider 是 P1 收尾的最后一块；在此之前 A6 的双向校验只能靠 `CaseJudge` 的测试替身验证行为。
    - **P1 阶段 4d 交付状态（2026-12-01）**：judge + proposer 都接到 agent 通道；默认建议身份分离。
      - `internal/service/eval_judge_agent.go`：`AgentJudge` 实现 `CaseJudge`，judge prompt **只含**「任务原文 + 产物 + rubric(id/kind/text/evidence)」，不含提案理由、重测计划、历史分数、工作流 diff（`JudgePrompt` 的结构决定了泄漏不可能发生）。输出 `JudgeOutput`（无分数/无总分），`unknown` 保留为 unknown 由准入层按 fail-closed 处理；未知 point_id 直接报错；空产物报错。
      - 判读走 **goal 流水线**（`GoalJudgeInvoker`）：建 `source_ref=rsi:judge:<nonce>` 的 goal → Activate → 轮询到终态 → 取全部 run 的 `result_summary`。这样判读与执行同一套身份/模型/机器路由；`review` 态直接报错（判读不能等人），超时报错带最后状态。
      - 案件所属项目经 context 传递（`WithEvalDomain`），保证判读 goal 建在被判项目的验收级别下（否则 hootl 项目会继承默认 hitl）。轮次/校验/重判三处调用都盖章。
      - `internal/service/eval_proposer_agent.go`：`AgentProposer` + `AskPrompt`；proposer 只看到 spec graph 与**失败用例标题**（标题可见、rubric 不可见——避免对评分点过拟合）；回包严格解析（未知字段/空 ops/缺 expected_effect/缺 retest_plan/未知 op 全部拒），然后 `StageCandidate` 走 V1–V6 + V7 落草稿。`POST /eval/suites/{id}/propose` 暴露该流程。
      - 配置：`rsi.proposer_assignee_type/id/budget_usd/timeout_seconds` 与 `rsi.judge_*` **两套独立键**（同一 agent 既提案又判读 = 自评，建议避免）。`GET /eval/training` 返回三方状态（executor/judge/proposer），各自给出缺失原因；`PUT /eval/training` 支持一次写入三个 agent，故意不硬拦相同 id——先跑通链路，再由 UI 提示补齐不同身份。
      - 队列隔离扩展到判读 goal（`rsi:judge:` 与 `rsi:training:` 同属二等公民，共享 `rsi.max_training_runs` 上限并让位生产）。
      - 界面：`/training/eval` 增加「让 agent 提案」（冻结套件可用）与三方配置状态；提案结果直接显示预期效果/重测计划。
    - **界面改版（2026-12-03）**：`/training/eval` 从"上下堆叠的单列"改为「左版本列表 + 右版本详情」主从布局；状态统一为描边 Pill（草稿/已冻结/已校验/校验未过），版本列表带选中态与钉住版本摘要；用例改成卡片行（评分点、mandatory、规则引用各自成 chip），被拒用例的 `validation_json` 折进 `<details>`；运行记录改为右对齐成本/时间的表格；训练配置改为三栏（各自显示就绪/缺失原因），接口不可用时显示「—」而不是伪装成 0/3。
    - **评测集归属与配置（2026-12-04）**：进入 `/training/eval` 默认展示全部小队/版本，不再先选项目；新建套件按「小队 → 本队工作流 → 已发布版本 → 执行项目」组织，`squad_id` 随钉住工作流落库（`project_id` 可从小队唯一项目自动带入）。「快速配置」允许三角色复用同一 agent，但提供「一键填入三个不同 agent」并在复用或未配齐时给出明确指引；配置即时重建 eval runtime，无需重启。
    - **Loop 入口守卫 + 迭代侧重 + Agent 出题（2026-12-04）**：
      - `POST /goals` 新增 transient `require_eval_suite`（不落库）：Loop 任务在解析完小队默认工作流之后，要求同一 `(squad_id, project_id, blueprint)` 至少存在一套 `frozen` 评测集；没有则 400 并指向「Loop → 评测集」。草稿只能提示先冻结，不能开训练。前端工作流卡把 `squad_id/project/最新已发布版本` 带入新建表单，并在表单顶部先展示评测集前置检查。
      - 每轮 `goal.iteration_focus` ∈ `balanced|token|tool|speed|pass_rate|quality`（train 默认 `balanced`，infer 拒绝该字段）表示**当前 Loop 轮次方向**，属于轮次而不是评测集：创建 comment 把方向与边界写进 agent 可见指令；执行器、判读器和提案器在轮次相关调用中通过上下文自动继承同一方向，不需要在评测集页重复选择。`/training/lifecycle` 回传用于轮次卡展示，下一轮继承上一轮方向。分析阶段按方向把最能推动该目标的 finding 排在前面（分数不改写），确定性提案转换也随该顺序先生成；方向只改优先级，不放宽 mandatory / judge / 质量门。
      - `POST /eval/suites/{id}/generate-cases`：人只给开发者 `direction`（+可选 `count` 1–12），用例作者复用 proposer agent，读钉住工作流的 spec、开发者方向与现有标题，输出严格 JSON（闭集 rule 引用 + 每 case 至少一个 mandatory functional）。出题不读取 Loop 轮次方向，避免把“这一轮先优化什么”误解成对评测集的额外要求。整批校验失败则整批不落库；成功也只落 `draft`，仍需逐条双向校验与人工冻结。`/training/eval` 增加方向表单、逐条校验与「校验全部草稿」，未配 proposer 时直接给快速配置入口。
      - **评测集长任务异步化（2026-12-08，Issue #10）**：生成用例、轮次执行、复评、提案、用例校验五个端点从「一次 HTTP 请求里同步跑完一个 agent 回合」剥离为 `eval_job` 表 + 后台 worker + 前端轮询。一次作者回合可能要十分钟，外层网关先超时回了 HTML 504；更糟的是 handler 用 `r.Context()`，关页即取消、用例不落库。
        - 表：`eval_job(id, suite_id, kind, subject_id, state, stage, elapsed_ms, payload, result, error, created_at, updated_at)`；`uq_eval_job_active` 是 `(suite_id, kind, subject_id) WHERE state IN ('pending','running')` 的部分唯一索引——第二次点击插入被忽略、读回同一个 id，替代原先跨整轮的 `lockSuite` 进程锁（多实例安全、重启后仍生效）。
        - 端点：`POST /eval/suites/{id}/jobs`（`{kind, input, case_id}`）与四个旧长端点都只落 job 行并回 **202** `{job_id}`；`GET /eval/jobs/{id}` 回 `state/stage/elapsed_ms/result/error`，`GET /eval/suites/{id}/jobs` 供页面重挂载时找回在飞任务。执行前的角色检查仍在入队前做（未配 executor/judge 依旧 409 并点名缺哪一半），只是不再阻塞等待。
        - worker：`EvalJobRunner` 以 `context.WithTimeout(context.Background(), 15m)` 执行原 service 调用，**不继承请求上下文**；心跳每秒写 `elapsed_ms`；终态区分 `done/failed/rejected`（`rejected` = 期间 suite 被冻结，insert 事务内的复核拒绝落库）。daemon 启动时把遗留 `pending/running` 行标 `interrupted` 并写明「重新提交」。
        - 前端：`web/lib/api.ts` 的 `api()` 加 30s AbortController；`text/html` 响应体或 504 状态一律折成 `GATEWAY_TIMEOUT` 中文提示，不再把网关页面原文抛给用户（`web/lib/gateway.ts`）。`generate-cases` 表单与单条校验改为「3s 轮询 + 可离开此页」，批量校验串行 `waitEvalJob` 后才计失败。
        - 侧重不变：出题仍只服从开发者方向、agent 只出草稿，校验/冻结节拍仍在人手里；只是等待从请求挪到了后台。
      - **训练进度上移（2026-12-04）**：`/training` 的每轮流水线收敛为「评测集 → 发起任务 → 迭代发现 → 采纳 → 下一轮」，不再重复展示与发现阶段同形的「执行进度」卡。`/training/lifecycle` 增补 `sub_goal_total/sub_goal_done/active_runs`，消息中心 `/dashboard` 用它们渲染「训练进度」看板：所有执行中、等待分析、分析中的轮次各一条进度条，按节点验收数推进并直达任务/会话。
    - 待做（阶段 5 候选）：UI 里的跑轮/漂移视图（需先有可用 judge agent）、proposer 的多轮对话式收敛、A12–A14 反刷分三件。

### 3.7 配置项（`app_settings`，非法值回落默认并记日志）

| 键 | 默认 | 范围 | 语义 |
|---|---|---|---|
| `rsi.max_patches_per_round` | **2** | 1–3 | 每轮候选数上限；语义为 1 主 + 最多 1 备，备用仅在主被拒后继续 |
| `rsi.smoke_cases` | **3** | 1–10 | 快速淘汰阶段的定向 case 数；不用于候选排序 |
| `rsi.max_auto_rounds` | 10（沿用 §14.2） | 0–N | 自动起草/提案的**成本上限**，不是收敛判据 |
| `rsi.min_pairs` | **5**（沿用 §12.5） | ≥3 | 全量配对的最小对数 |

选 2 而不是 1 或 3 的权衡：

| k | 边际成本（N=20） | 收益 | 问题 |
|---|---|---|---|
| 1 | 3+20=23 | 最省，无比较 | 一个坏提案要浪费整整一轮；失败无法当轮补救 |
| **2（主+备）** | 23，主被拒时 +23 | 保留“当轮补救”，且**不引入排序噪声** | 最坏情况多花一轮全量 |
| 3 | 3×3+20=29，排序需全量则更贵 | 多一个候选 | smoke 3 条无法排序；要真排序得对 3 个都跑全量（+40） |

结论：**2 是唯一不需要“用 3 条 case 排序”就能同时拿到探索与补救的值**，因此作为默认。
- A9 训练模式在存在 `unenforced` 约束时被拒（400 + 哪条约束/为什么）。
- A10 suite 升版后，历史分数在 API/UI 标记为“跨版本不可比”。
- A11 全流程无“合成分数”进入准入路径（代码断言）。

---

## 4. P2：收敛、度量与反刷分

### 4.1 收敛三条件（替换“近似固化即收敛”）

```
converged ≡
   结构稳定: L0 骨架最近 K 个 goal 同构 ∧ 连续 M 轮无 patch 的 expected_effect > 噪声带
 ∧ 质量稳定: 连续 M 个采纳版本的配对 delta 落在噪声带内
 ∧ 测量未饱和: 最近一轮 pass ≤ 0.9（否则先做 difficulty bump，判定暂停）
```

- 近似固化（§14.1 L0）**保留机制、降级身份**：从“收敛判据”改为“结构稳定性信号 + 触发评测”；
- 文档必须写明：**收敛相对当前 evaluator**；suite 升版即解除收敛并要求重新拉基线；
- `rsi.max_auto_rounds` 是**成本上限**，不得作为收敛判据（写进注释）。

### 4.2 难度双向调节（两条轴）

| 判定 | 诊断 | 动作 |
|---|---|---|
| pass > 0.9 且 K 轮不动 | case 饱和 | 生成 `suite v+1`（加约束/加长链路/减上下文）；基线重拉；不跨版本比 |
| pass < 0.3 | 先查 case 缺陷 | 参考实现也挂 ⇒ case 坏；双 judge 分歧高 ⇒ rubric 坏；“优化 workflow”只在前两者正常时才允许 |
| 0.3 ≤ pass ≤ 0.9 | 有效训练区 | 正常迭代 |

### 4.3 反刷分零件（本次只接三个）

1. **效率分**进 selector：`Δscore/Δeval_budget`，低于上代中位数不采纳；
2. **holdout 开门**：每 K 个采纳版本，用未参与选择的 case 重测 top-k，排名不一致者降权/移出；
3. **审计抽样**：auto-accept 抽 5–10% 人工复核，发现漏检则收紧门并记一条 finding。

（`单次尝试 / 有效预算 / cost 硬门 / cohort 冻结` 已在 P1 准入条件里体现。）

### 4.4 验收

- A12 `convergence_state` 只能在三条件同时满足时为 `converged`；suite 升版后回到 `none`。
- A13 近似固化只产 finding/草稿，不再受 `converged` 判定控制（解耦可观察）。
- A14 `rejected_novel_count`、`holes`、`saturation` 三个数出现在 RSI 报告里。

---

## 5. 明确不做（本版范围外）

| 项 | 原因 | 何时再看 |
|---|---|---|
| 规则申诉通道（agent 翻转 rule_fail） | 规则降级为提示 | `rejected_novel_count` 持续上涨且人工抽样确认误拒率高 |
| L0 反事实重算（重排已录 DAG 算新指标） | 只算结构不算质量，易越界 | P1 稳定后作 proposer 启发式 |
| 候选筛 + α/k 校正 | 主/备不做**排序**（smoke 只有 3 条，排名即噪声），故无多重比较 | 允许 3 个候选并愿意为排序跑全量时 |
| SPRT / 序贯检验 | 固定配对足够，序贯是省钱技巧 | N > 20 且评测成本痛 |
| batch 化评测（release train） | 归因复杂 | 同上 |
| MCTS / AFlow 式搜索（§14.3 远期） | 成本不成比例 | 单机不优先 |
| best checkpoint 标注（§14.4） | 与训练循环耦合浅，可独立做 | 下一轮，独立小 PR |
| 人中途等待（HOOTL 下 await_external） | 定义为 HITL | 不做 |

---

## 6. 分期与工作量（粗估）

| 期 | 内容 | 估时 | 可独立验收 |
|---|---|---|---|
| P0 | 标签不变量 + V7 + 选择过滤 + 创建契约 | 3–5 天 | A1–A5 |
| P1 | 四表 + 建集 + 训练循环 + judge + 准入执行器 | 8–12 天 | A6–A11 |
| P2 | 收敛三条件 + 三个反刷分零件 + 三个度量 | 3–5 天 | A12–A14 |
| 合计 | | **约 3 周** | |

依赖：P1 的 smoke/全量配对依赖现有 `min_pairs≥5` 语义（§12.5），不新增统计方法。

---

## 7. 已定稿与仍需注意的点

| # | 事项 | 状态 |
|---|---|---|
| 1 | `goal.category` 变派生字段（直接改判 400） | **已确认**，按本设计执行；破坏性 API 变更需同步前端/CLI/模板 |
| 2 | HOOTL 项目禁止一切 gate 节点（含 `auto` 全覆盖） | **已确认**，按本设计执行 |
| 3 | 每轮候选数 | **已确认**改为配置项 `rsi.max_patches_per_round`，默认 **2（1 主 + 1 备）**，见 §3.7 |

遗留风险（不阻塞开工，需在实现时盯）：
- `goal.category` 派生后，历史数据里存在 `category` 与 `domain` 不一致的行 → 迁移时需一次性产出**冲突清单**（按 `domain` 为准重算，列表打日志），不做静默改写。
- HOOTL 禁止 gate 后，现有 hootl 项目若绑定了含 gate 蓝图 → 迁移时列出受影响的 (domain, blueprint) 对，交由人决定“换蓝图 / 改回 hitl”，不自动改蓝图内容。
- **P0 实现落点**：冲突清单由 `service.AuditAcceptanceDrift` 在 daemon 启动时只读扫描并 Warnf 输出（goal category / schedule category / hootl+gate 三类，各带前 5 个 id），不改任何行；定时任务触发时同样按项目派生 `category`（`fireSchedule`），显式冲突的 schedule 在 Create/Update 直接 400。

---

## 附：与本文件相关的既有事实（供核对）

- `domain.acceptance_level`：`""`=待定/`hitl`/`hootl`（`internal/store/schema.sql`，校验 `internal/service/domain.go:66`）。
- `goal.category`：默认 `hitl`，注释即“人工检查点 / 无人工评审收尾”。
- 蓝图节点类型：`task / condition / router / gate / spawn / end`；`gate` 有 `actions` 与 `auto` 逃生口（`SpecGate`，`internal/service/blueprint.go:92-111`）——**仍以人工决策为默认**，故 HOOTL 下整体禁止。
- 校验：`ValidateSpec` = V1–V5（`internal/service/blueprint.go:309`），V6 是 hash 存储层，接口在 `validateContent:901`。V7 因蓝图无 `project_id` 而挂在 goal 创建（`pinnedVersionAcceptanceProblem`）与 `compileBlueprintTx` 两处。
- 创建：`skills/workloop-chat-create/SKILL.md` 现行“只问缺失字段，一次问全”。
- 收敛现状：`docs/BLUEPRINT-PROPOSAL.md` §14.1（L0/L1 双层签名）、§14.2（`rsi.max_auto_rounds` 默认 10）、§12.4（3 次同构固化）。
- 评测集现状：§14.3 方案未实施（`eval_goals` + `mode=eval` 复测 + 集合均值/符号检验）。
