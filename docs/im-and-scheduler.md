# IM 渠道接入与计划任务

本文档介绍如何在 HyperBot 常驻 Daemon 中接入 **QQ 官方机器人 / Telegram Bot / 钉钉企业内部机器人（Stream 模式）**，以及如何使用 **计划任务（Scheduled Tasks）** 让 Agent 按时间或条件自主执行工作。

---

## 一、`adapters.json` 完整配置

外部适配器配置统一存放在 `~/.hyperbot/adapters.json`（`0600` 权限）。首次运行 `HyperBot init` 或 `HyperBot serve` 会自动生成 `http` 段；密钥与 Token 均支持字面量或 `${ENV_VAR}` 环境变量引用：

```json
{
  "http": {
    "addr": "127.0.0.1:18789",
    "token": "auto-generated-64-hex-token"
  },
  "im": {
    "channels": {
      "qq-main": {
        "type": "qq",
        "enabled": true,
        "app_id": "your-app-id",
        "app_secret": "${QQBOT_APP_SECRET}",
        "allow_users": ["YOUR_USER_OPENID"]
      },
      "tg-main": {
        "type": "telegram",
        "enabled": true,
        "bot_token": "${TELEGRAM_BOT_TOKEN}",
        "proxy": "",
        "allow_users": ["YOUR_TELEGRAM_USER_ID"]
      },
      "dt-main": {
        "type": "dingtalk",
        "enabled": true,
        "client_id": "dingxxxx",
        "client_secret": "${DINGTALK_CLIENT_SECRET}",
        "robot_code": "dingxxxx",
        "allow_users": ["YOUR_STAFF_ID"]
      }
    },
    "bindings": {
      "main": "qq-main"
    },
    "routes": [
      {
        "channel": "dt-main",
        "chat_type": "group",
        "peer_id": "cidxxxx",
        "agent_id": "ops"
      }
    ]
  }
}
```

> `im.routes` 为可选细粒度入站路由规则，按 `精确 peer > chat_type > channel 默认（bindings）` 匹配，支持单个 Agent 绑定多渠道，以及单个渠道按单聊/群聊或特定群/用户分流至不同 Agent（`chat_type: "group"` 仅允许配置在支持群聊的渠道上，如 `dingtalk`，不支持群聊的渠道会在校验与启动期直接拦截）。渠道专属字段在内存中使用 `Options` map 保存，落盘 JSON 保持扁平键展开并同时兼容读取嵌套 `"options"` 对象。

### 在 TUI 中可视化配置 `/im`

无需手写 JSON：在附着后的 TUI 中直接输入 `/im`（或 `/im <channel-name>`）即可打开渠道管理浮层：
- `Enter`：为当前 Agent 绑定 / 切换 IM 渠道
- `e`：编辑选中渠道（表单字段由平台注册元数据 `IMTypeSpec.Fields` 动态驱动，支持切换 `qq` / `telegram` / `dingtalk` 等已注册平台）
- `d`：删除未被 `bindings` / `routes` 引用的渠道
- `+ Add channel`：新增命名渠道
- `× Unbind IM channel`：解绑当前 Agent（不删渠道配置）

### 鉴权白名单与热重载

- `allow_users` 默认 **fail-closed（拒绝所有未知用户）**；
- 留空时给机器人发任意消息，机器人会直接回复你的用户 ID（QQ 为 `user_openid`，Telegram 为 `user_id`，钉钉为 `staff_id`）；
- 将 ID 填入 `allow_users` 保存后，**下一条消息自动热生效**，无需重启 `HyperBot serve`；
- 如需放行所有人，可显式配置 `["*"]`。

### 渠道能力与内置指令

| 特性 | QQ 官方机器人 | Telegram Bot | 钉钉企业内部机器人 |
|------|---------------|--------------|--------------------|
| **连接方式** | 官方 Bot WebSocket（`GoQQBot`） | 零三方依赖 HTTP 长轮询（`getUpdates`），支持 `http`/`https`/`socks5` 代理 | Stream WebSocket 长连接（复用 `gorilla/websocket`，无需公网 IP） |
| **主动发消息 / 附件** | 动态暴露 `send_message` 工具，支持文本、图片与分片上传文件 | 动态暴露 `send_message` 工具，自动 Markdown → HTML 分片与流式附件上传 | 未过期纯文本优先 `sessionWebhook`；过期/定时任务/附件走 OpenAPI（`oToMessages/batchSend`、`groupMessages/send`、`media/upload`） |
| **入站媒体与引用** | 支持图片/附件流式下载及引用消息上下文还原 | 支持 `getFile` 附件下载（自动脱敏 `bot_token`）及引用消息上下文还原 | 支持 `picture`/`file`/`audio`/`video`/`richText`（经 `messageFiles/download` 两阶段下载）及引用消息还原 |
| **会话隔离** | 单聊/群聊统一使用 `<channelId>:<chatType>:<peerId>` 作为 `UserID`（如 `qq:<app_id>:c2c:<peer>`、`qq:<app_id>:group:<group_id>`），`/new` 生成 `<channelId>:<chatType>:<peerId>:<短UUID>` 新会话并自动迁移该聊天的计划任务；群内消息自动附带 `from: <sender>` 发送者标识 | 规则同左（如 `telegram:<bot_id>:c2c:<chat_id>`、`telegram:<bot_id>:group:<chat_id>`） | 规则同左（如 `dingtalk:<client_id>:c2c:<staff_id>`、`dingtalk:<client_id>:group:<conversation_id>`） |
| **内置私聊指令** | `/new`（空闲时开启新会话，保留长期记忆并迁移计划任务）、`/goal <目标>`、`/stop`、`/reload`、`/help`（自动同步指令面板） | 同左（自动注册 `setMyCommands`） | 同左（群聊需 `@机器人` 触发） |

