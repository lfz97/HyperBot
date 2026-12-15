---
name: hyperbot-guide
description: "HyperBot self-configuration and runtime reference: gateway.json schema (user, observability, models, agents, admin, http_mcp, stdin_mcp, channels, bindings), per-agent persona files (SOUL.md / AGENTS.md / USER.md), host management tools, hot-reload vs rebuild rules, creating skills under .hyperbot/skills/, log troubleshooting, and source repository URL. Load this whenever the user asks to configure, troubleshoot, extend, or inspect HyperBot itself."
---

# HyperBot Runtime & Self-Configuration Guide

## 1. Source Repository & Runtime Paths

- **Source Repository**: `https://github.com/lfz97/HyperBot`
- **Runtime Paths**: Always use the resolved paths injected under `# Host Management Context` in your system prompt (`gateway.json`, `skills`, `hyperbot.log`, `agents/<agent-id>/`) and `# Current Execution Environment` (`Output Directory`) rather than guessing relative paths. Only management (`admin`) agents receive the host context.
- **Directory Layout** — every asset of one agent lives under its own data directory:
  - `<ExeDir>/.hyperbot/gateway.json` — Gateway JSON configuration (`user`, `observability`, `models`, `agents`, `channels`, `bindings`).
  - `<ExeDir>/.hyperbot/USER.md` — Global user profile shared by all agents (an agent-private `USER.md` overrides it).
  - `<ExeDir>/.hyperbot/skills/<skill-name>/SKILL.md` — Shared skill packages (individual agents can override via `skills_dir`).
  - `<ExeDir>/.hyperbot/hyperbot.log` — Framework, MCP, compaction, and Langfuse logs.
  - `<ExeDir>/.hyperbot/agents/<agent-id>/` — Per-agent assets (overridable via `data_dir`):
    - `SOUL.md` — Persona, voice and tone.
    - `AGENTS.md` — Operating rules and boundaries.
    - `USER.md` — Agent-private user profile (takes precedence over the global one).
    - `memory.db` — SQLite long-term memory.
    - `session.db` — SQLite session history. **Session history is never written into the business workspace.**
    - `skills/` — Private skills, which override same-named shared skills.
  - `<ExeDir>/output/tool-outputs/` — Spilled output snapshots from large `command_run` / `command_output` results.
- **Identity keys**: `<agent-id>` is the stable primary key for `session.db`, `memory.db` and todo state. `name` is display-only, so renaming an agent never loses its history, memory or checklists.

---

## 2. `gateway.json` Complete Schema & Constraints

Top-level keys: `user`, `observability`, `models`, `agents`, `channels`, `bindings`.

### `user`
- `userid` (string): Auto-generated default user UUID created on initial setup. **Preserve the existing value** when editing; multi-user callers can also supply an explicit `UserID` per request.

### `observability` (process-wide telemetry block, disabled by default)
- `service` (string): Currently `"langfuse"`.
- `host` (string): `host:port` without URL scheme (e.g. `"cloud.langfuse.com:443"` or local instance `"127.0.0.1:3000"`). Empty falls back to `LANGFUSE_HOST`.
- `public` (string): Langfuse public key. Empty falls back to `LANGFUSE_PUBLIC_KEY`.
- `secret` (string, **secret**): Langfuse secret key. Empty falls back to `LANGFUSE_SECRET_KEY`.
- `insecure` (bool): Set `true` for plaintext/self-hosted HTTP endpoints without TLS.
- `enabled` (bool): Enable or disable trace export.

