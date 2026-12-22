# HyperBot

A terminal-native multi-agent AI assistant supporting OpenAI / Anthropic models, directory-based agent isolation, MCP tool integration, local command execution, background workers, and long-term memory. Single-binary deployment, ready out of the box.

## Key Features

- **Directory-based multi-agent & stateless Gateway**: each agent lives in its own isolated bundle under `~/.hyperbot/agents/<agent-id>/` (overrideable via `HYPERBOT_HOME`) with separate manifest, personas, private skills, session DB, and memory DB; agents start lazily on demand with concurrent execution across agents/sessions and instant switching via `/agent`
- **Layered personas & host self-management**: assembles `SOUL.md` → `AGENTS.md` → `USER.md` (agent-private with global fallback) plus optional `WORKER.md` for background workers; injects a persona bootstrap prompt when uninitialized and equips main agents with `gateway_*` / `mcp_*` host tools (never mutating `gateway.json`)
- **Model preset pool**: centralized `models` presets in `gateway.json` supporting OpenAI-compatible APIs (GPT, DeepSeek, etc.) and Anthropic Claude, with DeepSeek auto-detection, custom `auth_header`, and `reasoning_effort`
- **MCP integration**: configure SSE / Streamable HTTP / stdio MCP servers per agent in `agent.json` with per-server call `timeout`
- **Local command execution**: built-in command lifecycle tools (run → status → output → intervene → kill), PTY-based so interactive tools like `ssh` and `sudo` work, with isolated job tables between the main agent and background workers
- **Background tasks (TaskRun)**: delegate heavy or parallel work to isolated Worker runs with read-back access to worker session transcripts
- **Multimodal image reading**: enable `vision` in a model preset to give main agents `view_image` — local images are content-sniffed, auto-compressed within budget, and delivered back into the same turn via the steer queue
- **Context management**: automatic session summarization + window-scaled tool result compaction, with tail-appended status blocks preserving prefix KV cache hit rates
- **Long-term memory**: per-agent persistent SQLite memory managed explicitly by main agent memory tools; relevant entries are recalled via dual queries into the request tail on each turn
- **Skill system**: private `<DataDir>/skills/` overrides shared `~/.hyperbot/skills/`, stacked over the built-in `hyperbot-guide` host-ops skill
- **Real-time streaming**: reasoning and tool calls stream live; thinking and tool blocks collapse to single-line summaries by default (click headers to expand)
- **Observability**: optional Langfuse integration reporting model/tool traces and context-compaction spans

## Quick Start

