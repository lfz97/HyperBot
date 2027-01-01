---
name: hyperbot-guide
description: "HyperBot host management and runtime guide: workflow & guardrails for host tools (gateway_list_agents, gateway_add_agent, gateway_update_agent, gateway_list_im_channels, mcp_list, mcp_upsert, mcp_remove, schedule_upsert, schedule_list, schedule_delete), gateway/gateway.db & optional gateway/observability.json, per-agent directories under agents/<id>/, creating skills under skills/, maintaining persona files (SOUL.md / AGENTS.md / USER.md / WORKER.md), read-only logs/ troubleshooting (daemon.log, adapter.log, tui.log, agents/<id>.log), OS service commands, and TUI slash commands. Load before managing host resources, authoring skills/personas, troubleshooting, or answering HyperBot usage questions."
---

# HyperBot Host & Runtime Guide

Always use the resolved paths under `# Host Management Context` (`<config_dir>`, `<data_dir>`) and `# Current Execution Environment` (`Output Directory`) rather than guessing relative paths.

## 1. Host Management Tools & Boundaries

- **Agent & IM inspection / store tools**: Inspect first with `gateway_list_agents` (agents with `id`, `name`, `model_preset`, and attached `mcps` IDs, plus available model presets with `preset`, `model`, `api_type`, `context_window`, `vision`), `gateway_list_im_channels` (read-only IM channel & binding status without secrets: `account_id`, `allow_users_count`, `allow_all`, `bound_agent_id`, `bound_to_this_agent`), and `mcp_list` (all servers in `gateway/gateway.db` and which agents reference each ID).
  - Create new agents via `gateway_add_agent` (takes `agent_id`, `model_preset`, and optional `name`, `mcps`, `soul`, `rules`, `worker`; validates transactionally, writes into `gateway/gateway.db`, creates `agents/<agent-id>/` and optional persona files, registers the agent to start lazily on first use, and returns `status`, `agent_id`, `name`, `model_preset`, `mcps`, `data_dir`).
  - Update an existing agent's display `name`, switch its `model_preset` to another existing preset, or replace its attached `mcps` ID list (`[]` detaches all) via `gateway_update_agent` (takes `agent_id` plus any of `name`, `model_preset`, `mcps`, updates `gateway/gateway.db` transactionally, and returns `status`, `agent_id`, `name`, `model_preset`, `mcps`, `note`).
  - Manage shared MCP definitions in `<config_dir>/gateway/gateway.db` (`mcp_servers` table) via `mcp_upsert` / `mcp_remove` (validates and persists transactionally without touching model presets or credentials; `mcp_remove` refuses while any agent still references the ID). Host tools never modify model presets, API keys, `gateway/observability.json`, `http/config.json`, or `adapters/im/im.db`.
