---
name: hyperbot-guide
description: "HyperBot self-configuration and runtime reference: hyperbot.yaml schema (model, http_mcp, stdin_mcp, observability), hot-reload vs restart rules, creating skills under .hyperbot/skills/, log troubleshooting, and source repository URL. Load this whenever the user asks to configure, troubleshoot, extend, or inspect HyperBot itself."
---

# HyperBot Runtime & Self-Configuration Guide

## 1. Source Repository & Runtime Paths

- **Source Repository**: `https://github.com/lfz97/HyperBot`
- **Runtime Paths**: Always use the resolved paths injected under `# Current Execution Environment` in your system prompt (`Config Directory`, `hyperbot.yaml`, `skills`, `hyperbot.log`, `Output Directory`) rather than guessing relative paths.
- **Directory Layout**:
  - `<ExeDir>/.hyperbot/hyperbot.yaml` — Core YAML configuration (generated without comments on first setup).
  - `<ExeDir>/.hyperbot/skills/<skill-name>/SKILL.md` — User skill packages.
  - `<ExeDir>/.hyperbot/hyperbot.log` — Framework, MCP, compaction, and Langfuse logs.
  - `<ExeDir>/.hyperbot/memory.db` — Persistent SQLite long-term memory database.
  - `<CWD>/.hyperbot/session.db` — SQLite session history database (isolated per working directory).
  - `<ExeDir>/output/tool-outputs/` — Spilled output snapshots from large `command_run` / `command_output` results.

---

## 2. `hyperbot.yaml` Complete Schema & Constraints

Top-level keys: `user`, `model`, `http_mcp`, `stdin_mcp`, `observability`.

### `user`
- `userid` (string): Auto-generated UUID created on initial setup. **Preserve the existing value** when editing.

### `model`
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

### `http_mcp` (optional list of HTTP/SSE MCP servers)
Each entry is an object with:
- `enabled` (bool): Only `true` entries are mounted.
- `name` (string): Globally unique identifier across all MCP servers; determines the tool prefix `{name}_{toolName}` (if empty, auto-assigned `mcp_<idx>`).
- `type` (string): Transport protocol, `sse` or `streamable_http`.
- `endpoint` (string): MCP server URL.
- `headers` (map[string]string, optional, **may contain secrets**): Custom HTTP headers, e.g. `{"Authorization": "Bearer xxx"}`.
- `description` (string, optional): Server description.
- `timeout` (int): **Per-call** tool execution timeout in seconds (NOT connection timeout). Values `<= 0` default to `120`. Raise this for slow/long-running tools.

### `stdin_mcp` (optional list of stdio MCP subprocess servers)
Each entry is an object with:
- `enabled` (bool): Only `true` entries are mounted.
- `name` (string): Globally unique identifier across all MCP servers; determines `{name}_{toolName}`.
- `command` (string): Executable command (e.g. `"uvx"`, `"npx"`).
- `args` (list of strings): Command arguments.
- `description` (string, optional): Server description.
- `timeout` (int): **Per-call** tool execution timeout in seconds (`<= 0` defaults to `120`).

### `observability` (optional telemetry block, disabled by default)
- `service` (string): Currently `"langfuse"`.
- `host` (string): `host:port` without URL scheme (e.g. `"cloud.langfuse.com:443"` or local instance `"127.0.0.1:3000"`). Empty falls back to `LANGFUSE_HOST`.
- `public` (string): Langfuse public key. Empty falls back to `LANGFUSE_PUBLIC_KEY`.
- `secret` (string, **secret**): Langfuse secret key. Empty falls back to `LANGFUSE_SECRET_KEY`.
- `insecure` (bool): Set `true` for plaintext/self-hosted HTTP endpoints without TLS.
- `enabled` (bool): Enable or disable trace export.

### Minimal Example

```yaml
user:
  userid: "<keep-existing-uuid>"

model:
  model: "deepseek-reasoner"
  baseurl: "https://api.deepseek.com"
  apikey: "<api-key>"
  apitype: "openai"
  auth_header: ""
  contextwindow: 1000000
  stream: true
  maxtokens: 25600
  httptimeout: 3600
  reasoning_effort: max
  vision: false
  max_view_images: 100

http_mcp:
  - enabled: true
    name: "my-tools"
    type: "streamable_http"
    endpoint: "http://127.0.0.1:8080/mcp"
    headers: {}
    description: "HTTP MCP server"
    timeout: 120

stdin_mcp:
  - enabled: true
    name: "fetch"
    command: "uvx"
    args: ["mcp-server-fetch"]
    description: "stdio MCP server"
    timeout: 120

observability:
  service: "langfuse"
  host: ""
  public: ""
  secret: ""
  insecure: false
  enabled: false
```

