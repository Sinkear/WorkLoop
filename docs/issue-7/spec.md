# Spec（Issue #7）：Loop 视图每个项目增加 list 收缩按钮，缩短页面长度

> 来源：Issue #7 需求 + Issue Agent 已发布的 Spec（comment 208005212）。本文件是 Coding Agent 的落地口径，不改变需求边界。

## 目标

Loop 工作台 Loop 视图（`web/app/training/page.tsx`）中，每个工作流卡片（`WorkflowCard`）新增收缩/展开控制；收起后仅保留标题、状态徽标、摘要行与操作按钮，隐藏下方评测集、训练全过程与轮次列表，显著缩短页面纵向长度。

## 现状（代码定位）

| 区块 | 位置 | 现状 |
|------|------|------|
| 卡片标题区 | `page.tsx` `WorkflowCard` 的 `<header>` | 常驻可见（图标、名称、徽标、摘要行、操作按钮） |
| 评测集 bar | `page.tsx` `header` 之后 `bg-surface-2/20` 区块 | 无条件渲染 |
| 训练全过程 bar + 轮次列表 | `page.tsx` `group.loops` 映射 / 空态 | 无条件渲染 |

## 期望行为

1. 每张卡片 header 右侧有可见的收缩/展开按钮，带 `aria-expanded` 与描述性 `aria-label`（「收起/展开 <项目名>」）；
2. 收起后仅保留标题、状态徽标、摘要行与操作按钮；评测集 bar、训练全过程 bar、轮次列表（含空态）全部隐藏，卡片 header 底部边框同步移除（避免残留悬挂线）；
3. 展开后内容与改动前完全一致，无样式/交互回归；按钮图标（`ChevronDown`）随状态旋转 -90° 并切换文案；
4. 收缩状态以 `group.key` 为键写入 `localStorage`，刷新/再次进入保持；无记录时默认展开；
5. 过滤/搜索切换项目列表后，各卡片折叠状态仍对应其项目（键按 `group.key` 隔离）；
6. SSR/首帧不因访问 `localStorage` 报错；读取/写入失败（隐私模式、配额满、脏数据）不影响交互。

## 非目标

- 不改消息中心（`/dashboard`）、成本（`/costs`）等其他视图；
- 不改后端数据结构、查询逻辑或 `TrainingLoop` 类型；
- 不做「全局一键收起全部」、不做服务端持久化（仅本地 `localStorage`）。