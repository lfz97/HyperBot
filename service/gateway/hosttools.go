package gateway

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

// maskedSecret 是对外展示时替换敏感值的占位符；写回时拒收，避免把脱敏串当成真实密钥落盘。
const maskedSecret = "***"

type agentSummary struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Model string `json:"model"`
}

type modelPresetSummary struct {
	Preset        string `json:"preset"`
	Model         string `json:"model"`
	APIType       string `json:"apitype"`
	ContextWindow int    `json:"contextwindow"`
	Vision        bool   `json:"vision"`
}

type listAgentsResult struct {
	Agents []agentSummary       `json:"agents"`
	Models []modelPresetSummary `json:"models"`
}

type listAgentsRequest struct{}

type addAgentRequest struct {
	ID       string            `json:"id" jsonschema:"description=New agent id: lowercase letter followed by letters/digits/underscore/dash, at most 32 characters. Must not already exist."`
	Name     string            `json:"name,omitempty" jsonschema:"description=Display name shown in the UI and prompt. Defaults to the id."`
	Model    string            `json:"model" jsonschema:"description=Name of an existing model preset in gateway.json."`
	Soul     string            `json:"soul,omitempty" jsonschema:"description=Persona markdown written to the new agent's SOUL.md."`
	Rules    string            `json:"rules,omitempty" jsonschema:"description=Operating rules markdown written to the new agent's AGENTS.md."`
	Worker   string            `json:"worker,omitempty" jsonschema:"description=Optional background Worker prompt appendix written to the new agent's WORKER.md."`
	HttpMcp  []config.HttpMCP  `json:"http_mcp,omitempty" jsonschema:"description=Optional HTTP MCP servers for the new agent."`
	StdinMcp []config.StdinMCP `json:"stdin_mcp,omitempty" jsonschema:"description=Optional stdin MCP servers for the new agent."`
}

type mcpServerSummary struct {
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Enabled     bool              `json:"enabled"`
	Type        string            `json:"type,omitempty"`
	Endpoint    string            `json:"endpoint,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Description string            `json:"description,omitempty"`
	Timeout     int               `json:"timeout,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
}

type mcpListRequest struct {
	AgentID string `json:"agent_id,omitempty" jsonschema:"description=Target agent id. Defaults to the calling agent."`
}

type mcpListResult struct {
	AgentID string             `json:"agent_id"`
	Servers []mcpServerSummary `json:"servers"`
}

type mcpUpsertRequest struct {
	AgentID     string            `json:"agent_id,omitempty" jsonschema:"description=Target agent id. Defaults to the calling agent."`
	Kind        string            `json:"kind" jsonschema:"description=Transport family.,enum=http,enum=stdin"`
	Name        string            `json:"name" jsonschema:"description=Server name, unique across both transport families for this agent. Determines the tool prefix {name}_{toolName}."`
	Enabled     *bool             `json:"enabled,omitempty" jsonschema:"description=Whether the server is active. Defaults to true when creating."`
	Type        string            `json:"type,omitempty" jsonschema:"description=HTTP transport type. Defaults to streamable_http.,enum=sse,enum=streamable_http"`
	Endpoint    string            `json:"endpoint,omitempty" jsonschema:"description=HTTP MCP endpoint URL. Required when creating an http server."`
	Headers     map[string]string `json:"headers,omitempty" jsonschema:"description=HTTP headers. Omit entirely to keep the stored values; the masked placeholder *** is rejected."`
	Command     string            `json:"command,omitempty" jsonschema:"description=Stdin MCP executable. Required when creating a stdin server."`
	Args        []string          `json:"args,omitempty" jsonschema:"description=Stdin MCP arguments."`
	Description *string           `json:"description,omitempty" jsonschema:"description=Optional server description; pass empty string to clear."`
	Timeout     *int              `json:"timeout,omitempty" jsonschema:"description=Per-call timeout in seconds. <=0 uses the default."`
}

type mcpRemoveRequest struct {
	AgentID string `json:"agent_id,omitempty" jsonschema:"description=Target agent id. Defaults to the calling agent."`
	Kind    string `json:"kind" jsonschema:"description=Transport family.,enum=http,enum=stdin"`
	Name    string `json:"name" jsonschema:"description=Server name to remove."`
}

