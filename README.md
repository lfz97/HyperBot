# HyperBot

一个运行在终端里的 AI Agent 助手：支持 OpenAI / Anthropic 多模型、MCP 工具接入、本地命令执行与长期记忆，单文件部署、开箱即用。

## 核心特性

- **多模型**：兼容 OpenAI 接口（GPT、DeepSeek 等）与 Anthropic Claude，改一行配置即可切换，DeepSeek 自动适配
- **MCP 工具接入**：支持 SSE / Streamable HTTP / stdin 三种传输方式，通过 YAML 列表配置任意数量的工具集
- **本地命令执行**：内置命令生命周期工具（提交 → 状态 → 输出 → 干预 → 终止），基于 PTY 支持 `ssh`、`sudo` 等交互式命令，Agent 可自主完成"写代码 → 编译 → 运行 → 调试"闭环
- **多模态读图**：开启 `model.vision` 后提供 `view_image` 工具，模型按路径读取本地图片（魔数识别格式、自动压缩到预算内），图片经 steer 队列作为 user 消息送回同一轮对话，不新起回合
- **上下文管理**：会话自动摘要 + 按窗口分级工具结果压缩，长对话兼顾 KV 缓存稳定性且不撑爆上下文窗口
- **长期记忆**：持久化 SQLite 记忆，由 agent 通过记忆工具写入；每轮对话按当前上下文自动检索注入
- **状态栏附加**：模型调用前把 `[STATUS]` / `[TODO]` / `[MEMORY]` / `[IN-FLIGHT]` / `[GOAL]` 追加到请求尾部，时间、目录、内存、计划、记忆、后台任务与当前目标随轮更新，且不进会话历史
- **技能系统**：在 `.hyperbot/skills/` 下添加 `SKILL.md` 即可注入领域知识
- **实时流式输出**：推理过程与工具调用实时可见；思考/工具块默认折叠为单行摘要，点击块头部展开全文
- **可观测性**：可选接入 Langfuse，上报模型/工具调用 trace，并把上下文压缩的 summary/rebuild 阶段作为独立 span 呈现

## 快速开始

