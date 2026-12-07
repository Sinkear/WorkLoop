---
name: workloop-platform
title: 平台状态与管家操作
description: 当用户询问 WorkLoop 平台自身状态（实践模板/已加入徽标、任务、项目、小队、工作流、RSI、运行情况），或要求解除加入等平台管理操作时触发。先查控制面事实，禁止猜数据库、硬编码端口或克隆无关仓库。
---

# 平台状态与管家操作

WorkLoop 的聊天执行面与控制面分离。平台自身的事实（实践模板、已加入状态、任务、项目、小队、工作流、RSI）只存在于控制面；你必须通过 `workloop` CLI 查询，不要从聊天目录、SQLite、日志或无关仓库里猜。

## 判断顺序

1. **先判断问题是不是平台自身状态。** 如果是，进入第 2 步；如果是代码或仓库内容问题，才使用工作区工具。
2. **一条命令拿全貌：** 先跑 `workloop platform overview`。它一次返回任务、智能体、小队、项目、定时任务、实践模板和 RSI 概览。
3. **再查具体对象：**
   - 实践/徽标：`workloop template list [--type project|squad|agent|workflow]`
   - 单条实践：`workloop template show <kind> <id>`
   - 训练/RSI：`workloop rsi overview --days 30` 或 `workloop rsi sessions --limit 20`
   - 任务：`workloop goal list` / `workloop goal status <id>`
   - 小队：`workloop squad list` / `workloop squad detail <name>`
   - 项目：`workloop domain list`
   - 工作流：`workloop blueprint list`
4. **查询失败就说清缺什么。** 例如 CLI 不在 PATH、控制面不可达、模板源未配置。不要改用盲试（克隆无关仓库、翻 draw.io、读 `viking://`）来“碰答案”。

## 已加入 / 解除加入

`workloop template list` 的每条实践都带一个可选的 `applied` 对象：

```json
{"kind":"project-template","id":"xhs-creator","applied":{"entity_id":"...","name":"小红书创作项目（缺陷版）"}}
```

- `applied` 存在 = 卡片显示「已加入」。
- 用户说“revert 已加入符号 / 解除加入”时，先用 `template list` 找到准确的 `kind` 和 `id`，复述将解除的实践名与副本名，等用户确认。
- 用户确认后执行 `workloop template detach <kind> <id>`。
- 解除加入**只清徽标，不删除副本**。回复里要明确说明这一点，并给出副本入口：项目 `/projects/<entity_id>`、小队 `/squads/<entity_id>`、工作流 `/workflows/<entity_id>`。
- 解除后可再次 apply；如果副本此前已被删除，控制面会在下一次列表时自动清掉过期记录。

## 创建与管理

- 创建任务/项目/小队/智能体/定时任务/团队/工作流，用 `workloop create ...`，并遵循 `workloop-chat-create` 的“先讲规格、等确认、再创建”。
- 删除、取消、发布、解除加入等有后果的操作，一律先确认再执行。
- 不把 `WORKLOOP_API_TOKEN`、worker token、git token 打印到回复或日志里。

## 边界

- 地址只由 `$WORKLOOP_SERVER_URL` 决定；不要硬编码 `47813`、`17450` 等端口。
- 不直接读 `.workloop/workloop.db`；SQLite 可能读到 WAL 旧状态，执行面也未必有该文件或 `sqlite3`。
- 不直接拼 curl 路由；CLI 已封装认证、地址和输出格式。
- 平台问题不要漂移到克隆业务仓库：先查控制面，再决定是否需要工作区内容。