// hostTools 构造注入给全部主 Agent 的宿主工具（写入目标限定在 agents/<id>/ 目录，不碰 gateway.json）。
// 这些工具在 turn 内只更新磁盘清单与目录快照（绝不驱逐或关闭在途 Engine），MCP 变更统一下次 /reload 生效。
func (g *Gateway) hostTools(agentID string) []tool.Tool {
	return []tool.Tool{
		function.NewFunctionTool(
			func(_ context.Context, _ listAgentsRequest) (listAgentsResult, error) {
				return g.toolListAgents()
			},
			function.WithName("gateway_list_agents"),
			function.WithDescription("List every agent on this HyperBot host (id, display name, model preset) and the available model presets. Credentials are never returned."),
		),
		function.NewFunctionTool(
			func(ctx context.Context, req addAgentRequest) (map[string]string, error) {
				return g.toolAddAgent(ctx, req)
			},
			function.WithName("gateway_add_agent"),
			function.WithDescription("Create a new agent package (agents/<id>/agent.json) from an existing model preset, optionally seeding its SOUL.md persona, AGENTS.md rules, and WORKER.md appendix, then register it immediately (started lazily on first use). Rejects an id that already exists. Never modifies gateway.json; cannot delete agents or change model presets, API keys, or global settings."),
			function.WithConcurrencySafe(false),
		),
		function.NewFunctionTool(
			func(_ context.Context, req mcpListRequest) (mcpListResult, error) {
				return g.toolListMCP(agentID, req.AgentID)
			},
			function.WithName("mcp_list"),
			function.WithDescription("List an agent's HTTP and stdin MCP servers. Header values are masked; use mcp_upsert without the headers field to keep the stored values."),
		),
		function.NewFunctionTool(
			func(ctx context.Context, req mcpUpsertRequest) (map[string]string, error) {
				return g.toolUpsertMCP(ctx, agentID, req)
			},
			function.WithName("mcp_upsert"),
			function.WithDescription("Add or update one MCP server in an agent's agent.json and validate atomically without touching gateway.json. Omitted fields keep their stored values; omit headers entirely to preserve secrets. Ask the user to run /reload (or /reload all) to apply the MCP change."),
			function.WithConcurrencySafe(false),
		),
		function.NewFunctionTool(
			func(ctx context.Context, req mcpRemoveRequest) (map[string]string, error) {
				return g.toolRemoveMCP(ctx, agentID, req)
			},
			function.WithName("mcp_remove"),
			function.WithDescription("Remove one MCP server from an agent's agent.json and validate atomically without touching gateway.json. Ask the user to run /reload (or /reload all) to apply the MCP change."),
			function.WithConcurrencySafe(false),
		),
	}
}

func (g *Gateway) toolListAgents() (listAgentsResult, error) {
	cfg := g.store.Snapshot()
	if cfg == nil {
		return listAgentsResult{}, fmt.Errorf("gateway config is not loaded")
	}
	res := listAgentsResult{
		Agents: make([]agentSummary, 0, len(cfg.Agents)),
		Models: make([]modelPresetSummary, 0, len(cfg.Models)),
	}
	for _, id := range sortedAgentIDs(cfg.Agents) {
		ag := cfg.Agents[id]
		res.Agents = append(res.Agents, agentSummary{
			ID:    id,
			Name:  cfg.AgentDisplayName(id),
			Model: ag.Model,
		})
	}
	presets := make([]string, 0, len(cfg.Models))
	for name := range cfg.Models {
		presets = append(presets, name)
	}
	sort.Strings(presets)
	for _, name := range presets {
		m := cfg.Models[name]
		// 刻意不含 apikey / auth_header / baseurl 值：密钥与含鉴权参数的 URL 只归人管
		res.Models = append(res.Models, modelPresetSummary{
			Preset: name, Model: m.Model, APIType: m.APIType, ContextWindow: m.ContextWindow, Vision: m.Vision,
		})
	}
	return res, nil
}