**环境要求**：Linux / macOS（Windows 请用 [WSL](https://learn.microsoft.com/zh-cn/windows/wsl/)，原生 Windows 不支持 PTY）、Go 1.26+（仅编译需要）、任意 OpenAI 兼容或 Anthropic API Key。

```bash
git clone https://github.com/lfz97/HyperBot.git
cd HyperBot
go build -o HyperBot ./cmd
./HyperBot
```

首次运行自动生成 `.hyperbot/hyperbot.yaml` 并弹出 TUI 配置页，填入模型信息提交即可使用；也可按 ESC 退出，手动编辑配置文件后再次运行（完整字段见[配置](#配置)）。

**常用操作**：

| 操作 | 功能 |
|------|------|
| Enter | 发送消息（Shift+Enter 换行） |
| ESC | 中断当前响应 |
| `/` | 命令列表（继续输入即前缀过滤；Enter 补全选中项，再按 Enter 执行） |
| `/new` | 开始新对话并清屏（会话上下文与屏幕记录一并重置） |
| `/clear` | 清屏（只清屏幕记录，会话上下文保留） |
| `/goal <objective>` | 为当前会话启动目标模式；目标未完成前主 Agent 不会以普通总结结束 |
| `/resume` | 恢复历史会话（弹框选择） |
| 鼠标左键点击 ▸ 头部 | 展开/收起思考块与工具块（默认折叠） |
| `/exit` | 退出 |

## 部署

单文件部署：一个二进制 + 一个 `.hyperbot/` 配置目录就是完整运行实例，无需 Docker、数据库或任何运行时依赖，对所在目录仅要求可读写。

```bash
# 放到任意目录直接运行，首次运行自动生成配置目录
./HyperBot
```

迁移只需拷贝两样东西，所有数据（配置、长期记忆、技能）完整保留：

```bash
scp HyperBot user@host:/opt/hyperbot/
scp -r .hyperbot user@host:/opt/hyperbot/
```

## 配置

`.hyperbot/hyperbot.yaml` 首次运行自动生成（文件不带注释，字段说明以本文为准）。两种配置方式：

- **TUI 配置页**：首次启动自动弹出，填模型四项（model / baseurl / apikey / apitype）提交即可，其余字段取模板默认值
- **手动编辑**：直接改 `hyperbot.yaml`，保存后下一轮对话自动生效（无需重启；observability 段除外，需重启进程）。完整字段见下方[完整配置示例](#完整配置示例)

### MCP 工具接入

MCP server 在配置文件的两个列表里声明，`enabled: true` 的挂载为工具集：

```yaml
# HTTP 传输：sse / streamable_http
http_mcp:
  - enabled: true
    name: "my-tools"              # 必须全局唯一，决定工具前缀 {name}_{toolName}
    type: "streamable_http"       # sse 或 streamable_http
    endpoint: "http://127.0.0.1:8080/mcp"
    headers: {"Authorization": "Bearer xxx"}   # 可选，自定义请求头
    description: "示例 HTTP MCP server"
    timeout: 120                  # 单次工具调用超时（秒）

# stdio 传输：每个 server 一个子进程
stdin_mcp:
  - enabled: true
    name: "fetch"
    command: "uvx"
    args: ["mcp-server-fetch"]
    description: "示例 stdio MCP server"
    timeout: 120
```

| 字段 | 说明 |
|------|------|
| `enabled` | `false` 则不挂载，条目保留在配置里 |
| `name` | 全局唯一；工具实际调用名带 `{name}_` 前缀，避免多 server 工具重名 |
| `type` | `sse` 或 `streamable_http`（仅 http_mcp） |
| `timeout` | **单次工具调用**的上限（秒），不是连接超时；不填默认 120，长耗时 server（扫描/分析类）务必调大 |

MCP 配置改动下一轮对话自动生效（每轮自动重载配置与工具集），无需重启。

### 可观测性（可选）

默认关闭，配置 `.hyperbot/hyperbot.yaml` 的 `observability` 段即可开启（改动需重启进程生效）：

```yaml
observability:
  service: "langfuse"
  host: "cloud.langfuse.com:443"   # 自建实例用 host:port，并设 insecure: true
  public: ""                       # 留空则读 LANGFUSE_PUBLIC_KEY
  secret: ""                       # 留空则读 LANGFUSE_SECRET_KEY
  insecure: false
  enabled: true
```

开启后每次模型调用与工具调用都会作为 trace 上报。上下文压缩触发时，trace 中额外出现两个阶段 span：

- `llmflow.context_compaction.create_summary` — 摘要生成
- `llmflow.context_compaction.rebuild` — 压缩后请求重建

压缩的最终结果（`success` / `no_update` / `summary_error` / `rebuild_unavailable` / `persistence_error` / `post_count_error`）以结构化日志写入 `hyperbot.log`，可直接检索：

```bash
grep "Pre-LLM context compaction result" hyperbot.log
```

> 启用后对话内容会上报 Langfuse 服务器；敏感对话建议只使用自部署实例。

### 完整配置示例

```yaml
user:
  userid: "8f14e45f-ea3b-4c2d-9a76-5c1f0a2b3c4d"   # 首次运行自动生成的 UUID
model:
  model: "deepseek-reasoner"
  baseurl: "https://api.deepseek.com"
  apikey: "your-api-key"
  apitype: "openai"                # openai 或 anthropic
  anthropicAuthHeaderTransfer: false   # anthropic 认证方式：true=Bearer；false=X-Api-Key
  contextwindow: 1000000              # 上下文窗口，影响自动摘要触发时机
  stream: true                     # 流式输出
  maxtokens: 25600                 # 单次请求最大生成 token 数（Claude 3.5 及更老模型需 ≤8192）
  httptimeout: 3600                # HTTP 请求超时（秒）
  show_reasoning: true             # 显示推理内容
  reasoning_effort: max            # 思考强度 low/medium/high/max，留空不下发
  vision: false                    # 多模态读图：仅多模态模型开启，注册 view_image 工具（原始 ≤32MB，自动压缩到 base64 ≤2MB）
  max_view_images: 100             # 请求视图最多保留的图片数（超出丢最旧），单轮投递也以此为上限；0 表示不限制
http_mcp:                          # 可选，不配就删掉这段
  - enabled: true
    name: "my-tools"               # 全局唯一，决定工具前缀 {name}_{toolName}
    type: "streamable_http"        # sse 或 streamable_http
    endpoint: "http://127.0.0.1:8080/mcp"
    headers: {}                    # 可选，如: {"Authorization": "Bearer xxx"}
    description: "示例 HTTP MCP server"
    timeout: 120
stdin_mcp:                         # 可选，不配就删掉这段
  - enabled: true
    name: "fetch"
    command: "uvx"
    args: ["mcp-server-fetch"]
    description: "示例 stdio MCP server"
    timeout: 120
observability:                     # Langfuse trace 上报，默认关闭，见上文「可观测性」
  service: "langfuse"
  host: ""
  public: ""
  secret: ""
  insecure: false
  enabled: false
```

## 状态栏附加（Status Block）

每次模型调用前，一段状态块作为 system 消息**追加在请求消息尾部**，随轮次重新生成：

| 段 | 内容 |
|----|------|
| `[STATUS]` | 当前时间、工作目录、内存占用 |
| `[TODO]` | 当前 todo_write 清单（TUI 的 TodoBar 独立从消息记录中提取同一份清单） |
| `[MEMORY]` | 按本轮对话检索到的相关长期记忆（最多 10 条） |
| `[IN-FLIGHT]` | 后台任务运行状态 |
| `[GOAL]` | 当前 active goal 的目标与状态（由 `/goal <objective>` 启动） |

状态块只存在于当次请求副本，**不写入会话历史**，不会污染自动摘要与上下文压缩；Worker 只注入 `[STATUS]` 基础段。追加在尾部而不是头部，是为了让稳定前缀命中自动前缀缓存（状态块每轮都变，放头部会让缓存归零）——这也是关闭框架 system 前置重排（`openai.WithOptimizeForCache(false)`）的原因。

## 许可证

MIT
