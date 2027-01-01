# 配置与部署参考

本文档汇总 HyperBot 的目录布局、配置文件字段、跨平台系统服务运维与进阶机制；快速上手与产品概览请见 [README.md](../README.md)。

---

## 目录结构与迁移

HyperBot 采用纯 7 目录单根目录组织，默认位于 `~/.hyperbot/`（可通过 `--home` 或 `HYPERBOT_HOME` 覆盖，日志级别可通过 `--log-level` 或 `HYPERBOT_LOG_LEVEL` 调整），根目录不再放置任何 JSON 配置或全局画像/技能。会话库、记忆库与私有技能全部归口于 Agent 私有目录，不会向业务代码仓库写入 `.hyperbot/`。

```text
~/.hyperbot/                             # 可通过 --home / HYPERBOT_HOME 覆盖
├── gateway/                             # Gateway 核心模块（0700，Agent 工具完全禁止读写）
│   ├── gateway.db                       # SQLite（0600，WAL + FK）：models / mcp_servers / agents / agent_mcps
│   └── observability.json               # 可选：Langfuse 启动配置（缺省不创建；损坏时拒绝启动）
├── http/                                # HTTP/SSE 控制面配置（0700，Agent 工具完全禁止读写）
│   └── config.json                      # 监听地址与鉴权 Token（0600）
├── adapters/                            # 业务适配器配置与状态（0700，Agent 工具完全禁止读写）
│   ├── im/
│   │   └── im.db                        # SQLite（0600）：IM channels（含 1:1 agent_id 绑定）/ auto-managed sessions
│   └── scheduler/
│       └── scheduler.db                 # SQLite（0600）：定时自主任务持久化存储
├── agents/
│   └── <agent-id>/                      # 目录式 Agent 包（ID 须匹配 ^[a-z][a-z0-9_-]{0,31}$）
│       ├── SOUL.md                      # 可选：人设语气（缺失时启用内置默认人设）
│       ├── AGENTS.md                    # 可选：作业规范
│       ├── USER.md                      # 可选：Agent 私有用户画像（无全局回落）
│       ├── WORKER.md                    # 可选：追加到后台 Worker 提示词尾部
│       ├── skills/                      # 可选：Agent 私有技能（SKILL.md，无全局共享）
│       ├── session.db                   # 自动创建：SQLite 会话历史（Agent 工具禁止读写）
│       └── memory.db                    # 自动创建：SQLite 长期记忆（Agent 工具禁止读写）
├── run/                                 # 进程运行态与客户端偏好（0700，自动托管）
│   ├── daemon.json                      # 常驻 Daemon 发现文件（PID / 本机地址 / Token，退出清理）
│   └── tui.json                         # TUI 客户端标识与偏好（userid / last_agent，0600）
├── cache/                               # 可安全清理的落盘缓存
│   ├── tool-outputs/                    # 超长命令输出落盘目录（24h 自动 GC）
│   └── im-inbox/                        # IM 入站附件下载与引用索引
└── logs/                                # 按进程/模块/Agent 隔离的轮转日志（10MB × 5 份）
    ├── daemon.log                       # Daemon HTTP/SSE、Gateway 调度、框架与全局 MCP 日志
    ├── adapter.log                      # IM（QQ / Telegram / 钉钉）与 Scheduler 适配器日志
    ├── tui.log                          # TUI 客户端独立日志
    └── agents/
        └── <agent-id>.log               # 对应 Agent 的轮次、记忆、上下文压缩与后台 Worker 日志
```

> Agent 工具侧受严格路径隔离保护：`gateway/`、`http/`、`adapters/`、`run/`、其他 Agent 的 `agents/<other>/` 以及本 Agent 的 `session.db` / `memory.db` 均禁止直接读写与删除；仅允许维护自身目录下的 `SOUL.md` / `AGENTS.md` / `USER.md` / `WORKER.md` / `skills/`，以及通过宿主工具或 TUI 管理库表数据。

跨机器迁移只需拷贝 `~/.hyperbot/` 整个目录，所有模型、MCP、Agent、记忆、历史会话、IM 渠道绑定与定时任务即可完整保留：

```bash
scp -r ~/.hyperbot user@host:~/
```

---

## 1. `gateway/gateway.db` 与可选 `gateway/observability.json`

### 模型预设池（`models` 表）

模型预设存储在 `gateway/gateway.db` 的 `models` 表中（`0600`，开启 WAL 与外键约束），可通过 `HyperBot init` 或 TUI `/model` 可视化维护（`Enter` 切换、`e` 编辑、`d` 删除未被引用的预设、`+ Add model` 新增）。若通过外部脚本修改数据库，可在 TUI 执行 `/reload` 生效。

### 模型字段说明