---

## 3. Hot-Reload vs. Restart Rules & TUI Commands

### When Changes Take Effect
HyperBot automatically runs `refresh()` **before each new user turn** (never mid-turn):
- **Effective on the next user turn (no restart; session history preserved)**:
  - All `model` fields (`model`, `baseurl`, `apikey`, `apitype`, `auth_header`, `contextwindow`, `stream`, `maxtokens`, `httptimeout`, `reasoning_effort`, `vision`, `max_view_images`).
  - All `http_mcp` and `stdin_mcp` changes: adding, removing, toggling `enabled`, renaming, AND in-place edits (`endpoint`, `headers`, `timeout`, `type`, `command`, `args`, `description`) — HyperBot fingerprints each server's effective config and automatically closes & rebuilds modified servers.
  - Skills added, edited, or removed in `<Config Directory>/skills/`.
- **Important mid-turn rule**: Do **NOT** attempt to call a newly added/edited MCP tool or load a newly created skill during the **same turn** in which you edited the files. Finish your edits, clearly report what changed, and tell the user the changes will take effect on their next message.
- **Requires full process restart (`/exit` and relaunch)**:
  - Any change to `observability` (telemetry is initialized at most once per process).

### TUI `/config` vs Direct YAML Editing
- `/config` opens an interactive form for **7 core model fields only**: `model`, `baseurl`, `apikey`, `apitype`, `contextwindow`, `reasoning_effort`, `vision` (while preserving `user`, `auth_header`, `maxtokens`, `httptimeout`, `max_view_images`, `http_mcp`, `stdin_mcp`, and `observability`).
- Edit `hyperbot.yaml` directly when changing MCP servers, `auth_header`, `maxtokens`, `httptimeout`, `stream`, `max_view_images`, or `observability`.
- Other TUI slash commands: `/new` (new session + clear screen), `/clear` (clear screen only), `/resume` (switch session), `/goal <objective>` (goal mode), `/exit` (quit).

---

## 4. Safe Editing & Secret Hygiene

1. **Read before editing**: Always read `hyperbot.yaml` with `read_file` before modifying it.
2. **Surgical edits**: Prefer `edit_file` to patch only the relevant section rather than rewriting the whole file, so `user.userid` and unrelated sections remain intact.
3. **Validate syntax & constraints**:
   - Keep valid 2-space YAML indentation and unique MCP `name` values.
   - Ensure `model.model` is non-empty, `model.apitype` is `openai` or `anthropic`, and integer fields (`contextwindow`, `maxtokens`, `max_view_images`) are `>= 0`.
   - **Failure consequence**: If `hyperbot.yaml` becomes invalid YAML or fails validation, the currently running session keeps the previous in-memory config and emits a `config_reload_failed` warning, **but the next process launch will fail to start and exit**. Verify the file carefully after every edit.
4. **Confirm impactful changes**: Ask for confirmation before removing existing servers/credentials or altering unrelated settings unless the user explicitly requested it.
5. **Never expose secrets**: Never echo raw `apikey`, secret tokens inside `http_mcp[].headers`, or `observability.secret` in assistant replies, logs, or `memory_*` entries. Redact them when summarizing config state.

---

## 5. Creating & Maintaining User Skills

- Place user skills at `<Config Directory>/skills/<skill-name>/SKILL.md` (with optional `.md` / `.txt` auxiliary docs alongside `SKILL.md`).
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

---

## 6. Troubleshooting with `hyperbot.log`

When diagnosing model errors, MCP connection/timeout failures, reload warnings, compaction behavior, or Langfuse export issues, inspect `<Config Directory>/hyperbot.log`:
- Check configuration reload or MCP errors with `grep` or `read_file` on `hyperbot.log`.
- Check context compaction outcomes:
  `grep "Pre-LLM context compaction result" <Config Directory>/hyperbot.log`
  (possible outcomes: `success`, `no_update`, `summary_error`, `rebuild_unavailable`, `persistence_error`, `post_count_error`).
- If an MCP call times out, either narrow the query or raise that server's `timeout` (in seconds) in `hyperbot.yaml`; it will rebuild on the next turn.
