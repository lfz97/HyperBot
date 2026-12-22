# HyperBot

一个运行在终端里的多 Agent AI 助手：支持 OpenAI / Anthropic 多模型、目录式多 Agent 隔离、MCP 工具接入、本地命令执行、后台 Worker 与长期记忆，单文件部署、开箱即用。

## 核心特性

- **多 Agent 目录包与无状态网关**：每个 Agent 独立打包在 `~/.hyperbot/agents/<agent-id>/`（支持 `HYPERBOT_HOME` 覆盖根目录），互不干扰地隔离配置清单、人设、技能、持久化会话库与长期记忆库；按需单飞惰性启动，支持跨 Agent / 跨会话并发运行与 `/agent` 实时无缝切换
- **分层人设与宿主自管**：按 `SOUL.md`（人设语气）→ `AGENTS.md`（作业规范）→ `USER.md`（私有优先，回落全局）自动拼装人设，支持可选 `WORKER.md` 定制后台 Worker 提示词；新 Agent 缺失人设时自动注入引导信号，主 Agent 内置 `gateway_*` / `mcp_*` 宿主工具以创建新 Agent 或调整自身 MCP 清单（绝不修改 `gateway.json`）
- **多模型预设池**：在 `gateway.json` 中统一维护多套 OpenAI（GPT、DeepSeek 等）与 Anthropic Claude 模型预设，DeepSeek 自动适配，支持自定义认证头 `auth_header` 与推理强度 `reasoning_effort`
- **MCP 工具接入**：在每个 Agent 自己的 `agent.json` 中通过 JSON 列表配置 SSE / Streamable HTTP / stdio 三种传输方式的 MCP 服务，支持按服务单独配置 `timeout`
- **本地命令执行**：内置命令生命周期工具（提交 → 状态 → 输出 → 干预 → 终止），基于 PTY 支持 `ssh`、`sudo` 等交互式命令，主 Agent 与后台 Worker 各自持有独立命令作业表
- **后台任务（TaskRun）**：主 Agent 可将重任务或并行调研委派给同配置、独立工具沙箱的后台 Worker 执行，并在需要时查询状态或读回子会话完整记录
- **多模态读图**：开启模型 `vision` 后主 Agent 提供 `view_image` 工具，本地图片按文件头识别格式并自动压缩到预算内，经 steer 队列送回同一轮对话
- **上下文管理**：会话自动摘要 + 按窗口分级压缩工具结果，状态块尾部注入兼顾前缀 KV 缓存命中率
- **长期记忆**：按 Agent 隔离的持久化 SQLite 记忆，由主 Agent 通过记忆工具写入；每轮对话按用户输入与推理内容双路检索注入
- **状态栏附加**：模型调用前把 `[STATUS]` / `[TODO]` / `[MEMORY]` / `[IN-FLIGHT]` / `[GOAL]` 追加到请求尾部，随轮更新且不写入会话历史
- **技能系统**：支持私有 `<DataDir>/skills/` 与全局 `~/.hyperbot/skills/` 按优先级叠加，同名技能由 Agent 私有目录覆盖全局共享目录，外加内置 `hyperbot-guide` 宿主操作指引
- **实时流式输出**：推理过程与工具调用实时可见；思考/工具块默认折叠为单行摘要，点击块头部展开全文
- **可观测性**：可选接入 Langfuse，上报模型/工具调用 trace，并把上下文压缩的 summary/rebuild 阶段作为独立 span 呈现

## 快速开始