### `models` (named model preset map, e.g. `"default"`)
Each preset object supports:
- `model` (string, **required**): Model identifier sent to the API. Non-empty required. Names containing `deepseek` automatically enable the DeepSeek variant and reasoning-content backfill.
- `baseurl` (string): API base URL (e.g. `https://api.deepseek.com`).
- `apikey` (string, **secret**): API credential.
- `apitype` (string, **required**): Protocol adapter, must be `openai` or `anthropic` (case-insensitive, normalized to lowercase).
- `auth_header` (string, optional): Custom authentication header name (e.g. `"Authorization"`, `"X-Api-Key"`, `"api-key"`).
  - Empty uses protocol defaults (`Bearer <apikey>` for `openai`, `X-Api-Key` for `anthropic`).
  - `"Authorization"` formats `Bearer <apikey>` without duplicating an existing `Bearer ` prefix.
  - Non-empty custom headers suppress conflicting env-var credentials (`OPENAI_API_KEY` / `X-Api-Key`).
- `contextwindow` (int, `>= 0`): Model context window size in tokens. **Must be <= the provider's actual limit**; drives 70% async summarization, 75% pre-LLM synchronous compaction, and dynamic `maxtokens` clamping.
- `stream` (bool): Enable streaming output (template default: `true`).
- `maxtokens` (int, `>= 0`): Maximum output tokens per request (when `0`, defaults to `25600`). Dynamically clamped before each LLM call so `input + maxtokens <= contextwindow`. Note: Claude 3.5 and older models cap at `8192`.
- `httptimeout` (int): HTTP request timeout in seconds (template default: `3600`).
- `reasoning_effort` (string, optional): Thinking effort level (`low`, `medium`, `high`, `max`, etc.). Empty omits the parameter. When `apitype == "anthropic"` and non-empty, HyperBot also enables `ThinkingEnabled = true` so adaptive thinking models emit `output_config.effort`.
- `vision` (bool): Enables the `view_image` tool on the **main agent only** (Worker never gets it; default `false`). Enable only for multimodal models. Images are accepted up to 32 MB and auto-compressed to base64 <= 2 MB (long edge <= 2000 px), then delivered via the steer queue as a user message.
- `max_view_images` (int, `>= 0`): Maximum image messages retained in the request view and delivered per turn (oldest trimmed first). Defaults to `100` when omitted; `0` means unlimited.

- `agents`:
  - `default` (string, **required when `items` is non-empty**): Default agent ID key in `items` (e.g. `"main"`). If `items` is omitted/empty when saving initial config, Gateway auto-creates a default `"main"` agent.
  - `items` (map of `<agent-id>` to Agent config): Each entry supports:
    - `name` (string): Agent identity & display name (defaults to `"HyperBot"` for `"main"` or `<agent-id>` otherwise). Purely cosmetic — session/memory/todo storage keys always use the stable `<agent-id>`, so renaming never loses history.
    - `admin` (bool, optional): Explicit `*bool` granting host management capabilities (the `gateway_list_agents` / `gateway_add_agent` / `mcp_list` / `mcp_upsert` / `mcp_remove` tools, the host configuration context in the system prompt, and the built-in `hyperbot-guide` skill). When omitted, defaults to `true` **only** for `"main"` and `false` for every other agent (explicit `false` on `"main"` disables admin). Agents created via `gateway_add_agent` are always `admin: false`.
  - `model` (string): Key referencing a preset in top-level `models` (optional if `model_override` is provided).
  - `model_override` (object, optional): Inline `models` object overriding/replacing the named preset for this agent.
  - `workspace` (string, optional): Agent working directory for relative file tools and `command_run` (defaults to the host working directory). Changing it rebuilds that agent's engine instance.
  - `data_dir` (string, optional): Directory holding this agent's `SOUL.md`, `AGENTS.md`, `USER.md`, `memory.db`, `session.db` and private `skills/` (defaults to `<Config Directory>/agents/<agent-id>`). Changing it rebuilds that agent's engine instance.
  - `skills_dir` (string, optional): Shared skills directory for this agent (defaults to `<Config Directory>/skills`). The agent's private `<data_dir>/skills` always takes precedence over it.
  - `prompt` (string, optional): Inline instructions appended after the persona files.
  - `prompt_file` (string, optional): Path to an extra Markdown prompt file appended after `prompt` (relative paths resolve from `<Config Directory>`).
  - `http_mcp` (optional list of HTTP/SSE MCP servers):
    - `enabled` (bool): Only `true` entries are mounted.
    - `name` (string): Globally unique identifier across all MCP servers for this agent; determines the tool prefix `{name}_{toolName}` (if empty, auto-assigned `mcp_<idx>`).
    - `type` (string): Transport protocol, `sse` or `streamable_http`.
    - `endpoint` (string): MCP server URL.
    - `headers` (map[string]string, optional, **may contain secrets**): Custom HTTP headers, e.g. `{"Authorization": "Bearer xxx"}`.
    - `description` (string, optional): Server description.
    - `timeout` (int): **Per-call** tool execution timeout in seconds (NOT connection timeout). Values `<= 0` default to `120`.
  - `stdin_mcp` (optional list of stdio MCP subprocess servers):
    - `enabled` (bool): Only `true` entries are mounted.
    - `name` (string): Globally unique identifier across all MCP servers for this agent; determines `{name}_{toolName}`.
    - `command` (string): Executable command (e.g. `"uvx"`, `"npx"`).
    - `args` (list of strings): Command arguments.
    - `description` (string, optional): Server description.
    - `timeout` (int): **Per-call** tool execution timeout in seconds (`<= 0` defaults to `120`).

