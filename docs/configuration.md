# 配置与部署参考

本文档汇总 HyperBot 的目录布局、配置文件字段、跨平台系统服务运维与进阶机制；快速上手与产品概览请见 [README.md](../README.md)。

---

## 目录结构与迁移

HyperBot 采用单根目录组织，默认位于 `~/.hyperbot/`（可通过 `--home` 或 `HYPERBOT_HOME` 覆盖，日志级别可通过 `--log-level` 或 `HYPERBOT_LOG_LEVEL` 调整）。会话库与记忆库统一归口于 Agent 私有目录，不会向业务代码仓库写入 `.hyperbot/`。

```text
~/.hyperbot/                             # 可通过 --home / HYPERBOT_HOME 覆盖
├── gateway.json                         # 宿主核心配置：models 模型预设池 + observability
├── mcp.json                             # 宿主级 MCP 服务定义池（servers map，0600）
├── adapters.json                        # 外部适配器配置：http 服务 + im 渠道/绑定/路由（0600）
├── tui.json                             # TUI 客户端标识与偏好（userid / last_agent，0600）
├── USER.md                              # 全局用户画像（Agent 无私有 USER.md 时回落读取）
├── skills/                              # 全局共享技能（SKILL.md）
├── state/                               # 运行态与机器维护状态（勿手改、勿当缓存清理）
│   ├── daemon.json                      # 常驻 Daemon 发现文件（PID / 本机地址 / Token，退出清理）
│   ├── schedules.json                   # 定时自主任务持久化存储（0600）
│   └── im-reply-bindings.json           # IM 会话 ↔ 渠道回复路由绑定
├── cache/                               # 可安全清理的落盘缓存
│   ├── tool-outputs/                    # 超长命令输出落盘目录（24h 自动 GC）
│   └── im-inbox/                        # IM 入站附件下载与引用索引
├── logs/                                # 按进程/模块/Agent 隔离的轮转日志（10MB × 5 份）
│   ├── daemon.log                       # Daemon HTTP/SSE、Gateway 调度、框架与全局 MCP 日志
│   ├── adapter.log                      # IM（QQ / Telegram / 钉钉）与 Scheduler 适配器日志
│   ├── tui.log                          # TUI 客户端独立日志
│   └── agents/
│       └── <agent-id>.log               # 对应 Agent 的轮次、记忆、上下文压缩与后台 Worker 日志
└── agents/
    └── <agent-id>/                      # 目录式 Agent 包（ID 须匹配 ^[a-z][a-z0-9_-]{0,31}$）
        ├── agent.json                   # 必需：name / model / mcps（引用 mcp.json 中的服务 ID；空 {} 亦有效）
        ├── SOUL.md                      # 可选：人设语气（缺失时启用内置默认人设）
        ├── AGENTS.md                    # 可选：作业规范
        ├── USER.md                      # 可选：Agent 私有用户画像（覆盖全局 USER.md）
        ├── WORKER.md                    # 可选：追加到后台 Worker 提示词尾部
        ├── skills/                      # 可选：私有技能（同名覆盖全局 skills/）
        ├── session.db                   # 自动创建：SQLite 会话历史
        └── memory.db                    # 自动创建：SQLite 长期记忆
```

跨机器迁移只需拷贝 `~/.hyperbot/` 整个目录，所有 Agent、记忆、历史会话与定时任务即可完整保留：

```bash
scp -r ~/.hyperbot user@host:~/
```

---

## 1. `gateway.json`（模型预设池与可观测性）