**环境要求**：Linux / macOS（Windows 请用 [WSL](https://learn.microsoft.com/zh-cn/windows/wsl/)，原生 Windows 不支持 PTY）、Go 1.26+ 与 C 编译器（仅源码编译时需要，SQLite 记忆服务依赖 CGO）、任意 OpenAI 兼容或 Anthropic API Key。

```bash
git clone https://github.com/lfz97/HyperBot.git
cd HyperBot
go build -o HyperBot ./cmd
./HyperBot init    # 可选：交互式 CLI 初始化向导（配置首个模型、可选 IM 渠道与 adapters.json，适合无头服务器）
./HyperBot serve   # 终端 1：启动常驻 Daemon
./HyperBot         # 终端 2：附着交互式 TUI 客户端
```

首次启动初始化流程：
1. 运行 `./HyperBot init`（别名 `onboard`）或在终端中分别启动 `./HyperBot serve` 与 `./HyperBot`：Daemon 自动初始化 `~/.hyperbot/`（可通过 `HYPERBOT_HOME` 环境变量自定义）下的 `skills/`、`state/`、`cache/`、`logs/` 与 `adapters.json`；TUI 附着时自动生成 `tui.json`（持久化客户端 `userid` 与最近使用的 `last_agent`）与独立日志 `logs/tui.log`。
2. 若尚未配置可用模型（例如跳过 `HyperBot init` 直接启动），Daemon 仍正常进入就绪态；TUI 附着后会弹出可取消（`Esc` 关闭）的 `/model` 表单引导配置首个模型预设，保存后写入 `gateway.json` 并自动生成默认 `agents/main/agent.json`。
3. 已有可用模型时不再弹出 0-Agent 命名弹窗或启动期多 Agent 选择器：若 `agents/` 下尚无任何 `agent.json`，自动创建默认 `main` Agent；存在多个 Agent 时直接进入 `tui.json` 记住的 `last_agent`（无记录或失效时回退 `main` / 首个 Agent），随时可通过 `/agent` 切换或新增 Agent。

**常用操作**：

| 操作 | 功能 |
|------|------|
| Enter | 发送消息（Shift+Enter 或 Ctrl+J 换行） |
| ESC | 关闭当前浮层，或中断当前运行中的响应 |
| `/` | 命令列表（继续输入即前缀过滤；Enter 补全选中项，再按 Enter 执行） |
| `/new` | 开始新对话并清屏（会话上下文与屏幕记录一并重置） |
| `/clear` | 清屏（只清屏幕记录，当前会话上下文保留） |
| `/resume [all]` | 恢复历史会话（默认按当前工作目录过滤，浮层内按 `Tab` 切换 `[this workspace]` / `[all workspaces]`） |
| `/agent [name\|id]` | 切换或新增 Agent（无参打开选择器：`Enter` 切换、末尾 `+ Add agent` 创建并切换；运行中 Agent 尾部带 `· running` 标记，切换不中断后台运行中的 Agent） |
| `/goal <objective>` | 为当前会话启动目标模式；目标未完成前主 Agent 不会以普通总结结束 |
| `/model [preset]` | 切换、编辑或新增模型预设（无参打开选择器：`Enter` 切换、`e` 编辑、`+ Add model` 新增并切换；热更新不重启 MCP，并写回 `agent.json`） |
| `/reload [all]` | 显式重载磁盘上的配置、MCP、技能与人设（无参仅重载当前 Agent，`/reload all` 重载全部；不中断在途轮次，旧实例在本轮结束后优雅回收） |
| 鼠标左键点击 ▸ 头部 | 展开/收起思考块与工具块（默认折叠） |
| `/exit` | 退出 |

## 部署与目录结构

单根目录组织：默认位于 `~/.hyperbot/`（可通过环境变量 `HYPERBOT_HOME` 覆盖，日志级别可通过 `HYPERBOT_LOG_LEVEL` 调整），升级或移动二进制文件不丢数据。会话库（`session.db`）不再写入业务项目工作目录。

```text
~/.hyperbot/                             # 可通过 HYPERBOT_HOME 环境变量覆盖
├── gateway.json                         # 宿主核心配置：models 模型预设池 + observability
├── adapters.json                        # 外部适配器配置：http 服务（addr/token）+ im 渠道/绑定（0600）
├── tui.json                             # TUI 客户端标识与偏好（userid / last_agent，0600）
├── USER.md                              # 全局用户画像（可选，Agent 无私有 USER.md 时回落读取）
├── skills/                              # 全局共享技能（SKILL.md）
├── state/                               # 运行态与机器维护状态（不手改、不可当缓存清理）
│   ├── daemon.json                      # 常驻 Daemon 发现文件（PID / 本机拨号地址 / Token，退出清理）
│   └── im-reply-bindings.json           # IM 会话↔渠道回复路由绑定
├── cache/                               # 可安全清理的落盘缓存
│   ├── tool-outputs/                    # 超长命令输出落盘目录（24h 自动 GC）
│   └── im-inbox/                        # IM 入站附件下载与引用索引
├── logs/                                # 按进程/模块/Agent 隔离的轮转日志（单文件 10MB × 5 份）
│   ├── daemon.log                       # Daemon HTTP/SSE、Gateway 调度、框架与全局 MCP 日志
│   ├── adapter.log                      # IM Adapter（QQ / Telegram）日志
│   ├── tui.log                          # TUI 客户端独立日志
│   └── agents/
│       └── <agent-id>.log               # 对应 Agent 的轮次、记忆、钳制、压缩与后台 Worker 日志
└── agents/
    └── <agent-id>/                      # 目录式 Agent 包（ID 须匹配 ^[a-z][a-z0-9_-]{0,31}$）
        ├── agent.json                   # 必需：name / model / http_mcp / stdin_mcp（空 {} 亦有效）
        ├── SOUL.md                      # 可选：人设语气（缺失时启用内置默认人设）
        ├── AGENTS.md                    # 可选：作业规范
        ├── USER.md                      # 可选：Agent 私有用户画像（覆盖全局 USER.md）
        ├── WORKER.md                    # 可选：追加到后台 Worker 提示词尾部
        ├── skills/                      # 可选：私有技能（同名覆盖共享 skills/）
        ├── session.db                   # 自动创建：该 Agent 的 SQLite 会话历史
        └── memory.db                    # 自动创建：该 Agent 的 SQLite 长期记忆
```

迁移只需拷贝 `~/.hyperbot/` 目录，所有 Agent、记忆与历史对话完整保留：

```bash
scp -r ~/.hyperbot user@host:~/
```

## 配置

### 1. `gateway.json`（宿主模型池与可观测性）

通过 `./HyperBot init` 或 TUI `/model` 维护，也可手动编辑后执行 `/reload`（`observability` 段改动需重启进程生效）：

```json
{
  "observability": {
    "service": "langfuse",
    "host": "",
    "public": "",
    "secret": "",
    "insecure": false,
    "enabled": false
  },
  "models": {
    "default": {
      "model": "deepseek-reasoner",
      "baseurl": "https://api.deepseek.com",
      "apikey": "your-api-key",
      "apitype": "openai",
      "auth_header": "",
      "stream": true,
      "contextwindow": 1000000,
      "maxtokens": 25600,
      "reasoning_effort": "",
      "vision": false,
      "max_view_images": 100,
      "httptimeout": 3600
    }
  }
}
```

### 2. `agents/<agent-id>/agent.json`（单个 Agent 清单）

每个存在 `agent.json` 的合法目录即被发现为一个独立 Agent（无 `agent.json` 的目录静默跳过，非法清单会在顶部通知栏给出告警并跳过）。空对象 `{}` 即为合法清单，展示名默认为 `<agent-id>`，模型预设默认为 `"default"`：

```json
{
  "name": "代码助手",
  "model": "default",
  "http_mcp": [
    {
      "enabled": true,
      "name": "my-tools",
      "type": "streamable_http",
      "endpoint": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer xxx"
      },
      "description": "示例 HTTP MCP server",
      "timeout": 120
    }
  ],
  "stdin_mcp": [
    {
      "enabled": true,
      "name": "fetch",
      "command": "uvx",
      "args": ["mcp-server-fetch"],
      "description": "示例 stdio MCP server",
      "timeout": 120
    }
  ]
}
```

| MCP 字段 | 说明 |
|----------|------|
| `enabled` | `false` 则不挂载，条目保留在配置里 |
| `name` | 在同一个 Agent 内全局唯一；工具实际调用名带 `{name}_` 前缀，避免多 server 工具重名 |
| `type` | `sse` 或 `streamable_http`（仅 `http_mcp`，缺省默认为 `streamable_http`） |
| `timeout` | **单次工具调用**的上限（秒），不是连接超时；`<= 0` 默认 120s，长耗时 server（扫描/分析类）务必调大 |

可通过对话让主 Agent 调用内置 `mcp_list` / `mcp_upsert` / `mcp_remove` 工具维护自身 MCP 清单，或手动修改 `agent.json`，修改后在 TUI 中执行 `/reload` 生效。

### 3. 可观测性（可选，Langfuse）

默认关闭，在 `.hyperbot/gateway.json` 的 `observability` 段填入信息并重启进程即可开启（`public` / `secret` / `host` 留空时会回落读取 `LANGFUSE_PUBLIC_KEY` / `LANGFUSE_SECRET_KEY` / `LANGFUSE_HOST` 环境变量；自建 HTTP 实例设 `insecure: true`）：

开启后每次模型调用与工具调用都会作为 trace 上报。上下文压缩触发时，trace 中额外出现两个阶段 span：

- `llmflow.context_compaction.create_summary` — 摘要生成
- `llmflow.context_compaction.rebuild` — 压缩后请求重建

压缩的最终结果（`success` / `no_update` / `summary_error` / `rebuild_unavailable` / `persistence_error` / `post_count_error`）以结构化日志写入 `~/.hyperbot/logs/agents/<agent-id>.log`，可直接检索：

```bash
grep "Pre-LLM context compaction result" ~/.hyperbot/logs/agents/<agent-id>.log
```

> 启用后对话内容会上报 Langfuse 服务器；敏感对话建议只使用自部署实例。

### 4. `adapters.json`（HTTP 服务与可选 IM 渠道适配器）

所有外部适配器配置统一收口在 `~/.hyperbot/adapters.json`（`0600` 权限）。首次运行 `./HyperBot init` 或 `./HyperBot serve` 时会自动初始化 `http` 段（固定监听地址默认 `127.0.0.1:18789` 与随机 64 位鉴权 Token，单次启动可通过 `--addr` / `--token` 临时覆盖）；`im` 段默认省略，不开启任何 IM 渠道。如需接入 QQ 官方机器人或 Telegram 机器人，可在 `adapters.json` 中配置 `im.channels` 与 `im.bindings`（`agent_id -> channel_name`，单个 Agent 唯一绑定一个渠道；密钥与 HTTP Token 均支持字面量或 `${ENV_VAR}` 环境变量引用；运行时会话主键分别为 `qq:<app_id>:<user_openid>` 与 `telegram:<bot_id>:<user_id>`，重命名渠道别名不丢历史）：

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
      }
    },
    "bindings": {
      "main": "qq-main"
    }
  }
}
```

以常驻 Daemon 模式启动（同时提供 HTTP/SSE 控制面与已启用的 IM 适配器）：

```bash
./HyperBot serve
```

- **动态装配**：Gateway 核心保持完全渠道无关；对已绑定启用 IM 渠道的会话，由 `ToolFilter` 动态暴露通用 `send_message` 工具并交由 IM 适配器认领投递，TUI 会话与未绑定 Agent 保持完全干净。
- **回复策略**：
  - **QQ Bot**：基于 `ProgramCX/GoQQBot` SDK 实现。Agent 可通过 `send_message` 主动发送文本、本地图片或附件，优先使用分片 multipart 上传（不再受 5 MB 直传上限限制；仅在分片接口不支持且文件不超过 5 MB 时回退 base64 直传）。文本消息默认以 Markdown（`msg_type=2`）发送，遇平台权限或语法拒绝时自动降级为纯文本（`msg_type=0`）重发（出站不附加引用灰条，避免手机/Mac QQ 对 Markdown+引用重复渲染正文）。
  - **Telegram Bot**：基于 Go 标准库 HTTP 长轮询（`getUpdates`）与 Bot API 实现，零新增外部依赖，支持可选 `proxy`（`http` / `https` / `socks5` / `socks5h`，留空走环境代理）。文本消息将常见 Markdown 转换为 Telegram HTML 发送并按 UTF-16 长度安全分片，遇 HTML 解析错误（HTTP 400）自动降级为纯文本重发；附件通过流式 multipart 上传（`sendPhoto` 失败自动回退 `sendDocument`），支持 `sendChatAction` 输入状态提示，且所有错误与日志自动脱敏 `bot_token`。
  - **通用行为**：本轮成功调用 `send_message` 后不再重复兜底；未调用或执行失败时，由适配器自动回发最终答复或错误摘要。入站 IM 消息自动附带本机接收时间戳 `[IM YYYY-MM-DD HH:MM:SS]`，运行中收到追加/插队消息时立即回复“消息已入队，请稍等。”。
- **内置私聊指令**：支持 `/goal <目标>`（写入当前会话 active goal 并立即启动执行，支持多行、引用消息与附带附件）、`/stop`（中断并清空排队）、`/reload`（仅重载当前绑定 Agent）与 `/help`（`/`、`/?` 同样返回指令清单）；`./HyperBot serve` 启动时会自动通过可选接口 `im.CommandRegistrar` 将内置指令同步到平台指令面板（QQ 单聊 `/v2/panels` 自有 `hyperbot:c2c` 面板，Telegram `setMyCommands`，失败仅告警不影响收发），其余 `/...` 指令与文件路径透传给 Agent（Telegram 会自动剥离命令后缀 `@<bot_username>`）。
- **TUI 可视化配置**：在 TUI 中输入 `/im`（或 `/im <name>` 直接绑定）即可管理 `adapters.json` 中的命名渠道池与当前 Agent 的绑定关系（`Enter` 绑定/切换、`e` 编辑、`d` 删除未绑定渠道、`+ Add channel` 新增并支持切换 `IM Type` 动态切换专属字段且名称留空自动生成、`× Unbind IM channel` 仅解绑不删配置），无需手动编辑 `adapters.json`。
- **鉴权与会话隔离**：`allow_users` 默认拒绝（fail-closed）；留空时给机器人发任意消息会直接回复你的用户标识（QQ 为 `user_openid`，Telegram 等其他平台为 `user_id`），填入 `adapters.json` 对应渠道的 `allow_users` 保存后下一条消息自动热生效（无需重启；配置 `["*"]` 可显式放行全部用户，新增/停用/解绑渠道或修改凭据/`proxy`/绑定关系仍需重启 `serve`）。每个（渠道、Bot、用户）固定使用单一连续会话，直接以 `<platform>:<account>:<user_id>`（如 `qq:<app_id>:<user_openid>`、`telegram:<bot_id>:<user_id>`）作为 `UserID` 与 `SessionID` 落入 `session.db` / `memory.db`（无额外会话状态文件）。入站附件支持无 20 MB 本地限流的流式下载（Telegram 通过 `im.AttachmentFetcher` 调用 `getFile` 下载且不把 `bot_token` 暴露到附件元数据，平台返回 4xx 如 Bot API 20 MB 上限时标记为不可重试错误并立即失败）；引用消息的文本与附件会被独立提取并通过 `cache/im-inbox/refs/` 磁盘索引复用（含出站本地文件 `origin.txt` 指针零拷贝复用，原文件删除时自动回退远端下载）。

## 状态栏附加（Status Block）

每次模型调用前，一段状态块作为 system 消息**追加在请求消息尾部**，随轮次重新生成：

| 段 | 内容 |
|----|------|
| `[STATUS]` | 当前时间、工作目录、内存占用 |
| `[TODO]` | 当前 `todo_write` 清单（TUI 的 TodoBar 直接渲染 Gateway 推送的实时清单快照） |
| `[MEMORY]` | 按本轮对话检索到的相关长期记忆（最多 10 条） |
| `[IN-FLIGHT]` | 后台 Worker 运行状态 |
| `[GOAL]` | 当前 active goal 的目标与状态（由 `/goal <objective>` 启动） |

状态块只存在于当次请求副本，**不写入会话历史**，不会污染自动摘要与上下文压缩；Worker 只注入 `[STATUS]` 基础段。追加在尾部而不是头部，是为了让稳定前缀命中自动前缀缓存（状态块每轮都变，放头部会让缓存归零）——这也是关闭框架 system 前置重排（`openai.WithOptimizeForCache(false)`）的原因。

## 从 v3 升级说明（Breaking Changes）

`v4` 对配置与多 Agent 存储结构做了破坏式重构（旧 `v3` 单 Agent 末版已归档在 Git tag `archive/v3`）：

- **配置文件拆分**：原 `.hyperbot/hyperbot.yaml` 拆分为宿主核心 `~/.hyperbot/gateway.json`、外部适配器 `~/.hyperbot/adapters.json`、Agent 级 `~/.hyperbot/agents/<agent-id>/agent.json` 与客户端 `~/.hyperbot/tui.json`，不再自动从旧 YAML 迁移。
- **会话库位置变更**：`session.db` 从项目工作目录 `<cwd>/.hyperbot/` 迁入各自 Agent 的私有数据目录 `.hyperbot/agents/<agent-id>/session.db`，不再向业务仓库写入 `.hyperbot/`，旧路径历史对话不会自动搬迁；恢复会话通过会话状态标签 `hyperbot:workspace` 默认按当前工作目录过滤（支持 `/resume` 内按 `Tab` 或 `/resume all` 查看跨项目历史）。

## 许可证

MIT