### `channels` (reserved map for IM channel adapters)
- Map of channel adapter configurations keyed by channel name.

### `bindings` (optional list of routing rules)
Each rule matches inbound channel messages to an `agent` in `agents.items`:
- `channel` (string, optional): Channel identifier (e.g. `"dingtalk"`, `"slack"`).
- `account` (string, optional): Specific channel account ID.
- `chat_id` (string, optional): Specific group/channel chat ID.
- `peer_id` (string, optional): Specific sender/peer user ID.
- `agent` (string, **required**): Target agent ID (must exist in `agents.items`).
- `default` (bool, optional): Marks fallback rule when no specific matcher applies.

### Minimal Example

```json
{
  "user": {
    "userid": "<keep-existing-uuid>"
  },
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
      "apikey": "<api-key>",
      "apitype": "openai",
      "auth_header": "",
      "stream": true,
      "contextwindow": 1000000,
      "maxtokens": 25600,
      "reasoning_effort": "max",
      "vision": false,
      "max_view_images": 100,
      "httptimeout": 3600
    }
  },
  "agents": {
    "default": "main",
    "items": {
      "main": {
        "name": "HyperBot",
        "model": "default",
        "http_mcp": [],
        "stdin_mcp": []
      }
    }
  },
  "channels": {},
  "bindings": [
    {
      "default": true,
      "agent": "main"
    }
  ]
}
```

---

## 3. Persona Files & Host Management Tools

### Layered prompt assembly
The gateway assembles each agent's prompt in a fixed order, then the engine appends its own execution environment and runtime protocol (status block, todo, goal, task runs, memory). The runtime protocol is **not** user-editable — it evolves with the engine code.

1. `<data_dir>/SOUL.md` — persona, voice, tone. Missing or empty falls back to `# Agent / You are <name>, an autonomous agent. You own the outcome.`
2. `<data_dir>/AGENTS.md` — operating rules, boundaries, delivery standards (optional).
3. `<data_dir>/USER.md`, else `<Config Directory>/USER.md` — stable facts about the user (optional).
4. `prompt` then `prompt_file` from `gateway.json` (optional).
5. Host management context — **only for `admin` agents**.

Each file is capped at 16000 runes and the whole assembled prompt at 32000 runes; overflow is truncated with a `…[truncated]` marker. Keep persona files short and single-purpose: personality in `SOUL.md`, rules in `AGENTS.md`, user facts in `USER.md`.

