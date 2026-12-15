---
name: hyperbot-guide
description: "HyperBot host management and runtime guide: workflow & guardrails for host tools (gateway_list_agents, gateway_add_agent, mcp_list, mcp_upsert, mcp_remove), agent packages under agents/<id>/agent.json, creating skills under skills/, maintaining persona files (SOUL.md / AGENTS.md / USER.md), read-only hyperbot.log troubleshooting, and TUI slash commands. Load before managing host resources, authoring skills/personas, troubleshooting, or answering HyperBot usage questions."
---

# HyperBot Host & Runtime Guide

Always use the resolved paths under `# Host Management Context` (`<config_dir>`, `<data_dir>`) and `# Current Execution Environment` (`Output Directory`) rather than guessing relative paths.

## 1. Host Management Tools & Boundaries

- **Workflow**: Inspect first with `gateway_list_agents` (existing agent IDs and model preset names) and `mcp_list`. Create new agents via `gateway_add_agent` (validates atomically, writes `agents/<id>/agent.json` and optional persona files, and registers the agent to start lazily on first use). Manage MCP servers via `mcp_upsert` / `mcp_remove` (validates, persists atomically to `<config_dir>/agents/<agent-id>/agent.json`, and retires/rebuilds only that agent for the next turn). Host tools never modify `gateway.json`.
- **MCP secrets & uniqueness**: `mcp_upsert` preserves stored values for omitted fields. **Omit `headers` entirely** when updating other fields so existing secret headers stay intact; passing the masked `***` placeholder is rejected. Server names must be unique across `http` and `stdin` for an agent.
- **Next-turn activation & `/reload`**: Host-tool MCP changes take effect automatically on the **next user turn**, never mid-turn. Newly created/edited skills or manually edited config/persona files take effect after the user runs `/reload` (reloads the current agent) or `/reload all`. Do **not** call a newly added/modified MCP tool or load a newly created skill in the same turn; finish, report what changed, and tell the user whether it applies next turn or after `/reload`.
- **Secret hygiene & confirmation**: Never echo raw API keys, secret `headers`, or tokens in replies, logs, or `memory_*` entries. Ask for confirmation before removing existing MCP servers unless explicitly requested.
- **Refusal boundaries**:
  - **Never modify `gateway.json`** with file or shell tools (`gateway.json` holds host-wide `models`, API keys, `auth_header`, `observability`, `default_agent`).
  - Editing model presets, API keys, `auth_header`, `observability`, `default_agent`, and deleting agents are **human-only**. Politely refuse to perform them and direct the user to `/config` (core model fields) or manual `gateway.json` / filesystem editing followed by `/reload` or `/reload all` (note that `observability` changes require a full process restart).

## 2. Agent Packages, Skills & Persona Files

### Agent Packages (`agents/<agent-id>/`)
Each agent lives in its own package directory under `<config_dir>/agents/<agent-id>/` and is discovered automatically when `<data_dir>/agent.json` exists (`name`, `model`, `http_mcp`, `stdin_mcp`):
- `<data_dir>/agent.json` — manifest file; subdirs without `agent.json` are skipped silently, while malformed `agent.json` or unknown model presets are ignored with an `agent_ignored` warning rather than crashing the host.
- `<data_dir>/session.db` & `memory.db` — auto-created by the runtime keyed by stable `<agent-id>` (never written into the business working directory), so changing display `name` never loses history.

### Creating & Maintaining Skills
- **Layered priority**: `<data_dir>/skills/<skill-name>/SKILL.md` (agent-private) overrides shared `<config_dir>/skills/<skill-name>/SKILL.md`. Optional `.md` / `.txt` docs may sit alongside `SKILL.md`.
- **Format**: YAML frontmatter (`name`, `description`) followed by Markdown instructions:
  ```markdown
  ---
  name: my-skill
  description: Concise summary of when and why to load this skill.
  ---

  # Skill Title
  Instructions...
  ```
- **Execution model**: HyperBot runs skills in **Knowledge-Only** mode (`skill_load`, `skill_list_docs`, `skill_select_docs`). Shell commands in a skill run through `command_run` / `command_*`.
- **Discovery & override**: Skill directories are loaded on agent startup and refreshed on `/reload` (or `/reload all`), updating the TUI `/` completion menu. A user skill named `hyperbot-guide` overrides this built-in guide.

### Persona Files
Changes to `gateway.json`, `agents/*/agent.json`, skills, and persona files take effect after explicit `/reload` (current agent) or `/reload all` (all agents), retiring active turns gracefully without interrupting them. Each persona file is capped at 16000 runes and the assembled prompt at 32000 runes:
- `<data_dir>/SOUL.md` — persona, voice, and tone.
- `<data_dir>/AGENTS.md` — operating rules, boundaries, and delivery standards.
- `<data_dir>/USER.md` (falls back to `<config_dir>/USER.md`) — stable facts and preferences about the user.

Keep each file single-purpose (do not mix operating rules into `SOUL.md` or user preferences into `AGENTS.md`).

## 3. Troubleshooting & TUI Commands

- **Source Repository**: `https://github.com/lfz97/HyperBot`
- **Read-only log troubleshooting** (inspect `<config_dir>/hyperbot.log` with `read_file` or `grep`):
  - Check `config_reload_failed` or `agent_ignored` warnings, model/API or Langfuse errors, and MCP connection/timeout failures.
  - Check context compaction outcomes:
    `grep "Pre-LLM context compaction result" <config_dir>/hyperbot.log`
    (`success`, `no_update`, `summary_error`, `rebuild_unavailable`, `persistence_error`, `post_count_error`).
  - If an MCP call times out, narrow the query or raise its per-call `timeout` (seconds; `<= 0` defaults to `120`) via `mcp_upsert` (effective next turn).
- **TUI slash commands** (for answering user questions):
  - `/config` — interactive form for 7 core model fields (`model`, `baseurl`, `apikey`, `apitype`, `contextwindow`, `reasoning_effort`, `vision`).
  - `/reload` / `/reload all` — reload config, agent packages, MCP, skills, and personas for the current agent or all agents without stopping active turns.
  - `/agent` / `/agent <id>` — live agent picker / direct switch without interrupting background turns.
  - `/add-agent` / `/add-agent <name>` — create a new agent interactively or by name and switch to it.
  - `/resume` / `/resume all` — switch/restore sessions (`Tab` toggles current vs. all workspaces).
  - `/new` (new session; rejected while a turn is running), `/clear` (clear screen only), `/goal <objective>` (goal mode), `/exit` (quit).