| 字段 | 说明 |
|------|------|
| `api_type` | `openai`（兼容 GPT、DeepSeek、Volcengine Ark、OpenRouter 等）或 `anthropic`（Claude） |
| `auth_header` | 自定义鉴权头（如 `"Authorization"`、`"X-Api-Key"`、`"api-key"`）；留空按协议默认处理 |
| `context_window` | 模型实际上下文窗口（tokens），务必不超过厂商真实上限；自动摘要与压缩阈值按该值动态伸缩 |
| `max_tokens` | 单次最大生成 tokens（默认 `25600`），请求前按剩余窗口动态钳制 |
| `reasoning_effort` | 推理强度值（如 `"high"` / `"medium"`）；Anthropic 模型非空时同步开启 adaptive thinking |
| `vision` | 设为 `true` 时为主 Agent 注册 `view_image` 多模态读图工具（Worker 不注册） |
| `max_view_images` | 单次请求视图最多保留的图片消息数（默认 `100`，`0` 表示不限制） |
| `http_timeout` | 单次模型 HTTP 请求超时（秒） |

### Langfuse 可观测性（可选 `gateway/observability.json`）

`gateway/observability.json` 为可选启动文件，默认不创建（视为关闭）。如需启用 Langfuse，可手动创建该文件并重启 Daemon；文件存在但 JSON 损坏时，启动与 `HyperBot init` 均会明确报错拒绝：

```json
{
  "service": "langfuse",
  "host": "",
  "public": "",
  "secret": "",
  "insecure": false,
  "enabled": true
}
```

- `public` / `secret` / `host` 留空时自动读取 `LANGFUSE_PUBLIC_KEY` / `LANGFUSE_SECRET_KEY` / `LANGFUSE_HOST`；
- 自建 HTTP 实例需设 `insecure: true`；
- 触发上下文压缩时，trace 中会额外记录两个阶段 span：
  - `llmflow.context_compaction.create_summary` — 摘要生成
  - `llmflow.context_compaction.rebuild` — 压缩后请求重建

结构化压缩日志可通过以下命令检索：

```bash
grep "Pre-LLM context compaction result" ~/.hyperbot/logs/agents/<agent-id>.log
```

> 开启后对话内容会上报至配置的 Langfuse 服务端；敏感场景请仅对接自托管实例。

---

## 2. MCP 服务定义与 Agent 管理

`gateway/gateway.db` 维护以下核心关联表（外键强约束）：

- `models`：具名模型预设池（主键 `preset`）；
- `mcp_servers`：宿主级 MCP 服务定义池（主键 `id`，支持 `streamable_http`、`sse` 与 `stdin`）；
- `agents`：Agent 目录元数据（主键 `id`，外键 `model_preset -> models.preset ON UPDATE CASCADE ON DELETE RESTRICT`）；
- `agent_mcps`：Agent 与 MCP 的多对多有序挂载表（`agent_id -> agents.id ON DELETE CASCADE`，`mcp_id -> mcp_servers.id ON DELETE RESTRICT`）。

| MCP 字段 | 说明 |
|----------|------|
| `id` | 须匹配 `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`；作为按需 MCP Broker 的服务名，配合 `<id>.<tool>` 选择器调用 |
| `enabled` | `false` 时不挂载，保留配置条目 |
| `type` | `streamable_http`、`sse` 或 `stdin`（兼容 `stdio` 别名） |
| `timeout` | **单次工具调用**超时（秒，默认 `120`）；长耗时分析/扫描类 Server 建议调大 |

运行时每个 Agent 仍各自拥有**独立**的 MCP Broker 配置与 `localexec` 工具池，互不串扰：当 Agent 至少绑定 1 个已启用 MCP 服务时，主 Agent 与 Worker 均通过按需 MCP Broker（`mcp_list_servers` → `mcp_list_tools` → `mcp_inspect_tools` → `mcp_call`，选择器 `<id>.<tool>`，禁用 ad-hoc URL）在需要时发现并调用远端工具；未启用任何 MCP 时不挂载 Broker 工具：

- **Agent 增删查**：TUI `/agent` 支持 `Enter` 切换、`+ Add agent` 新建、双击 `d` 删除（拒绝删除最后一个 Agent、运行中 Agent，以及仍被 IM 渠道或计划任务引用的 Agent；删除仅移除数据库记录并**保留磁盘 `agents/<id>/` 文件**）。
- **宿主工具**：主 Agent 内置 `gateway_list_agents` / `gateway_add_agent` / `gateway_update_agent` / `gateway_list_im_channels` / `mcp_list` / `mcp_upsert` / `mcp_remove`，直接事务写入 `gateway.db`（被任一 Agent 引用的 MCP 或模型均受外键保护拒绝删除）；变更后执行 `/reload` 或 `/reload all` 生效。

---

