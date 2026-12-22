package gateway

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"HyperBot/service/api"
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

type updateAgentRequest struct {
	AgentID string  `json:"agent_id,omitempty" jsonschema:"description=Target agent id. Defaults to the calling agent."`
	Name    *string `json:"name,omitempty" jsonschema:"description=New display name shown in the UI and prompt. Pass empty string to reset to the agent id; omit to keep unchanged."`
	Model   *string `json:"model,omitempty" jsonschema:"description=Name of an existing model preset in gateway.json to switch this agent to. Omit to keep unchanged."`
}

type listIMChannelsRequest struct {
	AgentID string `json:"agent_id,omitempty" jsonschema:"description=Target agent id used to mark the 'current' binding flag. Defaults to the calling agent."`
}

type listIMChannelsResult struct {
	AgentID  string                 `json:"agent_id"`
	Channels []api.IMChannelSummary `json:"channels"`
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

// hostToolset 聚合宿主工具所需的最小依赖（不触碰房间锁或在途 Engine，变更统一下次 /reload 生效）。
type hostToolset struct {
	store      *ConfigStore
	reloadMu   *sync.Mutex
	setCatalog func(*GatewayConfig) error
	imChannels IMChannelLister
}

func (g *Gateway) newHostToolset() *hostToolset {
	return &hostToolset{
		store:      g.store,
		reloadMu:   &g.reloadMu,
		setCatalog: g.setCatalogLocked,
		imChannels: g.imChannelLister(),
	}
}

// hostTools 构造注入给全部主 Agent 的宿主工具（写入目标限定在 agents/<id>/ 目录，不碰 gateway.json 与 adapters.json）。
func (g *Gateway) hostTools(agentID string) []tool.Tool {
	return g.newHostToolset().tools(agentID)
}

func (h *hostToolset) tools(agentID string) []tool.Tool {
	tools := []tool.Tool{
		function.NewFunctionTool(
			func(_ context.Context, _ listAgentsRequest) (listAgentsResult, error) {
				return h.listAgents()
			},
			function.WithName("gateway_list_agents"),
			function.WithDescription("List every agent on this HyperBot host (id, display name, model preset) and the available model presets. Credentials are never returned."),
		),
		function.NewFunctionTool(
			func(_ context.Context, req addAgentRequest) (map[string]string, error) {
				return h.addAgent(req)
			},
			function.WithName("gateway_add_agent"),
			function.WithDescription("Create a new agent package (agents/<id>/agent.json) from an existing model preset, optionally seeding its SOUL.md persona, AGENTS.md rules, and WORKER.md appendix, then register it immediately (started lazily on first use). Rejects an id that already exists. Never modifies gateway.json; cannot delete agents or change model presets, API keys, or global settings."),
			function.WithConcurrencySafe(false),
		),
		function.NewFunctionTool(
			func(_ context.Context, req updateAgentRequest) (map[string]string, error) {
				return h.updateAgent(agentID, req)
			},
			function.WithName("gateway_update_agent"),
			function.WithDescription("Update an existing agent's display name and/or switch its model preset to another existing preset in gateway.json, writing atomically to agents/<id>/agent.json while preserving MCP servers. Never modifies gateway.json or credentials. Ask the user to run /reload (or /reload all) to apply changes to a running instance."),
			function.WithConcurrencySafe(false),
		),
		function.NewFunctionTool(
			func(_ context.Context, req mcpListRequest) (mcpListResult, error) {
				return h.listMCP(agentID, req.AgentID)
			},
			function.WithName("mcp_list"),
			function.WithDescription("List an agent's HTTP and stdin MCP servers. Header values are masked; use mcp_upsert without the headers field to keep the stored values."),
		),
		function.NewFunctionTool(
			func(_ context.Context, req mcpUpsertRequest) (map[string]string, error) {
				return h.upsertMCP(agentID, req)
			},
			function.WithName("mcp_upsert"),
			function.WithDescription("Add or update one MCP server in an agent's agent.json and validate atomically without touching gateway.json. Omitted fields keep their stored values; omit headers entirely to preserve secrets. Ask the user to run /reload (or /reload all) to apply the MCP change."),
			function.WithConcurrencySafe(false),
		),
		function.NewFunctionTool(
			func(_ context.Context, req mcpRemoveRequest) (map[string]string, error) {
				return h.removeMCP(agentID, req)
			},
			function.WithName("mcp_remove"),
			function.WithDescription("Remove one MCP server from an agent's agent.json and validate atomically without touching gateway.json. Ask the user to run /reload (or /reload all) to apply the MCP change."),
			function.WithConcurrencySafe(false),
		),
	}
	if h.imChannels != nil {
		tools = append(tools, function.NewFunctionTool(
			func(_ context.Context, req listIMChannelsRequest) (listIMChannelsResult, error) {
				return h.listIMChannels(agentID, req.AgentID)
			},
			function.WithName("gateway_list_im_channels"),
			function.WithDescription("Read-only: list all configured IM channels (QQ / Telegram) on this host, including platform type, enabled state, redacted account ID, allowlist count, and which agent each channel is bound to. Secrets are never returned; modifying IM channels or bindings is human-only via /im or adapters.json."),
		))
	}
	return tools
}

func (h *hostToolset) commitCatalog(persist func() (*GatewayConfig, error), regErrPrefix string) error {
	h.reloadMu.Lock()
	defer h.reloadMu.Unlock()
	updated, err := persist()
	if err != nil {
		return err
	}
	if err := h.setCatalog(updated); err != nil {
		return fmt.Errorf("%s: %w", regErrPrefix, err)
	}
	return nil
}

func (h *hostToolset) listAgents() (listAgentsResult, error) {
	cfg := h.store.Snapshot()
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
	// 刻意不含 apikey / auth_header / baseurl 值：密钥与含鉴权参数的 URL 只归人管
	for _, p := range sortedModelPresets(cfg.Models, "") {
		res.Models = append(res.Models, modelPresetSummary{
			Preset: p.Preset, Model: p.Model, APIType: p.APIType, ContextWindow: p.ContextWindow, Vision: p.Vision,
		})
	}
	return res, nil
}

func (h *hostToolset) addAgent(req addAgentRequest) (map[string]string, error) {
	id := strings.TrimSpace(req.ID)
	if err := api.ValidateAgentID(id); err != nil {
		return nil, err
	}
	preset := strings.TrimSpace(req.Model)
	if preset == "" {
		return nil, fmt.Errorf("model preset name is required")
	}

	ag := AgentConfig{
		Name:     strings.TrimSpace(req.Name),
		Model:    preset,
		HttpMcp:  config.CloneHttpMCPs(req.HttpMcp),
		StdinMcp: config.CloneStdinMCPs(req.StdinMcp),
	}
	if ag.Name == "" {
		ag.Name = id
	}

	err := h.commitCatalog(func() (*GatewayConfig, error) {
		return h.store.CreateAgent(id, ag, req.Soul, req.Rules, req.Worker)
	}, fmt.Sprintf("agent %q persisted but failed to register", id))
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"id":       id,
		"name":     ag.Name,
		"model":    preset,
		"data_dir": agentDir(h.store.configDir(), id),
		"status":   "registered",
	}, nil
}

