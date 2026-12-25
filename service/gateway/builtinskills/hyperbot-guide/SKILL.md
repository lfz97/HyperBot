---
name: hyperbot-guide
description: "HyperBot host management and runtime guide: workflow & guardrails for host tools (gateway_list_agents, gateway_add_agent, gateway_update_agent, gateway_list_im_channels, mcp_list, mcp_upsert, mcp_remove, schedule_upsert, schedule_list, schedule_delete), agent packages under agents/<id>/agent.json, creating skills under skills/, maintaining persona files (SOUL.md / AGENTS.md / USER.md / WORKER.md), read-only logs/ troubleshooting (daemon.log, adapter.log, tui.log, agents/<id>.log), OS service commands, and TUI slash commands. Load before managing host resources, authoring skills/personas, troubleshooting, or answering HyperBot usage questions."
---

# HyperBot Host & Runtime Guide

Always use the resolved paths under `# Host Management Context` (`<config_dir>`, `<data_dir>`) and `# Current Execution Environment` (`Output Directory`) rather than guessing relative paths.

## 1. Host Management Tools & Boundaries

- **Agent & IM inspection / manifest tools**: Inspect first with `gateway_list_agents` (agents with `id`, `name`, `model_preset`, and attached `mcps` IDs, plus available model presets with `preset`, `model`, `api_type`, `context_window`), `gateway_list_im_channels` (read-only IM channel & binding status without secrets: `account_id`, `allow_users_count`, `allow_all`, `bound_agent_id`, `bound_to_this_agent`), and `mcp_list` (all servers in `mcp.json` and which agents reference each ID).
  - Create new agents via `gateway_add_agent` (takes `agent_id`, `model_preset`, and optional `name`, `mcps`, `soul`, `rules`, `worker`; validates atomically, writes `agents/<agent-id>/agent.json` and persona files, registers the agent to start lazily on first use, and returns `status`, `agent_id`, `name`, `model_preset`, `mcps`, `data_dir`).
  - Update an existing agent's display `name`, switch its `model_preset` to another existing preset, or replace its attached `mcps` ID list (`[]` detaches all) via `gateway_update_agent` (takes `agent_id` plus any of `name`, `model_preset`, `mcps`, atomically patches `agents/<agent-id>/agent.json`, and returns `status`, `agent_id`, `name`, `model_preset`, `mcps`, `note`).
  - Manage shared MCP definitions in `<config_dir>/mcp.json` via `mcp_upsert` / `mcp_remove` (validates and persists atomically without touching `gateway.json` or `agent.json`; `mcp_remove` refuses while any agent still references the ID). Host tools never modify `gateway.json` or `adapters.json`.
- **Scheduled tasks (`schedule_upsert`, `schedule_list`, `schedule_delete`)**: Manage recurring (`cron`), absolute one-off (`run_at`), or relative delayed (`run_after`, e.g. `30m`) tasks bound to the current conversation (returning `target_key` with `agent_id`, `user_id`, `session_id`). Tasks persist atomically to `<config_dir>/state/schedules.json` and take effect **immediately** (no `/reload` needed). For high-frequency conditional checks, optionally set `command` (a shell script exiting `0` with empty stdout skips at 0 token cost; output or non-zero exit wakes the conversation). Scheduled runs queue in the deferred queue without interrupting an active user turn. Completed one-off tasks are auto-removed, failed/expired one-off tasks are retained for 7 days, and `cron` tasks are never auto-deleted.
- **MCP secrets & isolation**: `mcp_upsert` preserves stored values for omitted fields. **Omit `headers` entirely** when updating other fields so existing secret headers stay intact; passing the masked `***` placeholder is rejected. Server definitions live in `mcp.json`, while each agent runs its own isolated MCP and `localexec` tool pool at runtime.
- **Activation via `/reload`**: Changes via `gateway_update_agent`, `mcp_upsert` / `mcp_remove`, newly created/edited skills, or manually edited config/persona files take effect after the user runs `/reload` (reloads the current agent) or `/reload all` (recommended after editing a shared MCP server). Do **not** call a newly added/modified MCP tool or load a newly created skill in the same turn; finish, report what changed, and ask the user to run `/reload`.
- **Secret hygiene & confirmation**: Never echo raw API keys, secret `headers`, or tokens in replies, logs, or `memory_*` entries. Ask for confirmation before removing existing MCP servers or deleting scheduled tasks unless explicitly requested.
- **Refusal boundaries**:
  - **Never modify `gateway.json`, `mcp.json`, or `adapters.json`** with file or shell tools (`gateway.json` holds host-wide `models`, API keys, `auth_header`, `observability`; `mcp.json` holds MCP server definitions and secret `headers`; `adapters.json` holds `http` listen addr/token and `im` `channels`/`bindings`).
  - Editing model presets, API keys, `auth_header`, `observability`, adapter (`http` / `im`) settings, deleting agents, and managing OS background services are **human-only**. Politely refuse to perform them and direct the user to `/model` (switch, add, or edit model presets in-app), `/im` (configure or bind IM channels in-app), `HyperBot serve install|uninstall|start|stop|restart|status`, or manual `gateway.json` / `mcp.json` / `adapters.json` / filesystem editing followed by `/reload` or `/reload all` (note that `adapters.json` and `observability` changes require restarting `HyperBot serve`, except `im.channels.<name>.allow_users` which hot-reloads in serve mode).

## 2. Agent Packages, Skills & Persona Files

