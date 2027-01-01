<div align="center">

# HyperBot

**A self-hosted, always-on, cross-platform multi-agent AI daemon**

One single binary running quietly in the background — driving **multi-terminal attachable TUI clients**, **QQ, Telegram & DingTalk bots**, and **autonomous scheduled tasks**,<br/>
with each agent neatly isolated as a portable directory bundle.

[English](README_en.md) · [中文](README.md) · [Configuration Guide (ZH)](docs/configuration.md) · [IM & Scheduled Tasks Guide (ZH)](docs/im-and-scheduler.md)

[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Platforms](https://img.shields.io/badge/Platform-Linux%20%7C%20macOS%20%7C%20Windows-6B50FF)](docs/configuration.md#4-跨平台原生系统服务管理)
[![License](https://img.shields.io/badge/License-MIT-00C896)](#license)

<br/>

<img src="docs/assets/demo.gif" alt="HyperBot Live TUI Demo" width="920" />

</div>

---

## Why HyperBot?

- **Always-on daemon, attach from anywhere** — Register a native OS service with one command (`HyperBot serve install`) on Linux `systemd`, macOS `launchd`, or Windows Service. Open or close as many terminal clients as you want without interrupting running agents or scheduled tasks.
- **Unified across Terminal & IM** — Your TUI, QQ bot, Telegram bot, and DingTalk bot talk to the exact same agents, long-term memory, and local workspace. Send images, trigger `/goal`, or manage channel bindings directly inside the TUI via `/im`.
- **Autonomous scheduled tasks** — Ask your agent in plain language to schedule recurring Cron, fixed-time, or delayed tasks (e.g. "in 30 minutes"); tasks execute in the original conversation and can push results via IM. Optionally attach a shell pre-check script so silent `exit 0` ticks cost **0 tokens**, while background runs queue separately without interrupting active turns.
- **Directory-as-an-Agent isolation** — Every agent lives in `~/.hyperbot/agents/<id>/` with its own personas (`SOUL.md` / `AGENTS.md`), private `skills/`, MCP servers, SQLite session history, and SQLite memory. Switch seamlessly with `/agent` or migrate across machines with a single `scp`.
- **Batteries-included execution engine** — Shared model preset pool (OpenAI / DeepSeek / Anthropic Claude), local command execution, MCP (`sse` / `streamable_http` / `stdio`), parallel background Workers (`TaskRun`), native multimodal vision (`view_image`), and KV-cache-friendly context compaction.

---

## Architecture

<div align="center">
  <img src="docs/assets/architecture.png" alt="HyperBot Architecture" width="920" />
</div>

---

## Interface Showcase

<table>
  <tr>
    <td align="center" width="50%">
      <img src="docs/assets/tui-agent.png" alt="Multi-Agent Switcher" />
      <sub><b><code>/agent</code> Live Multi-Agent Switcher</b> — concurrent isolated agents with dedicated personas &amp; memory</sub>
    </td>
    <td align="center" width="50%">
      <img src="docs/assets/tui-im.png" alt="IM Channel Manager" />
      <sub><b><code>/im</code> Visual IM Channel Manager</b> — bind &amp; manage QQ / Telegram / DingTalk channels right in the terminal</sub>
    </td>
  </tr>
</table>

---

## IM Integration (QQ / Telegram / DingTalk)

HyperBot ships with built-in IM adapters — no public webhook domain required to reach your local agents from mobile or desktop chat:

| Capability | Details |
|---|---|
| **Supported Platforms** | **QQ Official Bot** (WebSocket), **Telegram Bot** (HTTP long-polling with optional HTTP / SOCKS5 proxy), and **DingTalk Enterprise Bot** (Stream WebSocket for DM &amp; group chats) |
| **Channel Binding & Shared Memory** | Stored in `adapters/im/im.db` `channels` table (`agent_id` direct binding: 1 agent can bind multiple channels, 1 channel binds at most 1 agent) across shared personas, memory, workspace, and MCP tools |
| **Rich Media & Proactive Push** | Handles inbound images, attachments, and quoted messages; bound sessions dynamically gain `send_message` so scheduled task results reach your phone |
| **Fail-Closed Auth & Commands** | `allow_users` blocks unknown senders by default and **push-updates live without restarting**; supports `/new` (keeps memory & migrates scheduled tasks), `/status`, `/goal`, `/stop`, `/reload`, `/help` with auto-synced bot command menus |

> Configure channels, bindings, and single-channel unbind (`u`) via `HyperBot init` or `/im` right inside the TUI. See [IM & Scheduled Tasks Guide (ZH)](docs/im-and-scheduler.md) for details on `http/config.json` and `adapters/im/im.db`.

---

## 30-Second Quick Start

> **Building from source**: Go 1.26+ and a C compiler (SQLite requires CGO); runs on Linux, macOS, and Windows with any OpenAI-compatible or Anthropic API key.

```bash
git clone https://github.com/lfz97/HyperBot.git
cd HyperBot

# Build (outputs release/HyperBot; on Windows PowerShell run .\build.ps1)
./build.sh

./release/HyperBot init           # Interactive setup for your first model (and optional IM channel)
./release/HyperBot serve install  # Install & start native OS background service (no sudo needed on Linux/macOS)
./release/HyperBot                # Attach an interactive TUI client from any terminal
```

<details>
<summary><b>Windows PowerShell & foreground / OS service commands</b></summary>

```powershell
# Windows (PowerShell — installing/controlling Windows Service requires an elevated terminal)
.\build.ps1
.\release\HyperBot.exe init
.\release\HyperBot.exe serve install
.\release\HyperBot.exe
```

```bash
# Run the daemon directly in the foreground
./release/HyperBot serve

# Native OS service lifecycle (pass --system for system-wide service; Windows is always system-wide)
./release/HyperBot serve status
./release/HyperBot serve restart
./release/HyperBot serve stop
./release/HyperBot serve uninstall
```

</details>

---

## Everyday Controls

| Key / Command | Action |
|---|---|
| `Enter` / `Shift+Enter` | Send message (queues mid-turn Steer while busy) / insert newline |
| `ESC` / `↑` | Dismiss modal or interrupt active turn; `↑` recalls queued draft when input is empty |
| `/` | Command & skill palette (`Enter` completes, second `Enter` executes) |
| `/agent [id]` | Switch, create, or press `d` twice to delete agents (files on disk are preserved) |
| `/model [preset]` | Switch, edit (`e`), add, or delete (`d`) model presets (hot-swaps in-place without restarting MCP) |
| `/im [channel]` | Manage QQ / Telegram / DingTalk channels and agent bindings (`u` unbinds one channel) |
| `/goal <objective>` | Activate goal mode until the objective is explicitly satisfied |
| `/resume [all]` | Resume past sessions (workspace-scoped by default; `Tab` toggles all workspaces) |
| `/reload [all]` | Reload SQLite configs, personas, skills, and MCP servers |
| Click `▸` header | Expand or collapse Thinking and tool-call blocks |

---

## Documentation

Detailed references live under `docs/` to keep this page scannable:

- **[Configuration & Deployment Reference](docs/configuration.md)** — pure 7-dir `~/.hyperbot/` modular SQLite layout, `gateway/gateway.db`, optional `gateway/observability.json`, `http/config.json`, CLI & `HYPERBOT_*` precedence, native OS service tips, and upgrade notes
- **[IM Adapters & Scheduled Tasks](docs/im-and-scheduler.md)** — QQ, Telegram & DingTalk setup, `adapters/im/im.db` channel bindings (1 agent ↔ multiple channels), live `allow_users` push updates, natural-language Cron / one-off tasks (`adapters/scheduler/scheduler.db`), and optional zero-token shell pre-check hooks

---

## License

MIT