func (h *hostToolset) updateAgent(caller string, req updateAgentRequest) (map[string]string, error) {
	id, _, err := h.resolveAgentID(caller, req.AgentID)
	if err != nil {
		return nil, err
	}
	if req.Name == nil && req.Model == nil {
		return nil, fmt.Errorf("at least one of name or model must be provided")
	}
	if req.Model != nil && strings.TrimSpace(*req.Model) == "" {
		return nil, fmt.Errorf("model preset name cannot be empty")
	}

	var updatedName, updatedModel string
	err = h.commitCatalog(func() (*GatewayConfig, error) {
		return h.store.PatchAgent(id, func(ag *AgentConfig) error {
			if req.Name != nil {
				ag.Name = strings.TrimSpace(*req.Name)
			}
			if req.Model != nil {
				ag.Model = strings.TrimSpace(*req.Model)
			}
			updatedName = ag.Name
			if updatedName == "" {
				updatedName = id
			}
			updatedModel = ag.Model
			return nil
		})
	}, fmt.Sprintf("agent %q updated on disk but catalog update failed", id))
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"status": "updated",
		"agent":  id,
		"name":   updatedName,
		"model":  updatedModel,
		"note":   "Agent manifest updated. Ask the user to run /reload (or /reload all) to apply changes to the running instance.",
	}, nil
}

func (h *hostToolset) listIMChannels(caller, requested string) (listIMChannelsResult, error) {
	if h.imChannels == nil {
		return listIMChannelsResult{}, fmt.Errorf("IM channel inspector is not configured")
	}
	id, _, err := h.resolveAgentID(caller, requested)
	if err != nil {
		return listIMChannelsResult{}, err
	}
	channels := h.imChannels(id)
	if channels == nil {
		channels = []api.IMChannelSummary{}
	}
	return listIMChannelsResult{
		AgentID:  id,
		Channels: channels,
	}, nil
}