- **Scheduled tasks (`schedule_upsert`, `schedule_list`, `schedule_delete`)**: Manage recurring (`cron`), absolute one-off (`run_at`), or relative delayed (`run_after`, e.g. `30m`) tasks bound to the current conversation (returning `target_key` with `agent_id`, `user_id`, `session_id`). Tasks persist atomically to `<config_dir>/adapters/scheduler/scheduler.db` and take effect **immediately** (no `/reload` needed). For high-frequency conditional checks, optionally set `command` (a shell script exiting `0` with empty stdout skips at 0 token cost; output or non-zero exit wakes the conversation). Scheduled runs queue in the deferred queue without interrupting an active user turn. Completed one-off tasks are auto-removed, failed/expired one-off tasks are retained for 7 days, and `cron` tasks are never auto-deleted.
- **MCP secrets & isolation**: `mcp_upsert` preserves stored values for omitted fields. **Omit `headers` entirely** when updating other fields so existing secret headers stay intact; passing the masked `***` placeholder is rejected. Server definitions live in `gateway/gateway.db`, while each agent runs with its own isolated MCP broker configuration and pooled `localexec` workspace at runtime.
- **Runtime MCP broker vs. gateway config tools**: `mcp_list`, `mcp_upsert`, and `mcp_remove` only inspect and edit `gateway/gateway.db` server definitions. At runtime, when an agent has at least one enabled MCP server attached, both the main agent and Workers receive the on-demand MCP broker tools (`mcp_list_servers` -> `mcp_list_tools` -> `mcp_inspect_tools` -> `mcp_call`) to discover schemas on demand rather than preloading every tool schema up front; ad-hoc URLs are disabled, so only configured named servers are reachable.
- **Activation via `/reload`**: Changes via `gateway_update_agent`, `mcp_upsert` / `mcp_remove`, newly created/edited skills, or manually edited persona / `observability.json` files take effect after the user runs `/reload` (reloads the current agent) or `/reload all` (recommended after editing a shared MCP server). Do **not** call a newly added/modified MCP tool or load a newly created skill in the same turn; finish, report what changed, and ask the user to run `/reload`.
- **Secret hygiene & confirmation**: Never echo raw API keys, secret `headers`, or tokens in replies, logs, or `memory_*` entries. Ask for confirmation before removing existing MCP servers or deleting scheduled tasks unless explicitly requested.
- **Refusal boundaries**:
  - **Never access `gateway/`, `http/`, `adapters/`, `run/`, other agents' directories under `agents/`, or your own `session.db` / `memory.db`** with file or shell tools (`gateway/gateway.db` holds `models` with API keys/auth headers, `mcp_servers` with secret `headers`, `agents`, and `agent_mcps`; `gateway/observability.json` holds Langfuse keys; `http/config.json` holds `addr` and Bearer `token`; `adapters/im/im.db` holds IM `channels` and `sessions`; `adapters/scheduler/scheduler.db` holds scheduled jobs).
  - Editing or deleting model presets, API keys, `auth_header`, `observability`, HTTP control-plane (`http/config.json`) or IM adapter (`adapters/im/im.db`) settings, deleting agents, and managing OS background services are **human-only**. Politely refuse to perform them and direct the user to `/model` (switch, add, edit, or press `d` to delete unused model presets), `/agent` (switch, add, or press `d` twice to delete agents while keeping their data directories), `/im` (configure, bind/unbind, and delete IM channels), `HyperBot serve install|uninstall|start|stop|restart|status`, or manual `gateway/observability.json` / `http/config.json` editing (note that `http/config.json`, `adapters/im/im.db`, and `gateway/observability.json` changes require restarting `HyperBot serve`, except channel `allow_users` edited via `/im` which hot-reloads in serve mode).

## 2. Agent Packages, Skills & Persona Files

### Agent Directories (`agents/<agent-id>/`)
Each agent's registry entry (`name`, `model_preset`, ordered `mcps`) lives in `<config_dir>/gateway/gateway.db`, while its private runtime files live under `<config_dir>/agents/<agent-id>/`:
- `<data_dir>/session.db` & `memory.db` — auto-created by the runtime keyed by stable `<agent-id>` (never written into the business working directory), so changing display `name` never loses history.
- Deleting an agent via `/agent` removes its registry row from `gateway/gateway.db` (refused while running, bound to an IM channel or scheduled jobs, or if it is the last agent) and **preserves** `<data_dir>/` on disk.

### Creating & Maintaining Skills
- **Scope & safety**: Skills are strictly isolated per agent. Create or update your own skills inside `<data_dir>/skills/<skill-name>/SKILL.md`, and ask for confirmation before deleting any existing skill.
- **Format & frontmatter hygiene**: YAML frontmatter (`name`, `description`) followed by concise Markdown instructions (`name` matching `<skill-name>`, concise `description` quoting any value containing `:` or special YAML characters so parsing stays valid):
  ```markdown
  ---
  name: my-skill
  description: "Concise summary of when and why to load this skill."
  ---

  # Skill Title
  Instructions...
  ```
- **Execution model**: HyperBot runs skills in **Knowledge-Only** mode (`skill_load`, `skill_list_docs`, `skill_select_docs`). Shell commands in a skill run through `command_run` / `command_*`.
- **Activation**: Report the written skill path and ask the user to run `/reload`, which updates the TUI `/` menu on the next turn. A private skill named `hyperbot-guide` overrides this built-in guide.