### Host tools (admin agents only)
| Tool | Purpose |
|------|---------|
| `gateway_list_agents` | List agents (id, name, model preset, workspace, admin) and available model presets (with `context_window` and `vision`). `baseurl` and `apikey` are omitted. |
| `gateway_add_agent` | Create and immediately start a new agent from an existing model preset; optionally set `workspace`, `data_dir`, `skills_dir`, seed `SOUL.md` / `AGENTS.md`, and attach MCP servers. Validates config atomically before creating persona files. |
| `mcp_list` | List an agent's `http_mcp` / `stdin_mcp` servers. Header values are masked as `***`. |
| `mcp_upsert` | Add or update one MCP server, then validate, atomically persist and hot-apply. |
| `mcp_remove` | Remove one MCP server, then atomically persist and hot-apply. |

Hard guardrails:
- `gateway_add_agent` rejects an id that already exists, requires an existing model preset name (no `apikey` / `model_override`), accepts only ids matching `^[a-z][a-z0-9_-]{0,31}$`, and always creates **non-admin** agents.
- Agents cannot be deleted, and model presets, API keys, `observability` and global settings are human-only (`/config` or direct file editing).
- `mcp_upsert` keeps stored values for omitted fields. **Omit `headers` entirely to preserve secrets**; passing the masked placeholder `***` is rejected. Server names must be unique across both transport families for that agent.
- Never try to change your own `workspace` / `data_dir` / `admin` through a tool — those rebuild the engine instance. Ask the user to edit `gateway.json` instead.

---

## 4. Hot-Reload vs. Rebuild Rules & TUI Commands

### When Changes Take Effect
Before each user turn the gateway stats `gateway.json` **and every associated persona file** (`SOUL.md`, `AGENTS.md`, private/global `USER.md`, `prompt_file`), including paths that do not exist yet — so creating a persona file also triggers a reload. The engine separately rescans skill directories before each turn.
- **Effective on the next user turn (no restart; session history preserved)**:
  - Model presets & `model_override` fields (`model`, `baseurl`, `apikey`, `apitype`, `auth_header`, `contextwindow`, `stream`, `maxtokens`, `httptimeout`, `reasoning_effort`, `vision`, `max_view_images`).
  - `name`, `prompt`, `prompt_file`, `SOUL.md`, `AGENTS.md`, `USER.md`, `http_mcp`, `stdin_mcp` — modified MCP servers are fingerprinted, closed and rebuilt automatically.
  - Skills added, edited or removed in any of the agent's skill directories.
- **Rebuilds that agent's engine instance automatically (no process restart)**: `workspace`, `data_dir`, `admin`. The old instance is retired and shut down once its in-flight turns finish, so a running task is never killed. Other agents are unaffected.
- **Important mid-turn rule**: Do **NOT** attempt to call a newly added/edited MCP tool or load a newly created skill during the **same turn** in which you edited the files. Finish your edits, clearly report what changed, and tell the user the changes will take effect on their next message.
- **Requires full process restart (`/exit` and relaunch)**: changes to `observability` (telemetry is initialized at most once per process).