// resolveAgentID 把工具入参里的可选 agent_id 收敛到调用方自己，并校验存在性。
func (h *hostToolset) resolveAgentID(caller, requested string) (string, *GatewayConfig, error) {
	cfg := h.store.Snapshot()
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

func (h *hostToolset) listMCP(caller, requested string) (mcpListResult, error) {
	id, cfg, err := h.resolveAgentID(caller, requested)
	if err != nil {
		return mcpListResult{}, err
	}
	ag := cfg.Agents[id]
	res := mcpListResult{AgentID: id, Servers: make([]mcpServerSummary, 0, len(ag.HttpMcp)+len(ag.StdinMcp))}
	for _, hSrv := range ag.HttpMcp {
		res.Servers = append(res.Servers, mcpServerSummary{
			Kind: "http", Name: hSrv.Name, Enabled: hSrv.Enabled, Type: string(hSrv.Type),
			Endpoint: hSrv.Endpoint, Description: hSrv.Description, Timeout: hSrv.Timeout,
			Headers: maskHeaders(hSrv.Headers),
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

func applyCommonMCPFields(req mcpUpsertRequest, enabled *bool, desc *string, timeout *int) error {
	if req.Enabled != nil {
		*enabled = *req.Enabled
	}
	if req.Description != nil {
		*desc = strings.TrimSpace(*req.Description)
	}
	if req.Timeout != nil {
		if *req.Timeout < 0 {
			return fmt.Errorf("timeout must be >= 0, got %d", *req.Timeout)
		}
		*timeout = *req.Timeout
	}
	return nil
}

func (h *hostToolset) upsertMCP(caller string, req mcpUpsertRequest) (map[string]string, error) {
	targetID, kind, name, err := parseMCPTarget(caller, req.AgentID, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	for k, v := range req.Headers {
		if strings.TrimSpace(v) == maskedSecret {
			return nil, fmt.Errorf("header %q carries the masked placeholder %s; omit the headers field entirely to keep the stored values", k, maskedSecret)
		}
	}

	err = h.commitCatalog(func() (*GatewayConfig, error) {
		return h.store.PatchAgent(targetID, func(ag *AgentConfig) error {
			// 工具前缀按名字全局唯一，跨 transport 也不允许撞名
			for _, hSrv := range ag.HttpMcp {
				if hSrv.Name == name && kind != "http" {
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
	}, "MCP change persisted but failed to register")
	if err != nil {
		return nil, err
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
	idx := slices.IndexFunc(ag.HttpMcp, func(h config.HttpMCP) bool { return h.Name == name })
	srv := config.HttpMCP{Enabled: true, Name: name, Type: config.Streamable_HTTP}
	if idx >= 0 {
		srv = ag.HttpMcp[idx]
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
	if err := applyCommonMCPFields(req, &srv.Enabled, &srv.Description, &srv.Timeout); err != nil {
		return err
	}
	if idx >= 0 {
		ag.HttpMcp[idx] = srv
	} else {
		ag.HttpMcp = append(ag.HttpMcp, srv)
	}
	return nil
}

func upsertStdinMCP(ag *AgentConfig, name string, req mcpUpsertRequest) error {
	idx := slices.IndexFunc(ag.StdinMcp, func(s config.StdinMCP) bool { return s.Name == name })
	srv := config.StdinMCP{Enabled: true, Name: name}
	if idx >= 0 {
		srv = ag.StdinMcp[idx]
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
	if err := applyCommonMCPFields(req, &srv.Enabled, &srv.Description, &srv.Timeout); err != nil {
		return err
	}
	if idx >= 0 {
		ag.StdinMcp[idx] = srv
	} else {
		ag.StdinMcp = append(ag.StdinMcp, srv)
	}
	return nil
}

func (h *hostToolset) removeMCP(caller string, req mcpRemoveRequest) (map[string]string, error) {
	targetID, kind, name, err := parseMCPTarget(caller, req.AgentID, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}

	err = h.commitCatalog(func() (*GatewayConfig, error) {
		return h.store.PatchAgent(targetID, func(ag *AgentConfig) error {
			found := false
			if kind == "http" {
				before := len(ag.HttpMcp)
				ag.HttpMcp = slices.DeleteFunc(ag.HttpMcp, func(srv config.HttpMCP) bool { return srv.Name == name })
				found = len(ag.HttpMcp) < before
			} else {
				before := len(ag.StdinMcp)
				ag.StdinMcp = slices.DeleteFunc(ag.StdinMcp, func(srv config.StdinMCP) bool { return srv.Name == name })
				found = len(ag.StdinMcp) < before
			}
			if !found {
				return fmt.Errorf("%s MCP server %q not found on agent %q", kind, name, targetID)
			}
			return nil
		})
	}, "MCP removal persisted but failed to register")
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"agent_id": targetID,
		"kind":     kind,
		"name":     name,
		"status":   "removed",
		"note":     "Run /reload to apply MCP changes.",
	}, nil
}
