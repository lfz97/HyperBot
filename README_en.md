# HyperBot

A terminal-native AI Agent assistant: multi-model (OpenAI / Anthropic), MCP tool integration, local command execution and long-term memory. Single-binary deployment, ready out of the box.

## Key Features

- **Multi-model**: OpenAI-compatible APIs (GPT, DeepSeek, etc.) and Anthropic Claude. Switch models with one config line; DeepSeek variants are auto-detected
- **MCP integration**: SSE / Streamable HTTP / stdin transports, any number of toolsets configured via a YAML list
- **Local command execution**: built-in command lifecycle tools (submit → status → output → intervene → kill). PTY-based, so interactive tools like `ssh` and `sudo` work. The agent can autonomously complete the "write code → compile → run → debug" loop
- **Multimodal image reading**: enable `model.vision` to give the agent a `view_image` tool — local images are content-sniffed, auto-compressed to fit provider limits, and delivered back into the same turn via the steer queue
- **Context management**: automatic session summarization + window-scaled tool result compaction — preserves prefix KV cache stability while keeping long conversations within context limits
- **Long-term memory**: persistent SQLite memory that the agent writes through memory tools; relevant entries are recalled into the request tail every turn
- **Skill system**: drop a `SKILL.md` into `.hyperbot/skills/` to inject domain knowledge
- **Real-time streaming**: reasoning and tool calls visible as they happen

## Quick Start

**Requirements**: Linux / macOS (Windows users: use [WSL](https://learn.microsoft.com/en-us/windows/wsl/) — native Windows lacks PTY support), Go 1.26+ (build only), any OpenAI-compatible or Anthropic API key.

```bash
git clone https://github.com/lfz97/HyperBot.git
cd HyperBot
go build -o HyperBot ./cmd
./HyperBot
```

On first run, `.hyperbot/hyperbot.yaml` is generated automatically. Fill in your API key and restart.

**Controls**:

| Action | What It Does |
|--------|-------------|
| Enter | Send message (Shift+Enter for newline) |
| ESC | Interrupt current response |
| `/` | Command list (keep typing to filter; Enter completes the selection, press Enter again to run it) |
| `/new` | Start a new conversation |
| `/clear` | Clear the screen (on-screen records only, conversation context is kept) |
| `/goal <objective>` | Start goal mode for this session; the main agent will not end with a normal summary before the goal is achieved |
| `/resume` | Resume a previous session (pick from a popup) |
| `/exit` | Quit |

## Deployment

Single-binary deployment: one executable + one `.hyperbot/` config directory is a complete instance. No Docker, no database, no runtime dependencies. The only requirement is a readable/writable directory.

```bash
# Run from any directory; config directory is auto-generated on first run
./HyperBot
```

Migration is just copying two things — all data (config, memory, skills) is preserved:

```bash
scp HyperBot user@host:/opt/hyperbot/
scp -r .hyperbot user@host:/opt/hyperbot/
```

## Configuration

`.hyperbot/hyperbot.yaml` is auto-generated on first run. Core fields:

```yaml
model:
  model: "deepseek-reasoner"      # Model name
  baseurl: "https://api.deepseek.com"
  apikey: "your-api-key"
  apitype: "openai"               # openai or anthropic
  auth_header: ""                 # Custom auth header name (e.g. "Authorization" / "X-Api-Key"); empty uses apitype default
  contextwindow: 1000000          # Context window; must be ≤ the model's actual limit
  stream: true                    # Streaming output
  vision: false                   # Multimodal image reading via the view_image tool (multimodal models only)
  max_view_images: 100            # Max images kept in the request view (oldest dropped); also caps per-turn deliveries; 0 = unlimited
```

MCP services are configured via the `http_mcp` (HTTP) and `stdin_mcp` (subprocess) lists. Other options are documented as comments in the generated config file.

## License

MIT