可通过 `HyperBot init` 或 TUI 内的 `/model` 可视化维护；手动编辑后在 TUI 执行 `/reload` 生效（`observability` 段改动需重启 Daemon 生效）：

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
      "contextwindow": 128000,
      "maxtokens": 25600,
      "reasoning_effort": "",
      "vision": false,
      "max_view_images": 100,
      "httptimeout": 3600
    }
  }
}
```

### 模型字段说明

| 字段 | 说明 |
|------|------|
| `apitype` | `openai`（兼容 GPT、DeepSeek、Volcengine Ark、OpenRouter 等）或 `anthropic`（Claude） |
| `auth_header` | 自定义鉴权头（如 `"Authorization"`、`"X-Api-Key"`、`"api-key"`）；留空按协议默认处理 |
| `contextwindow` | 模型实际上下文窗口（tokens），务必不超过厂商真实上限；自动摘要与压缩阈值按该值动态伸缩 |
| `maxtokens` | 单次最大生成 tokens（默认 `25600`），请求前按剩余窗口动态钳制 |
| `reasoning_effort` | 推理强度值（如 `"high"` / `"medium"`）；Anthropic 模型非空时同步开启 adaptive thinking |
| `vision` | 设为 `true` 时为主 Agent 注册 `view_image` 多模态读图工具（Worker 不注册） |
| `max_view_images` | 单次请求视图最多保留的图片消息数（默认 `100`，`0` 表示不限制） |
| `httptimeout` | 单次模型 HTTP 请求超时（秒） |

### Langfuse 可观测性（可选）

将 `observability.enabled` 设为 `true` 并填写连接参数（`public` / `secret` / `host` 留空时自动读取 `LANGFUSE_PUBLIC_KEY` / `LANGFUSE_SECRET_KEY` / `LANGFUSE_HOST`；自建 HTTP 实例设 `insecure: true`），重启 Daemon 即可上报模型与工具调用 trace。

触发上下文压缩时，trace 中会额外记录两个阶段 span：
- `llmflow.context_compaction.create_summary` — 摘要生成
- `llmflow.context_compaction.rebuild` — 压缩后请求重建

结构化压缩日志可通过以下命令检索：

```bash
grep "Pre-LLM context compaction result" ~/.hyperbot/logs/agents/<agent-id>.log
```

> 开启后对话内容会上报至配置的 Langfuse 服务端；敏感场景请仅对接自托管实例。

---

## 2. `mcp.json` 与 `agents/<agent-id>/agent.json`

### 宿主级 `mcp.json`（MCP 服务定义池）

所有 MCP 服务统一在 `~/.hyperbot/mcp.json` 中定义（`0600` 原子写入），支持 `streamable_http`、`sse` 与 `stdin` 三种类型。运行时每个 Agent 仍各自拥有**独立**的 MCP 实例与 `localexec` 工具池，互不串扰：

```json
{
  "servers": {
    "my-tools": {
      "enabled": true,
      "type": "streamable_http",
      "endpoint": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer xxx"
      },
      "description": "示例 HTTP MCP server",
      "timeout": 120
    },
    "fetch": {
      "enabled": true,
      "type": "stdin",
      "command": "uvx",
      "args": ["mcp-server-fetch"],
      "description": "示例 stdio MCP server",
      "timeout": 120
    }
  }
}
```

| MCP 字段 | 说明 |
|----------|------|
| `<id>` | `servers` 的键，须匹配 `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`；挂载后工具名自动带 `{id}_` 前缀 |
| `enabled` | `false` 时不挂载，保留配置条目 |
| `type` | `streamable_http`、`sse` 或 `stdin`（兼容 `stdio` 别名） |
| `timeout` | **单次工具调用**超时（秒，默认 `120`）；长耗时分析/扫描类 Server 建议调大 |

### `agents/<agent-id>/agent.json`（目录式 Agent 清单）

`~/.hyperbot/agents/` 下每个包含 `agent.json` 的合法目录都会被自动发现为一个独立 Agent。空对象 `{}` 即合法配置（展示名默认 `<agent-id>`，模型预设默认 `"default"`），只需通过 `mcps` 引用 `mcp.json` 中已定义的服务 ID：

```json
{
  "name": "代码助手",
  "model": "default",
  "mcps": ["my-tools", "fetch"]
}
```

主 Agent 内置 `gateway_list_agents` / `gateway_add_agent` / `gateway_update_agent` / `mcp_list` / `mcp_upsert` / `mcp_remove` 宿主工具：通过 `mcp_*` 维护 `mcp.json`（被任一 Agent 引用时拒绝删除），通过 `gateway_add_agent` / `gateway_update_agent` 绑定 `mcps` 列表（绝不修改 `gateway.json`）；变更后在 TUI 执行 `/reload` 或 `/reload all` 生效。

---

## 3. CLI 参数与环境变量优先级

所有启动参数统一遵循 **`CLI Flag > HYPERBOT_* 环境变量 > 配置文件 / 默认值`**：

| CLI Flag | 环境变量 | 适用命令 | 说明 |
|----------|----------|----------|------|
| `-v`, `--version` | — | 全局 | 打印版本与构建信息后退出 |
| `--home` | `HYPERBOT_HOME` | 全局 | 数据根目录（默认 `~/.hyperbot`） |
| `--log-level` | `HYPERBOT_LOG_LEVEL` | 全局 | 日志级别（`debug` / `info` / `warn` / `error`） |
| `--addr` | `HYPERBOT_ADDR` | `serve` | 临时覆盖 HTTP/SSE 监听地址（默认 `127.0.0.1:18789`） |
| `--token` | `HYPERBOT_TOKEN` | `serve` | 临时覆盖 Bearer 鉴权 Token |
| `--workdir` | `HYPERBOT_WORKDIR` | `serve` | 指定 Daemon 与工具默认工作目录 |

---

## 4. 跨平台原生系统服务管理

HyperBot 基于 `github.com/kardianos/service` 提供跨平台原生后台服务托管，安装时自动固化当前二进制绝对路径、`--home` 与 `--workdir`（未显式传 `--token` 时不落盘明文密钥，继续安全读取 `0600` `adapters.json`）：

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

## 6. 从 v3 升级说明（Breaking Changes）

`v4` 重构为常驻 Daemon + 目录式多 Agent 架构（旧 `v3` 单 Agent 末版已归档于 Git tag `archive/v3`）：
- **配置拆分**：原 `.hyperbot/hyperbot.yaml` 拆分为 `~/.hyperbot/gateway.json`、`~/.hyperbot/adapters.json`、`~/.hyperbot/agents/<agent-id>/agent.json` 与 `~/.hyperbot/tui.json`，不自动从旧 YAML 迁移。
- **会话库迁移**：`session.db` 从 `<cwd>/.hyperbot/` 迁入 `~/.hyperbot/agents/<agent-id>/session.db`，不再污染业务工作目录；历史会话通过 `hyperbot:workspace` 标签在 `/resume` 中默认按当前工作目录过滤（支持按 `Tab` 切换全工作区）。
