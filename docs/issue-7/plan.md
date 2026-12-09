# Plan（Issue #7）：卡片折叠控制与本地记忆

## 方案概述

折叠状态完全封装在 `WorkflowCard` 内部，不触碰 `buildGroups` 与数据流：`useState` 承接运行时状态（默认展开），`useEffect` 在挂载后从 `localStorage` 按 `group.key` 回读；header 增加切换按钮，详情区按状态条件渲染。`localStorage` 读写抽成无依赖纯函数模块，便于单测与 SSR 防御。

## 实现路径

1. **`web/lib/collapsed-prefs.ts`（新增）**
   - `collapsedStorageKey(groupKey)`：`loop-collapsed:` + `encodeURIComponent(groupKey)`，特殊字符安全、各项目互不串号。
   - `readCollapsedFlag(groupKey)`：无 `window`（SSR）、无记录、读取抛错一律回落「展开」。
   - `writeCollapsedFlag(groupKey, collapsed)`：收起写 `"1"`，展开删除记录（回到默认）；写入失败静默降级为内存态。
2. **`web/app/training/page.tsx` · `WorkflowCard`**
   - `useState(false)` + `useEffect(() => setCollapsed(readCollapsedFlag(group.key)), [group.key])`：首帧与 SSR 均按展开渲染，避免 hydration 不一致。
   - header 右侧新增切换按钮（`ChevronDown`，`aria-expanded`、`aria-label`、`title`）；收起时图标 `-rotate-90`、文案「展开」。
   - header 底部边框改为条件类（收起时移除），避免最后一块残留分隔线。
   - 评测集 bar、训练全过程 bar、轮次列表/空态整体包裹 `{collapsed ? null : (<>…</>)}`。
3. **`web/lib/collapsed-prefs.test.ts`（新增）**：`node:test` + 最小 `localStorage` 替身，覆盖默认展开、读写回环、按 key 隔离、特殊字符键、SSR 无 window、读写抛错降级。

## 关键决策

| 决策 | 选项 | 选择 | 理由 |
|------|------|------|------|
| 默认状态 | 默认展开 / 默认收起 | 默认展开 | 不改变现有首屏预期，信息不被突兀隐藏 |
| 持久化 | localStorage / 服务端 | localStorage | 满足「刷新保持」，零后端改动；SSR 首帧仍按展开渲染 |
| 折叠范围 | 仅轮次 / 含两条 bar | 含评测集与全过程 bar | 真正缩短页面长度 |
| 存储键 | 全局 / 按 group.key | 按 `group.key`（编码） | 各项目独立记忆，过滤后不串号 |
| 失败语义 | 抛错 / 静默降级 | 静默降级 + 展开为安全默认 | 存储异常不得隐藏内容或打断交互 |

## 影响面与回归风险

- 仅 `WorkflowCard` 渲染分支变化，`buildGroups`、过滤、数据查询不受影响。
- 折叠不隐藏 header 上的「去拍板 / 打开工作流 / 新建训练任务」，关键入口始终可达。
- `web/package.json` 的 test 脚本已在基线（`e72a0d3`）含 `--experimental-strip-types` 且 glob `lib/*.test.ts`，新测试自动纳入，无需改动。