> 仅绑定或命中路由的已启用 IM 渠道会话才会动态暴露 `send_message` 工具；TUI 会话与未绑定 Agent 保持完全干净。

### 钉钉开发者后台准备

1. 创建**企业内部应用**，在「凭证与基本信息」获取 `Client ID`（AppKey）与 `Client Secret`（AppSecret）；
2. 添加**机器人**能力，消息接收模式选择 **Stream 模式**；
3. 开通机器人发消息权限（`qyapi_robot_sendmsg`，用于主动推送、定时任务和附件发送）；
4. **发布应用版本**后，在 `HyperBot init` 或 TUI `/im` 中填写必填项 `client_id` / `client_secret` / `robot_code`。

---

## 二、计划任务（Scheduled Tasks）

HyperBot 内置独立平权适配器 `service/adapter/scheduler`，由常驻 Daemon 每 5 秒驱动一次单线程调度循环，任务状态原子持久化于 `~/.hyperbot/state/schedules.json`（`0600`）。

### 两种执行模式

1. **自然语言计划任务（仅配 `prompt`）**：
   - 无需写任何脚本，直接指定周期 Cron、绝对时间或相对延迟；
   - 到点后自动在发起该任务的原会话中唤醒主 Agent 执行指令（日报汇总、待办提醒、定时资料整理、延迟跟进等），若会话绑定了 IM 会同步把结果推送到手机。
2. **可选 Shell 预检门控（`command` + `prompt`）**：
   - 适用于高频轮询或条件触发场景（如每 5 分钟检查服务状态、新日志、仓库/目录变化等），借鉴 Claude Code Hook 的静默门控设计：
   - 到点后先在本地直接执行 `command`；**`exit 0` 且 stdout 为空时以 0 Token 静默跳过**，不唤醒模型、不打扰用户；
   - **产生 stdout 输出或非零退出码**时，才携带截取的输出（16KB UTF-8 预算）与退出码唤醒原会话交由 Agent 处理。

### 与用户对话零冲突：双轨隔离队列

当计划任务触发时，如果用户刚好正在和同一个 Agent 对话：
- 计划任务通过独立的**顺延队列（Deferred Queue）**排队，**绝不混入用户的轮中插队（Steer）队列**，也不会被 `↑` / `ESC` 撤回或打断草稿；
- TUI 会以独立的只读灰条 `Scheduled N pending · runs after turn` 提示待执行的计划任务；
- 待当前对话轮次及用户排队全部完成后，再按 FIFO 逐条独立接力执行。

### 直接用自然语言管理计划任务

不需要手动编辑 `schedules.json`，直接对主 Agent 说即可（主 Agent 内置 `schedule_upsert` / `schedule_list` / `schedule_delete` 工具，自动绑定当前会话上下文）：

- **周期性自然语言任务**：
  > “每个工作日早上 9 点帮我整理过去 24 小时的 git log 和待办清单。”
- **一次性定时提醒 / 延迟跟进**：
  > “30 分钟后检查刚才发布的构建状态并告诉我结果。”
- **高频条件触发（可选 0-Token 预检脚本）**：
  > “每 5 分钟跑一次 `./scripts/healthcheck.sh`，正常静默，有输出或失败就排查日志并通知我，冷却时间 30 分钟。”

### 支持的触发参数

| 字段 | 示例 | 说明 |
|------|------|------|
| `cron` | `"0 9 * * 1-5"`、`"@hourly"` | 标准 5 段 crontab（最小间隔 1 分钟，可选 `timezone` 如 `"Asia/Shanghai"`） |
| `run_at` | `"2026-12-23 09:00:00"` / RFC3339 | 一次性绝对触发时间 |
| `run_after` | `"30m"`、`"2h"` | 一次性相对延迟时间 |
| `command` | `"./scripts/check.sh"` | 可选预检命令；`exit 0` 且空 stdout 时 0 Token 跳过 |
| `cooldown_sec` | `1800` | 同一任务连续唤醒主 Agent 的最小冷却间隔（秒），防高频重复触发 |

### 生命周期与自动清理

- 一次性任务（`run_at` / `run_after`）正常完成（`submitted` / `silent`）后自动删除；
- 异常或过期终态的一次性任务（`error` / `expired` / `cancelled` / `skipped_cooldown`）默认保留 **7 天**以便排查，到期后在启动对齐、定时扫描及新建任务时自动清理；
- 周期性 `cron` 任务（含暂停态）及未到期的暂停一次性任务永不自动删除，`/new` 会话切换时也会跳过已进入终态的一次性任务。