func (g *Gateway) toolAddAgent(ctx context.Context, req addAgentRequest) (map[string]string, error) {
	id := strings.TrimSpace(req.ID)
	if !agentIDPattern.MatchString(id) {
		return nil, fmt.Errorf("invalid agent id %q: must match %s", id, agentIDPattern.String())
	}
	preset := strings.TrimSpace(req.Model)
	if preset == "" {
		return nil, fmt.Errorf("model preset name is required")
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	ag := AgentConfig{
		Name:     strings.TrimSpace(req.Name),
		Model:    preset,
		HttpMcp:  config.CloneHttpMCPs(req.HttpMcp),
		StdinMcp: config.CloneStdinMCPs(req.StdinMcp),
	}
	if ag.Name == "" {
		ag.Name = id
	}

	updated, err := g.store.CreateAgent(id, ag, req.Soul, req.Rules, req.Worker)
	if err != nil {
		return nil, err
	}
	if err := g.setCatalogLocked(updated); err != nil {
		return nil, fmt.Errorf("agent %q persisted but failed to register: %w", id, err)
	}
	return map[string]string{
		"id":       id,
		"name":     ag.Name,
		"model":    preset,
		"data_dir": agentDir(g.store.configDir(), id),
		"status":   "registered",
	}, nil
}

// writePersonaSeed 把模型给出的人设/规范/Worker 补充提示词落进新 Agent 的数据目录。
func writePersonaSeed(dataDir, soul, rules, worker string) error {
	if strings.TrimSpace(soul) == "" && strings.TrimSpace(rules) == "" && strings.TrimSpace(worker) == "" {
		return nil
	}
	if strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("agent data directory is not resolved")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create agent data directory: %w", err)
	}
	for name, body := range map[string]string{
		PersonaSoulFile:   soul,
		PersonaAgentsFile: rules,
		PersonaWorkerFile: worker,
	} {
		if strings.TrimSpace(body) == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dataDir, name), []byte(strings.TrimSpace(body)+"\n"), 0o600); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// resolveToolAgentID 把工具入参里的可选 agent_id 收敛到调用方自己，并校验存在性。
func (g *Gateway) resolveToolAgentID(caller, requested string) (string, *GatewayConfig, error) {
	cfg := g.store.Snapshot()
	if cfg == nil {
		return "", nil, fmt.Errorf("gateway config is not loaded")
	}
	id := strings.TrimSpace(requested)
	if id == "" {
		id = caller
	}
	if _, ok := cfg.Agents[id]; !ok {
		return "", nil, fmt.Errorf("agent %q not found; use gateway_list_agents to see available agents", id)
	}
	return id, cfg, nil
}

func (g *Gateway) toolListMCP(caller, requested string) (mcpListResult, error) {
	id, cfg, err := g.resolveToolAgentID(caller, requested)
	if err != nil {
		return mcpListResult{}, err
	}
	ag := cfg.Agents[id]
	res := mcpListResult{AgentID: id, Servers: make([]mcpServerSummary, 0, len(ag.HttpMcp)+len(ag.StdinMcp))}
	for _, h := range ag.HttpMcp {
		res.Servers = append(res.Servers, mcpServerSummary{
			Kind: "http", Name: h.Name, Enabled: h.Enabled, Type: string(h.Type),
			Endpoint: h.Endpoint, Description: h.Description, Timeout: h.Timeout,
			Headers: maskHeaders(h.Headers),
		})
	}
	for _, s := range ag.StdinMcp {
		res.Servers = append(res.Servers, mcpServerSummary{
			Kind: "stdin", Name: s.Name, Enabled: s.Enabled, Command: s.Command,
			Args: s.Args, Description: s.Description, Timeout: s.Timeout,
		})
	}
	return res, nil
}

func maskHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for k := range headers {
		out[k] = maskedSecret
	}
	return out
}

func parseMCPTarget(caller, requested, rawKind, rawName string) (targetID, kind, name string, err error) {
	kind = strings.ToLower(strings.TrimSpace(rawKind))
	name = strings.TrimSpace(rawName)
	if kind != "http" && kind != "stdin" {
		return "", "", "", fmt.Errorf("kind must be http or stdin, got %q", rawKind)
	}
	if name == "" {
		return "", "", "", fmt.Errorf("server name is required")
	}
	targetID = strings.TrimSpace(requested)
	if targetID == "" {
		targetID = caller
	}
	return targetID, kind, name, nil
}