### Startup Flow & TUI Commands
- On startup, Gateway checks core model config (`model`, `baseurl`, `apikey` != `""` / `"your-api-key"`, valid `apitype`). If missing or still the placeholder template, the TUI opens `/config` first; once valid model config is ready, Gateway auto-creates default `"main"` if `agents.items` is empty, or triggers the startup agent picker if configured agents already exist.
- `/config` opens an interactive form for **7 core model fields only**: `model`, `baseurl`, `apikey`, `apitype`, `contextwindow`, `reasoning_effort`, `vision` (updating the current agent's model config while preserving `user`, other `models`, `agents`, `auth_header`, `maxtokens`, `httptimeout`, `max_view_images`, `http_mcp`, `stdin_mcp`, `observability`, `channels`, and `bindings`).
- Edit `gateway.json` directly when adding/editing `agents`, `models`, `admin`, `http_mcp`, `stdin_mcp`, `auth_header`, `maxtokens`, `httptimeout`, `stream`, `max_view_images`, `observability`, `channels`, or `bindings`.
- Other TUI slash commands: `/new` (new session; rejected while the current room is running), `/clear` (clear screen only), `/resume` (restore a session from the current workspace; press `Tab` in the popup to toggle `[this workspace]` / `[all workspaces]`), `/resume all` (open directly in all-workspaces scope), `/agent` (column-aligned live agent picker), `/agent <id>` (switch agent directly), `/goal <objective>` (goal mode), `/exit` (quit).
- The TUI owns the `(agent, user, session)` triple; `/agent` switching is client-local (`setTarget` + cursor reuse) so background turns keep running undisturbed. `/resume` filters by `hyperbot:workspace` and excludes background Worker child sessions (`hyperbot:worker = "1"`).

---

## 5. Safe Editing & Secret Hygiene

1. **Prefer host tools**: For MCP changes and new agents use `mcp_upsert` / `mcp_remove` / `gateway_add_agent` — they validate, write atomically and hot-apply. Only edit `gateway.json` by hand for settings the tools deliberately do not expose.
2. **Read before editing**: Always read `gateway.json` with `read_file` before modifying it.
3. **Surgical edits**: Prefer `edit_file` to patch only the relevant JSON section rather than rewriting unrelated parts, so `user.userid` and other agents stay intact.
4. **Validate syntax & constraints**:
   - Keep valid strict JSON (double quotes, no trailing commas, unique MCP `name` values per agent, valid `agents.default` and `model` references).
   - Ensure `model` is non-empty, `apitype` is `openai` or `anthropic`, and integer fields (`contextwindow`, `maxtokens`, `max_view_images`) are `>= 0`.
   - **Failure consequence**: If `gateway.json` becomes invalid JSON or fails validation, the currently running Gateway keeps the previous valid config and emits a `config_reload_failed` warning, **but the next process launch will fail to start and exit**. Verify valid JSON carefully after every edit.
5. **Confirm impactful changes**: Ask for confirmation before removing existing servers/credentials or altering unrelated settings unless the user explicitly requested it.
6. **Never expose secrets**: Never echo raw `apikey`, secret tokens inside `http_mcp[].headers`, or `observability.secret` in assistant replies, logs, or `memory_*` entries. Redact them when summarizing config state.

---

## 6. Creating & Maintaining User Skills

- Skill directories are layered by priority: the agent's private `<data_dir>/skills/<skill-name>/SKILL.md` first, then the shared directory (`skills_dir`, default `<Config Directory>/skills`). A same-named private skill overrides the shared one. Optional `.md` / `.txt` auxiliary docs may sit alongside `SKILL.md`.
- Format `SKILL.md` with YAML frontmatter followed by Markdown instructions:
  ```markdown
  ---
  name: my-skill
  description: Concise summary of when and why to load this skill.
  ---

  # Skill Title
  Instructions...
  ```
- **Execution model**: HyperBot runs skills in **Knowledge-Only** mode (`skill_load`, `skill_list_docs`, `skill_select_docs`). Any shell commands described in a skill are executed using `command_run` / `command_*` tools.
- **Discovery & overrides**: New or updated user skills appear automatically on the next turn (and in the `/` slash completion menu). Creating a user skill with `name: hyperbot-guide` overrides this built-in guide.
- **Built-in guide visibility**: `hyperbot-guide` is mounted in memory for **admin agents only**, and is hidden from background Workers and from the TUI skill list. Non-admin agents neither see it nor receive the host configuration context.

---

## 7. Troubleshooting with `hyperbot.log`

When diagnosing model errors, MCP connection/timeout failures, reload warnings, compaction behavior, or Langfuse export issues, inspect `<Config Directory>/hyperbot.log`:
- Check configuration reload or MCP errors with `grep` or `read_file` on `hyperbot.log`.
- Check context compaction outcomes:
  `grep "Pre-LLM context compaction result" <Config Directory>/hyperbot.log`
  (possible outcomes: `success`, `no_update`, `summary_error`, `rebuild_unavailable`, `persistence_error`, `post_count_error`).
- If an MCP call times out, either narrow the query or raise that server's `timeout` (in seconds) in `gateway.json`; it will rebuild on the next turn.
