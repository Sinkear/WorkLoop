# Spec（Issue #3）：「训练进度」调到「迭代待看」下方，同宽小框

> 来源：Issue #3 需求 + Issue Agent 已发布的 Spec（comment 207954844）。本文件是 Coding Agent 的落地口径，不改变需求边界。

## 目标

Loop 工作台消息中心（`web/app/dashboard/page.tsx`）的「训练进度」区块，从两栏 grid 之上的**全宽 SectionCard**，改为右侧 **340px 窄列**内、「迭代待看」正下方的同宽小框。

## 现状（代码定位）

| 区块 | 位置 | 宽度 |
|------|------|------|
| 训练进度 | `page.tsx` `<StatStrip />` 之后、`xl:grid-cols-[minmax(0,1fr)_340px]` grid 之前 | 全宽 |
| 迭代待看 | grid 右栏 `<div className="space-y-4">` 第一张卡 | 340px |

## 期望行为

1. 训练进度与迭代待看同处右栏，天然同宽；
2. 顺序为「迭代待看 → 训练进度 → 定时任务」；
3. 训练进度的加载骨架屏、错误态、空态、列表四个分支保持可用；
4. 340px 宽度下长标题 / 进度说明用省略号截断，不产生横向溢出；
5. 「普通任务进行中」卡片里「训练进度在上方单独展开」的过时文案同步更新。

## 非目标

- 不改训练进度数据获取（`useTrainingLifecycle`）、轮次排序、`trainingProgress` 阶段计算；
- 不改 `TrainingProgressRow` 的交互（整行 Link 跳转）；
- 不改其它卡片内容与后端接口。