## 3. CLI 参数与环境变量优先级

所有启动参数统一遵循 **`CLI Flag > HYPERBOT_* 环境变量 > 配置文件 / 默认值`**：

| CLI Flag | 环境变量 | 适用命令 | 说明 |
|----------|----------|----------|------|
| `-v`, `--version` | — | 全局 | 打印版本与构建信息后退出 |
| `--home` | `HYPERBOT_HOME` | 全局 | 数据根目录（默认 `~/.hyperbot`） |
| `--log-level` | `HYPERBOT_LOG_LEVEL` | 全局 | 日志级别（`debug` / `info` / `warn` / `error`） |
| `--addr` | `HYPERBOT_ADDR` | `serve` | 临时覆盖 HTTP/SSE 监听地址（默认 `127.0.0.1:18789`，覆盖 `http/config.json`） |
| `--token` | `HYPERBOT_TOKEN` | `serve` | 临时覆盖 Bearer 鉴权 Token（覆盖 `http/config.json`） |
| `--workdir` | `HYPERBOT_WORKDIR` | `serve` | 指定 Daemon 与工具默认工作目录 |

---

## 4. 跨平台原生系统服务管理

HyperBot 基于 `github.com/kardianos/service` 提供跨平台原生后台服务托管，安装时自动固化当前二进制绝对路径、`--home` 与 `--workdir`（未显式传 `--token` 时不落盘明文密钥，继续安全读取 `0600` 的 `http/config.json`）：

```bash
HyperBot serve install [--system] [--home <dir>] [--workdir <dir>]
HyperBot serve status [--system]
HyperBot serve restart [--system]
HyperBot serve stop [--system]
HyperBot serve start [--system]
HyperBot serve uninstall [--system]
```

| 平台 | 默认（用户级，免 sudo） | `--system`（系统级） | 备注 |
|------|-------------------------|----------------------|------|
| **Linux** | `~/.config/systemd/user/hyperbot.service`（`WantedBy=default.target`） | `/etc/systemd/system/hyperbot.service`（自动识别 `SUDO_USER`） | 退出登录或重启后仍保活可按提示执行 `sudo loginctl enable-linger <user>`；同时兼容 OpenRC / SysV |
| **macOS** | `~/Library/LaunchAgents/com.hyperbot.daemon.plist` | `/Library/LaunchDaemons/com.hyperbot.daemon.plist` | 自动合并 Homebrew `PATH`，stdout/stderr 归口至 `<HYPERBOT_HOME>/logs/` |
| **Windows** | 固定为系统级原生 Windows Service（服务名 `HyperBot`） | 同左 | 支持 `StartPending → Running → StopPending` 握手与 5s 崩溃自动重启；安装/启停需管理员终端，`status` 免提权 |

> 重复执行 `HyperBot serve install` 支持幂等覆盖升级二进制路径或参数。

---

## 5. 上下文状态块（Status Block）与前缀缓存

每次模型请求前，引擎会在**请求尾部**动态附加一份系统状态块（仅作用于当次调用，**不写入会话历史**，避免污染摘要，同时让固定系统提示词前缀保持 95%+ 自动前缀缓存命中率）：

| 段 | 内容 |
|----|------|
| `[STATUS]` | 当前时间、工作目录、运行环境摘要 |
| `[TODO]` | 当前 `todo_write` 清单（与 TUI 的 `Tasks` TodoBar 同步） |
| `[MEMORY]` | 按当前用户输入与推理内容双路检索到的相关长期记忆（最多 10 条） |
| `[IN-FLIGHT]` | 正在后台运行的 Worker 任务状态 |
| `[GOAL]` | `/goal <objective>` 激活的长期目标约束 |

---

## 6. 存储架构演进说明（Breaking Changes）

`v4` 采用常驻 Daemon + 纯 7 目录模块化 SQLite 架构（旧 `v3` 单 Agent 末版已归档于 Git tag `archive/v3`）：
- **模块化 SQLite**：不再使用根级分散 JSON 文件或旧 `hyperbot.yaml`，不内置自动迁移脚本；Gateway（`gateway/gateway.db`）、IM（`adapters/im/im.db`）与 Scheduler（`adapters/scheduler/scheduler.db`）各持独立 SQLite 库（WAL + 外键约束），HTTP/SSE 控制面配置独立为极简 `http/config.json`。
- **彻底按 Agent 隔离**：移除全局共享的 `USER.md` 与 `skills/`，每个 Agent 仅读取自身 `~/.hyperbot/agents/<agent-id>/` 下的人设、画像、技能、`session.db` 与 `memory.db`，不会污染业务工作目录。历史会话通过 `hyperbot:workspace` 标签在 `/resume` 中默认按当前工作目录过滤（支持按 `Tab` 切换全工作区）。
