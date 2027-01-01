<div align="center">

# HyperBot

**自托管、常驻运行的跨平台多 Agent AI 守护进程**

一个单二进制核心，同时接管 **可随时附着/断开的多终端 TUI**、**QQ / Telegram / 钉钉机器人** 与 **自主计划任务**；<br/>
每个 Agent 独立打包人设、记忆、技能与 MCP 工具，一条命令注册为系统后台服务。

[中文](README.md) · [English](README_en.md) · [配置与部署手册](docs/configuration.md) · [IM 与计划任务指南](docs/im-and-scheduler.md)

[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Platforms](https://img.shields.io/badge/Platform-Linux%20%7C%20macOS%20%7C%20Windows-6B50FF)](docs/configuration.md#4-跨平台原生系统服务管理)
[![License](https://img.shields.io/badge/License-MIT-00C896)](#许可证)

<br/>

<img src="docs/assets/demo.gif" alt="HyperBot Live TUI Demo" width="920" />

</div>

---

## 为什么选择 HyperBot？

- **常驻不掉线，多端随时附着** — 执行 `HyperBot serve install` 即可一键注册 Linux `systemd`、macOS `launchd` 或 Windows Service 原生后台服务。多个终端随时 `HyperBot` 附着查看实时流或断开离开，后台运行中的 Agent 与计划任务永不中断。
- **终端 + IM 全渠道统一** — TUI、QQ 官方机器人、Telegram 与钉钉企业内部机器人共享同一套 Agent、长期记忆与本地工作区；手机端随时发图、追问或下达 `/goal`，在 TUI 内用 `/im` 即可可视化配置与热生效白名单。
- **自主计划任务（Scheduled Tasks）** — 直接用自然语言即可创建周期 Cron、定点或相对延迟（如“30 分钟后”）计划任务，到点自动在原会话执行并支持经 IM 推送结果；高频条件触发场景还可选挂 Shell 预检脚本（无输出 `exit 0` 以 **0 Token 静默跳过**），后台触发走独立顺延队列，绝不打断正在进行的对话。
- **目录即 Agent，天然隔离与便携** — 每个 Agent 独立封装在 `~/.hyperbot/agents/<id>/`（`SOUL.md` / `AGENTS.md` / 私有 `skills/` / MCP 清单 / SQLite 会话与长期记忆），支持 `/agent` 实时并发切换，跨机迁移只需拷贝 `~/.hyperbot/`。
- **完整干活工具箱** — 统一模型预设池（OpenAI / DeepSeek / Anthropic Claude），内置本地命令执行、MCP（SSE / Streamable HTTP / stdio）、后台并行 Worker（TaskRun）、原生多模态读图（`view_image`），以及兼顾前缀 KV 缓存命中率的自动上下文压缩。

---

## 架构总览

<div align="center">
  <img src="docs/assets/architecture.png" alt="HyperBot Architecture" width="920" />
</div>

---

## 界面一览

<table>
  <tr>
    <td align="center" width="50%">
      <img src="docs/assets/tui-agent.png" alt="Multi-Agent Switcher" />
      <sub><b><code>/agent</code> 多 Agent 实时切换与新建</b> — 运行中不中断，各持独立人设与记忆</sub>
    </td>
    <td align="center" width="50%">
      <img src="docs/assets/tui-im.png" alt="IM Channel Manager" />
      <sub><b><code>/im</code> 可视化 IM 渠道管理</b> — 终端内直接绑定 QQ / Telegram / 钉钉渠道</sub>
    </td>
  </tr>
</table>

---

## IM 渠道集成（QQ / Telegram / 钉钉）

HyperBot 内置原生 IM 桥接适配器，无需公网回调域名即可把本地 Agent 直接接到手机端：

| 能力 | 说明 |
|---|---|
| **支持平台** | **QQ 官方机器人**（WebSocket）、**Telegram Bot**（HTTP 长轮询，支持 HTTP / SOCKS5 代理）与 **钉钉企业内部机器人**（Stream WebSocket，支持单/群聊） |
| **渠道绑定与共享记忆** | 存储在 `adapters/im/im.db` 的 `channels` 表（`agent_id` 直接绑定，支持 1 Agent 绑定多渠道、1 渠道最多绑定 1 Agent），共用人设、长期记忆、本地文件与 MCP 工具 |
| **富媒体与主动推送** | 支持入站图片/附件与引用消息；绑定会话自动启用 `send_message` 主动发图发文件，配合计划任务实现结果直推手机 |
| **安全白名单与快捷指令** | `allow_users` 默认拒绝（fail-closed）并支持**免重启推送式热生效**；私聊支持 `/new`（保留记忆并自动迁移计划任务）、`/status`、`/goal`、`/stop`、`/reload`、`/help` 且自动同步平台指令面板 |

> 在 `HyperBot init` 向导或 TUI 内输入 `/im` 即可完成渠道新增、绑定与解绑（`u` 键解绑单个渠道）；完整说明见 [IM 渠道与计划任务指南](docs/im-and-scheduler.md)。

---

## 30 秒快速开始

> **源码编译要求**：Go 1.26+ 与 C 编译器（SQLite 依赖 CGO）；支持 Linux / macOS / Windows，以及任意 OpenAI 兼容或 Anthropic API Key。

```bash
git clone https://github.com/lfz97/HyperBot.git
cd HyperBot

# 编译（产物位于 release/HyperBot；Windows PowerShell 请运行 .\build.ps1）
./build.sh

./release/HyperBot init           # 交互式配置首个模型（可选顺手配 IM 渠道）
./release/HyperBot serve install  # 一键注册并启动后台系统服务（Linux / macOS 免 sudo）
./release/HyperBot                # 在任意终端随时附着 TUI 客户端
```

<details>
<summary><b>Windows PowerShell & 前台调试 / 系统服务运维命令</b></summary>

```powershell
# Windows (PowerShell，安装/启停系统服务需管理员终端)
.\build.ps1
.\release\HyperBot.exe init
.\release\HyperBot.exe serve install
.\release\HyperBot.exe
```

```bash
# 不注册系统服务，直接在前台终端启动 Daemon
./release/HyperBot serve

# 跨平台系统服务运维（加 --system 可切换为系统级服务，Windows 固定系统级）
./release/HyperBot serve status
./release/HyperBot serve restart
./release/HyperBot serve stop
./release/HyperBot serve uninstall
```

</details>

---

## 常用交互速查

| 快捷键 / 指令 | 说明 |
|---|---|
| `Enter` / `Shift+Enter` | 发送消息（运行中再发送会自动进入轮中 Steer 队列）/ 换行 |
| `ESC` / `↑` | 关闭浮层或中断当前轮次；空输入框按 `↑` 撤回排队消息至草稿 |
| `/` | 打开命令与技能补全浮层（`Enter` 补全，再按 `Enter` 执行） |
| `/agent [id]` | 切换、新建或双击 `d` 删除 Agent（保留磁盘文件，支持多 Agent 后台并发运行） |
| `/model [preset]` | 切换、编辑（`e`）、新增或删除（`d`）模型预设（原地热更新，不断开 MCP） |
| `/im [channel]` | 可视化管理 QQ / Telegram / 钉钉渠道与 Agent 绑定（`u` 键解绑单个渠道） |
| `/goal <objective>` | 为当前会话开启长期目标模式，达成前不提前收尾 |
| `/resume [all]` | 恢复历史会话（默认按当前工作目录过滤，`Tab` 切换全工作区） |
| `/reload [all]` | 显式重载磁盘数据库配置、人设、技能与 MCP |
| 点击 `▸` 头部 | 展开或折叠思考块（Thinking）与工具调用详情 |

---

## 进阶文档

想深入了解目录结构、SQLite 模块设计、IM 机器人接入或计划任务玩法？请查看专项文档：

- **[配置与部署参考](docs/configuration.md)** — `~/.hyperbot/` 纯 7 目录模块化 SQLite 布局、`gateway/gateway.db` / 可选 `gateway/observability.json` / `http/config.json`、CLI 与环境变量优先级、系统服务运维与升级说明
- **[IM 渠道与计划任务](docs/im-and-scheduler.md)** — QQ 官方机器人、Telegram Bot & 钉钉机器人接入、`adapters/im/im.db` 渠道绑定（1 Agent ↔ 多渠道）、`allow_users` 热生效、自然语言计划任务（`adapters/scheduler/scheduler.db`）与可选 0-Token 预检脚本

---

## 许可证

MIT