func (g *Gateway) toolUpsertMCP(ctx context.Context, caller string, req mcpUpsertRequest) (map[string]string, error) {
	targetID, kind, name, err := parseMCPTarget(caller, req.AgentID, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	for k, v := range req.Headers {
		if strings.TrimSpace(v) == maskedSecret {
			return nil, fmt.Errorf("header %q carries the masked placeholder %s; omit the headers field entirely to keep the stored values", k, maskedSecret)
		}
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	updated, err := g.store.PatchAgent(targetID, func(ag *AgentConfig) error {
		// 工具前缀按名字全局唯一，跨 transport 也不允许撞名
		for _, h := range ag.HttpMcp {
			if h.Name == name && kind != "http" {
				return fmt.Errorf("server %q already exists as http; remove it first or reuse kind=http", name)
			}
		}
		for _, s := range ag.StdinMcp {
			if s.Name == name && kind != "stdin" {
				return fmt.Errorf("server %q already exists as stdin; remove it first or reuse kind=stdin", name)
			}
		}
		if kind == "http" {
			return upsertHTTPMCP(ag, name, req)
		}
		return upsertStdinMCP(ag, name, req)
	})
	if err != nil {
		return nil, err
	}
	if err := g.setCatalogLocked(updated); err != nil {
		return nil, fmt.Errorf("MCP change persisted but failed to register: %w", err)
	}
	return map[string]string{
		"agent_id": targetID,
		"kind":     kind,
		"name":     name,
		"status":   "saved",
		"note":     "Run /reload to apply MCP changes.",
	}, nil
}

func upsertHTTPMCP(ag *AgentConfig, name string, req mcpUpsertRequest) error {
	idx := -1
	for i, h := range ag.HttpMcp {
		if h.Name == name {
			idx = i
			break
		}
	}
	srv := config.HttpMCP{Enabled: true, Name: name, Type: config.Streamable_HTTP}
	if idx >= 0 {
		srv = ag.HttpMcp[idx]
	}
	if req.Enabled != nil {
		srv.Enabled = *req.Enabled
	}
	if t := strings.TrimSpace(req.Type); t != "" {
		if t != string(config.SSE) && t != string(config.Streamable_HTTP) {
			return fmt.Errorf("type must be %s or %s, got %q", config.SSE, config.Streamable_HTTP, req.Type)
		}
		srv.Type = config.MCPtype(t)
	}
	if e := strings.TrimSpace(req.Endpoint); e != "" {
		srv.Endpoint = e
	}
	if srv.Endpoint == "" {
		return fmt.Errorf("endpoint is required for http MCP server %q", name)
	}
	// headers 为 nil 表示未提供，保留已存密钥；显式给出则整份替换
	if req.Headers != nil {
		srv.Headers = req.Headers
	}
	if req.Description != nil {
		srv.Description = strings.TrimSpace(*req.Description)
	}
	if req.Timeout != nil {
		if *req.Timeout < 0 {
			return fmt.Errorf("timeout must be >= 0, got %d", *req.Timeout)
		}
		srv.Timeout = *req.Timeout
	}
	if idx >= 0 {
		ag.HttpMcp[idx] = srv
	} else {
		ag.HttpMcp = append(ag.HttpMcp, srv)
	}
	return nil
}

func upsertStdinMCP(ag *AgentConfig, name string, req mcpUpsertRequest) error {
	idx := -1
	for i, s := range ag.StdinMcp {
		if s.Name == name {
			idx = i
			break
		}
	}
	srv := config.StdinMCP{Enabled: true, Name: name}
	if idx >= 0 {
		srv = ag.StdinMcp[idx]
	}
	if req.Enabled != nil {
		srv.Enabled = *req.Enabled
	}
	if c := strings.TrimSpace(req.Command); c != "" {
		srv.Command = c
	}
	if srv.Command == "" {
		return fmt.Errorf("command is required for stdin MCP server %q", name)
	}
	if req.Args != nil {
		srv.Args = req.Args
	}
	if req.Description != nil {
		srv.Description = strings.TrimSpace(*req.Description)
	}
	if req.Timeout != nil {
		if *req.Timeout < 0 {
			return fmt.Errorf("timeout must be >= 0, got %d", *req.Timeout)
		}
		srv.Timeout = *req.Timeout
	}
	if idx >= 0 {
		ag.StdinMcp[idx] = srv
	} else {
		ag.StdinMcp = append(ag.StdinMcp, srv)
	}
	return nil
}

func (g *Gateway) toolRemoveMCP(ctx context.Context, caller string, req mcpRemoveRequest) (map[string]string, error) {
	targetID, kind, name, err := parseMCPTarget(caller, req.AgentID, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	updated, err := g.store.PatchAgent(targetID, func(ag *AgentConfig) error {
		found := false
		if kind == "http" {
			kept := ag.HttpMcp[:0]
			for _, h := range ag.HttpMcp {
				if h.Name == name {
					found = true
					continue
				}
				kept = append(kept, h)
			}
			ag.HttpMcp = kept
		} else {
			kept := ag.StdinMcp[:0]
			for _, s := range ag.StdinMcp {
				if s.Name == name {
					found = true
					continue
				}
				kept = append(kept, s)
			}
			ag.StdinMcp = kept
		}
		if !found {
			return fmt.Errorf("%s MCP server %q not found on agent %q", kind, name, targetID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := g.setCatalogLocked(updated); err != nil {
		return nil, fmt.Errorf("MCP removal persisted but failed to register: %w", err)
	}
	return map[string]string{
		"agent_id": targetID,
		"kind":     kind,
		"name":     name,
		"status":   "removed",
		"note":     "Run /reload to apply MCP changes.",
	}, nil
}