### Persona Files
Changes to skills and persona files take effect after explicit `/reload` (current agent) or `/reload all` (all agents) once those agents are idle. Each persona file is capped at 16000 runes and the assembled prompt at 32000 runes:
- `<data_dir>/SOUL.md` — persona, voice, and tone.
- `<data_dir>/AGENTS.md` — operating rules, boundaries, and delivery standards.
- `<data_dir>/USER.md` — stable facts and preferences about the user (strictly per-agent, no global fallback).
- `<data_dir>/WORKER.md` — optional domain consensus, boundaries, or output format appended to background Workers spawned by this agent (capped at 16000 runes).

Keep each file single-purpose (do not mix operating rules into `SOUL.md` or user preferences into `AGENTS.md`). Newly created agents without `SOUL.md` and `AGENTS.md` receive a brief persona setup prompt automatically; once either file is written and `/reload` is run, that prompt disappears.

## 3. Troubleshooting, OS Service & TUI Commands

- **Source Repository**: `https://github.com/lfz97/HyperBot`
- **Read-only log troubleshooting** (all logs under `<config_dir>/logs/` are size-rotated and can be inspected with `read_file` or `grep`):
  - `<config_dir>/logs/agents/<agent-id>.log` — per-agent turn lifecycle, `[MEMORY]` recalls, `[MAXTOKENS]` clamping, worker/context framework logs, and context compaction outcomes:
    `grep "Pre-LLM context compaction result" <config_dir>/logs/agents/<agent-id>.log`
    (`success`, `no_update`, `summary_error`, `rebuild_unavailable`, `persistence_error`, `post_count_error`).
  - `<config_dir>/logs/daemon.log` — Daemon HTTP/SSE control plane, Gateway reload warnings, Langfuse telemetry, and global MCP logs.
  - `<config_dir>/logs/adapter.log` — IM adapter (QQ / Telegram / DingTalk) inbound/outbound, allowlist hot-reload, attachment downloads, and Scheduler execution/skip/error logs.
  - `<config_dir>/logs/tui.log` — TUI client attach/detach and SSE reconnect logs.
  - If an MCP call times out, narrow the query or raise its per-call `timeout` (seconds; `<= 0` defaults to `120`) via `mcp_upsert` and ask the user to run `/reload`.
- **Cross-platform OS service CLI** (for answering deployment questions):
  - `HyperBot serve install [--system] [--home <dir>] [--workdir <dir>]` — register & start native OS service (Linux systemd user/system, macOS launchd LaunchAgent/LaunchDaemon, Windows Service; idempotent reinstall).
  - `HyperBot serve status|start|stop|restart|uninstall [--system]` — inspect or control the registered OS service.
- **TUI slash commands** (for answering user questions):
  - `/model` / `/model <preset>` — switch the current agent's model preset (rebuilds the agent shell while preserving pooled `localexec` jobs), press `e` to edit a preset, press `d` to delete an unused preset, or choose `+ Add model` to create and switch to a new preset.
  - `/im` / `/im <name>` — bind/switch, unbind, edit, delete, or add named IM channels in `adapters/im/im.db` (`channels`, strict 1:1 binding between one agent and one IM channel) without manual editing; supports selecting the IM type when adding/editing.
  - `/reload` / `/reload all` — reload `gateway/gateway.db`, `gateway/observability.json`, MCP, skills, and personas once the targeted agent(s) are idle.
  - `/agent` / `/agent <id>` — live agent picker / direct switch without interrupting background turns, press `d` twice to delete an agent (keeps its `agents/<id>/` files), or choose `+ Add agent` to create and switch to a new agent.
  - `/resume` / `/resume all` — switch/restore sessions (`Tab` toggles current vs. all workspaces).
  - `/new` (new session; rejected while a turn is running), `/clear` (clear screen only), `/goal <objective>` (goal mode), `/exit` (quit).
- **IM slash commands** (in QQ / Telegram / DingTalk chats): `/new` (rotate to a fresh session while keeping long-term memory and automatically migrating scheduled tasks bound to the current session), `/status` (inspect current session status), `/stop` (interrupt active turn and clear queued messages), `/goal <objective>`, `/reload`, `/help`.