**Requirements**: Linux / macOS (Windows users: use [WSL](https://learn.microsoft.com/en-us/windows/wsl/) — native Windows lacks PTY support), Go 1.26+ and a C compiler for building from source (SQLite memory uses CGO), any OpenAI-compatible or Anthropic API key.

```bash
git clone https://github.com/lfz97/HyperBot.git
cd HyperBot
go build -o HyperBot ./cmd
./HyperBot init    # Optional: interactive CLI setup wizard (model, optional IM channel, adapters.json — great for headless servers)
./HyperBot serve   # Terminal 1: start resident daemon
./HyperBot         # Terminal 2: attach interactive TUI client
```

First-run startup flow:
1. Run `./HyperBot init` (alias `onboard`) or start `./HyperBot serve` + `./HyperBot`: the daemon initializes `~/.hyperbot/` (overrideable via `HYPERBOT_HOME`) with `skills/`, `state/`, `cache/`, `logs/`, and `adapters.json`; attaching `HyperBot` creates `tui.json` (persisting client `userid` and `last_agent`) and isolated `logs/tui.log`.
2. If no model is configured yet (e.g. skipping `HyperBot init`), the daemon still boots directly into the ready state; the attached TUI opens the dismissible `/model` form (`Esc` to close) to configure your first preset, writing `gateway.json` and automatically creating the default `agents/main/agent.json`.
3. Once a valid model exists, there is no forced 0-agent naming modal or startup multi-agent picker: if no `agent.json` exists under `agents/`, a default `main` agent is created automatically; with multiple agents, the TUI enters the remembered `last_agent` from `tui.json` (falling back to `main`, then the first available agent), and you can switch or add agents anytime via `/agent`.

**Controls**:

| Action | What It Does |
|--------|--------------|
| Enter | Send message (`Shift+Enter` or `Ctrl+J` for newline) |
| ESC | Close active overlay, or interrupt the active run |
| `/` | Command palette (keep typing to filter; `Enter` completes, press `Enter` again to run) |
| `/new` | Start a new conversation and clear screen |
| `/clear` | Clear on-screen records while preserving conversation context |
| `/resume [all]` | Resume a previous session (filtered by current workspace by default; press `Tab` in the picker to toggle `[this workspace]` / `[all workspaces]`) |
| `/agent [name\|id]` | Switch or add an agent (bare opens picker: `Enter` switch, `+ Add agent` create & switch; active agents show `· running`, switching does not interrupt background agents) |
| `/goal <objective>` | Start goal mode for this session; the main agent will not finish with a normal summary before the goal completes |
| `/model [preset]` | Switch, edit, or add model presets (bare opens picker: `Enter` switch, `e` edit, `+ Add model` create & switch; hot-swaps in memory without restarting MCP and persists to `agent.json`) |
| `/reload [all]` | Reload configs, MCP servers, skills, and personas from disk for the current agent (or all with `all`), retiring active engines gracefully after in-flight turns finish |
| Click `▸` header | Expand/collapse thinking and tool blocks |
| `/exit` | Quit |

## Deployment & Directory Layout

Single-root organization: defaults to `~/.hyperbot/` (overrideable via `HYPERBOT_HOME`, log verbosity via `HYPERBOT_LOG_LEVEL`), so upgrading or moving the binary never loses state. Session DBs (`session.db`) are stored inside each agent's own directory rather than polluting project working directories.

```text
~/.hyperbot/                             # Overrideable via HYPERBOT_HOME
├── gateway.json                         # Host core settings: models presets + observability
├── adapters.json                        # External adapter settings: http (addr/token) + im (channels/bindings, 0600)
├── tui.json                             # TUI client identity & prefs (userid / last_agent, 0600)
├── USER.md                              # Global user profile (fallback when agent lacks USER.md)
├── skills/                              # Shared skills (SKILL.md)
├── state/                               # Machine-managed runtime & persistent state
│   ├── daemon.json                      # Active daemon discovery info (PID / local dial addr / token)
│   └── im-reply-bindings.json           # Persisted IM session-to-channel reply bindings
├── cache/                               # Safely purgeable caches & spilled files
│   ├── tool-outputs/                    # Spilled oversized command outputs (24h auto-GC)
│   └── im-inbox/                        # Downloaded IM inbound attachments & ref index
├── logs/                                # Size-rotated logs (10MB × 5 backups per file)
│   ├── daemon.log                       # Daemon HTTP/SSE, Gateway, framework & global MCP logs
│   ├── adapter.log                      # IM adapter (QQ / Telegram) logs
│   ├── tui.log                          # Isolated TUI client logs
│   └── agents/
│       └── <agent-id>.log               # Per-agent turns, memory, clamping, compaction & workers
└── agents/
    └── <agent-id>/                      # ID must match ^[a-z][a-z0-9_-]{0,31}$
        ├── agent.json                   # Required: name / model / http_mcp / stdin_mcp ({} is valid)
        ├── SOUL.md                      # Optional: agent persona (falls back to default template)
        ├── AGENTS.md                    # Optional: operating rules
        ├── USER.md                      # Optional: agent-specific user profile (overrides global)
        ├── WORKER.md                    # Optional: appended to background worker system prompt
        ├── skills/                      # Optional: private skills (override shared skills/)
        ├── session.db                   # Auto-created SQLite session store
        └── memory.db                    # Auto-created SQLite long-term memory store
```

Migration only requires copying `~/.hyperbot/` — all agents, memories, and history are preserved:

```bash
scp -r ~/.hyperbot user@host:~/
```

## Configuration

### 1. `~/.hyperbot/gateway.json` (Host models & observability)

Managed via `./HyperBot init` or the TUI `/model` overlay, or edited manually followed by `/reload` (changes to `observability` require restarting the process):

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

### 2. `~/.hyperbot/agents/<agent-id>/agent.json` (Per-agent manifest)

Any valid directory containing `agent.json` is registered as an agent (even `{}` is valid, defaulting `name` to `<agent-id>` and `model` to `"default"`):

```json
{
  "name": "Code Assistant",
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
      "description": "Example HTTP MCP server",
      "timeout": 120
    }
  ],
  "stdin_mcp": [
    {
      "enabled": true,
      "name": "fetch",
      "command": "uvx",
      "args": ["mcp-server-fetch"],
      "description": "Example stdio MCP server",
      "timeout": 120
    }
  ]
}
```

MCP servers can also be inspected and updated conversationally through the built-in `mcp_list`, `mcp_upsert`, and `mcp_remove` host tools or edited on disk, then activated via `/reload`.

### 3. `~/.hyperbot/adapters.json` (HTTP service & optional IM adapters)

All external service adapters share `~/.hyperbot/adapters.json` (`0600`), managed via `./HyperBot init`, the TUI `/im` overlay, or manual editing. The `http` section is auto-generated on first `HyperBot serve` (overrideable per run via `--addr` / `--token`), and the `im` section is optional (secrets support `${ENV_VAR}` references; `im.channels.<name>.allow_users` hot-reloads on the next message, while other changes take effect after restarting `HyperBot serve`):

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

## Upgrading from v3 (Breaking Changes)

`v4` introduces a breaking configuration and storage restructure (the final v3 state is preserved at git tag `archive/v3`):

- **Config split**: `.hyperbot/hyperbot.yaml` is replaced by host-level `~/.hyperbot/gateway.json`, adapter-level `~/.hyperbot/adapters.json`, per-agent `~/.hyperbot/agents/<agent-id>/agent.json`, and client `~/.hyperbot/tui.json` (no automatic YAML migration).
- **Session DB relocation**: `session.db` moved out of `<cwd>/.hyperbot/` into `.hyperbot/agents/<agent-id>/session.db` so project directories stay clean (existing `.hyperbot/session.db` files in workspaces are not migrated automatically). Sessions are tagged with `hyperbot:workspace` on creation so `/resume` filters by the current working directory by default while `/resume all` (or pressing `Tab`) lists across workspaces.

## License

MIT
