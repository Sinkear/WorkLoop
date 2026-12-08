# Plan（Issue #3）：训练进度卡片移位与窄列适配

## 决策表

| 决策 | 选项 | 选择 | 理由 |
|------|------|------|------|
| 卡片位置 | A 保留全宽换样式 / B 移入右栏迭代待看之后 | B | 需求明确「同宽 + 正下方」；右栏 340px 与迭代待看天然同宽，不硬编码宽度 |
| 宽度实现 | A 显式 width / B 依赖右栏 grid | B | 与迭代待看同源，窗口缩放时不会漂移 |
| 骨架屏 | A 保留 `md:grid-cols-2` / B 单列 | B | 340px 下两列各 150px，卡片挤成条状 |
| desc 文案 | A 保留长句 / B 收敛为短句 | B | SectionCard 的 desc 在 header 内单行 truncate，长句在 340px 只剩几个字 |
| 行内长文本 | A 让其自然换行撑高 / B `min-w-0 truncate` | B | 窄列下单行高度稳定，不出现参差 |

## 改动文件

### `web/app/dashboard/page.tsx`

1. 删除 `<StatStrip />` 与两栏 grid 之间的整张「训练进度」`SectionCard`；
2. 在右栏「迭代待看」`SectionCard` 之后、「定时任务」之前插入同一张卡（title / count / action / 四分支渲染逻辑不变）；
3. 骨架屏容器 `grid gap-3 p-4 md:grid-cols-2` → `grid gap-3 p-4`（单列）；
4. 卡片 desc 由「所有正在执行、等待分析或分析中的 Loop 轮次；进度按工作流节点验收与迭代阶段推进。」收敛为「按工作流节点验收推进。」；
5. `TrainingProgressRow`：标题 span 补 `min-w-0`（让既有 `truncate` 在 flex 行内真正生效）、进度说明 `<p>` 补 `truncate`；
6. 「普通任务进行中」desc 改为「…训练进度在右边「迭代待看」下方单独展开。」

## 测试 seam

纯布局调整，无新增导出接口。seam 取页面可观察行为：卡片在 DOM 中的顺序与容器宽度类名。仓库 web 侧暂无组件测试设施（`package.json` 只有 `lib/skill-batch-sync.test.ts`），本切片以 **TypeScript 类型检查 + Next 生产构建** 作为回归闸门，并在本地起 dev server 取页面 HTML 核对顺序。