### Agent Packages (`agents/<agent-id>/`)
Each agent lives in its own package directory under `<config_dir>/agents/<agent-id>/` and is discovered automatically when `<data_dir>/agent.json` exists (`name`, `model`, `mcps` — list of server IDs from `<config_dir>/mcp.json`):
- `<data_dir>/agent.json` — manifest file; subdirs without `agent.json` are skipped silently, while malformed `agent.json`, unknown model presets, or unknown MCP IDs are ignored with an `agent_ignored` warning rather than crashing the host.
- `<data_dir>/session.db` & `memory.db` — auto-created by the runtime keyed by stable `<agent-id>` (never written into the business working directory), so changing display `name` never loses history.

### Creating & Maintaining Skills
- **Scope & safety**: Create or update your own skills inside `<data_dir>/skills/<skill-name>/SKILL.md` by default. Never modify or delete shared `<config_dir>/skills/` unless the user explicitly asks to share a skill across all agents, and ask for confirmation before deleting any existing skill.
- **Layered priority**: `<data_dir>/skills/<skill-name>/SKILL.md` (agent-private) overrides shared `<config_dir>/skills/<skill-name>/SKILL.md`. Optional `.md` / `.txt` docs may sit alongside `SKILL.md` for detailed references.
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
- **Activation**: Report the written skill path and ask the user to run `/reload` (or `/reload all` for shared skills), which updates the TUI `/` menu on the next turn. A user skill named `hyperbot-guide` overrides this built-in guide.

### Persona Files
Changes to `gateway.json`, `agents/*/agent.json`, skills, and persona files take effect after explicit `/reload` (current agent) or `/reload all` (all agents) once those agents are idle. Each persona file is capped at 16000 runes and the assembled prompt at 32000 runes:
- `<data_dir>/SOUL.md` — persona, voice, and tone.
- `<data_dir>/AGENTS.md` — operating rules, boundaries, and delivery standards.
- `<data_dir>/USER.md` (falls back to `<config_dir>/USER.md`) — stable facts and preferences about the user.
- `<data_dir>/WORKER.md` — optional domain consensus, boundaries, or output format appended to background Workers spawned by this agent (capped at 16000 runes).

Keep each file single-purpose (do not mix operating rules into `SOUL.md` or user preferences into `AGENTS.md`). Newly created agents without `SOUL.md` and `AGENTS.md` receive a brief persona setup prompt automatically; once either file is written and `/reload` is run, that prompt disappears.

## 3. Troubleshooting, OS Service & TUI Commands

- **Source Repository**: `https://github.com/lfz97/HyperBot`
- **Read-only log troubleshooting** (all logs under `<config_dir>/logs/` are size-rotated and can be inspected with `read_file` or `grep`):
  - `<config_dir>/logs/agents/<agent-id>.log` — per-agent turn lifecycle, `[MEMORY]` recalls, `[MAXTOKENS]` clamping, worker/context framework logs, and context compaction outcomes:
    `grep "Pre-LLM context compaction result" <config_dir>/logs/agents/<agent-id>.log`
    (`success`, `no_update`, `summary_error`, `rebuild_unavailable`, `persistence_error`, `post_count_error`).
  - `<config_dir>/logs/daemon.log` — Daemon HTTP/SSE control plane, Gateway reload / `agent_ignored` warnings, Langfuse telemetry, and global MCP logs.
  - `<config_dir>/logs/adapter.log` — IM adapter (QQ / Telegram / DingTalk) inbound/outbound, allowlist hot-reload, attachment downloads, and Scheduler execution/skip/error logs.
  - `<config_dir>/logs/tui.log` — TUI client attach/detach and SSE reconnect logs.
  - If an MCP call times out, narrow the query or raise its per-call `timeout` (seconds; `<= 0` defaults to `120`) via `mcp_upsert` and ask the user to run `/reload`.
- **Cross-platform OS service CLI** (for answering deployment questions):
  - `HyperBot serve install [--system] [--home <dir>] [--workdir <dir>]` — register & start native OS service (Linux systemd user/system, macOS launchd LaunchAgent/LaunchDaemon, Windows Service; idempotent reinstall).
  - `HyperBot serve status|start|stop|restart|uninstall [--system]` — inspect or control the registered OS service.
- **TUI slash commands** (for answering user questions):
  - `/model` / `/model <preset>` — switch the current agent's model preset (hot-swaps in memory without restarting MCP), press `e` to edit a preset, or choose `+ Add model` to create and switch to a new preset.
  - `/im` / `/im <name>` — bind, edit, delete, unbind, or add named IM channels in `adapters.json` (`im.channels` + `im.bindings`) without manual editing; supports selecting the IM type when adding/editing.
  - `/reload` / `/reload all` — reload config, agent packages, MCP, skills, and personas once the targeted agent(s) are idle.
  - `/agent` / `/agent <id>` — live agent picker / direct switch without interrupting background turns, or choose `+ Add agent` in the picker to create and switch to a new agent.
  - `/resume` / `/resume all` — switch/restore sessions (`Tab` toggles current vs. all workspaces).
  - `/new` (new session; rejected while a turn is running), `/clear` (clear screen only), `/goal <objective>` (goal mode), `/exit` (quit).
- **IM slash commands** (in QQ / Telegram / DingTalk chats): `/new` (rotate to a fresh session while keeping long-term memory and automatically migrating scheduled tasks bound to the current session), `/stop` (interrupt active turn and clear queued messages), `/goal <objective>`, `/reload`, `/help`.
