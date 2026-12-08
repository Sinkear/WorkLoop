# Task（Issue #7）

- [x] T1 新增 `web/lib/collapsed-prefs.ts`：存储键生成、读取、写入（SSR 防御 + 异常降级）
- [x] T2 先写失败测试 `web/lib/collapsed-prefs.test.ts`（red），再实现使通过（green）
- [x] T3 `WorkflowCard` 引入 `collapsed` 状态 + 挂载后回读记忆（默认展开）
- [x] T4 header 增加收缩/展开按钮：`aria-expanded`、`aria-label`、`ChevronDown` 旋转、文案切换
- [x] T5 详情区（评测集 bar / 训练全过程 bar / 轮次列表与空态）按状态条件渲染；header 底边框同步
- [x] T6 验证：`npm test`（48 通过）、`npm run build`（类型检查 + Next 构建）