package gateway

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"HyperBot/service/api"
	"HyperBot/service/engine/config"
	"HyperBot/service/layout"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

// 网关宿主管理工具名常量。
const (
	GatewayListAgentsToolName     = "gateway_list_agents"
	GatewayAddAgentToolName       = "gateway_add_agent"
	GatewayUpdateAgentToolName    = "gateway_update_agent"
	GatewayListIMChannelsToolName = "gateway_list_im_channels"
	MCPListToolName               = "mcp_list"
	MCPUpsertToolName             = "mcp_upsert"
	MCPRemoveToolName             = "mcp_remove"
)

// maskedSecret 是对外展示时替换敏感值的占位符；写回时拒收，避免把脱敏串当成真实密钥落盘。
const maskedSecret = "***"

type hostAgentSummary struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	ModelPreset string   `json:"model_preset"`
	MCPs        []string `json:"mcps,omitempty"`
}

type hostModelPresetSummary struct {
	Preset        string `json:"preset"`
	Model         string `json:"model"`
	APIType       string `json:"api_type"`
	ContextWindow int    `json:"context_window"`
	Vision        bool   `json:"vision"`
}

type listAgentsResult struct {
	Agents []hostAgentSummary       `json:"agents"`
	Models []hostModelPresetSummary `json:"models"`
}

type listAgentsRequest struct{}

type addAgentRequest struct {
	AgentID     string   `json:"agent_id" jsonschema:"description=New agent id: lowercase letter followed by letters/digits/underscore/dash, at most 32 characters. Must not already exist."`
	Name        string   `json:"name,omitempty" jsonschema:"description=Display name shown in the UI and prompt. Defaults to the agent_id."`
	ModelPreset string   `json:"model_preset" jsonschema:"description=Name of an existing model preset in gateway.json."`
	MCPs        []string `json:"mcps,omitempty" jsonschema:"description=Optional list of MCP server IDs from mcp.json to attach to the new agent."`
	Soul        string   `json:"soul,omitempty" jsonschema:"description=Persona markdown written to the new agent's SOUL.md."`
	Rules       string   `json:"rules,omitempty" jsonschema:"description=Operating rules markdown written to the new agent's AGENTS.md."`
	Worker      string   `json:"worker,omitempty" jsonschema:"description=Optional background Worker prompt appendix written to the new agent's WORKER.md."`
}

type addAgentResult struct {
	Status      string   `json:"status"`
	AgentID     string   `json:"agent_id"`
	Name        string   `json:"name"`
	ModelPreset string   `json:"model_preset"`
	MCPs        []string `json:"mcps,omitempty"`
	DataDir     string   `json:"data_dir"`
	Note        string   `json:"note,omitempty"`
}

type updateAgentRequest struct {
	AgentID     string    `json:"agent_id,omitempty" jsonschema:"description=Target agent id. Defaults to the calling agent."`
	Name        *string   `json:"name,omitempty" jsonschema:"description=New display name shown in the UI and prompt. Pass empty string to reset to the agent id; omit to keep unchanged."`
	ModelPreset *string   `json:"model_preset,omitempty" jsonschema:"description=Name of an existing model preset in gateway.json to switch this agent to. Omit to keep unchanged."`
	MCPs        *[]string `json:"mcps,omitempty" jsonschema:"description=Full replacement list of MCP server IDs from mcp.json to attach to this agent. Pass [] to detach all MCPs; omit to keep unchanged."`
}

type updateAgentResult struct {
	Status      string   `json:"status"`
	AgentID     string   `json:"agent_id"`
	Name        string   `json:"name"`
	ModelPreset string   `json:"model_preset"`
	MCPs        []string `json:"mcps,omitempty"`
	Note        string   `json:"note,omitempty"`
}

type listIMChannelsRequest struct {
	AgentID string `json:"agent_id,omitempty" jsonschema:"description=Target agent id used to mark the 'bound_to_this_agent' binding flag. Defaults to the calling agent."`
}

type hostIMChannelSummary struct {
	Name             string `json:"name"`
	Type             string `json:"type"`
	Enabled          bool   `json:"enabled"`
	AccountID        string `json:"account_id,omitempty"`
	AllowUsersCount  int    `json:"allow_users_count,omitempty"`
	AllowAll         bool   `json:"allow_all,omitempty"`
	BoundAgentID     string `json:"bound_agent_id,omitempty"`
	RouteCount       int    `json:"route_count,omitempty"`
	BoundToThisAgent bool   `json:"bound_to_this_agent,omitempty"`
}

type listIMChannelsResult struct {
	AgentID  string                 `json:"agent_id"`
	Channels []hostIMChannelSummary `json:"channels"`
}

type mcpServerSummary struct {
	ID          string            `json:"id"`
	Type        string            `json:"type"`
	Enabled     bool              `json:"enabled"`
	Endpoint    string            `json:"endpoint,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Description string            `json:"description,omitempty"`
	Timeout     int               `json:"timeout,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	UsedBy      []string          `json:"used_by,omitempty"`
}

type mcpListRequest struct{}

type mcpListResult struct {
	Servers []mcpServerSummary `json:"servers"`
}

type mcpUpsertRequest struct {
	ID          string            `json:"id" jsonschema:"description=MCP server id in mcp.json (letters/digits/underscore/dash, starting with letter or digit, max 64). Determines the tool prefix {id}_{toolName}."`
	Type        string            `json:"type,omitempty" jsonschema:"description=Transport type (required when creating).,enum=streamable_http,enum=sse,enum=stdin"`
	Enabled     *bool             `json:"enabled,omitempty" jsonschema:"description=Whether the server is active. Defaults to true when creating."`
	Endpoint    string            `json:"endpoint,omitempty" jsonschema:"description=HTTP MCP endpoint URL (for streamable_http or sse)."`
	Headers     map[string]string `json:"headers,omitempty" jsonschema:"description=HTTP headers. Omit entirely to keep the stored values; the masked placeholder *** is rejected."`
	Command     string            `json:"command,omitempty" jsonschema:"description=Stdin MCP executable (for stdin)."`
	Args        []string          `json:"args,omitempty" jsonschema:"description=Stdin MCP arguments. Omit to keep stored values when updating."`
	Description *string           `json:"description,omitempty" jsonschema:"description=Optional server description; pass empty string to clear."`
	Timeout     *int              `json:"timeout,omitempty" jsonschema:"description=Per-call timeout in seconds. <=0 uses the default."`
}

type mcpRemoveRequest struct {
	ID string `json:"id" jsonschema:"description=MCP server id in mcp.json to remove (must not be referenced by any agent)."`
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

// hostTools 构造注入给全部主 Agent 的宿主工具（写入目标限定在 agents/<id>/ 与 mcp.json，绝不碰 gateway.json 或 adapters/）。
func (g *Gateway) hostTools(agentID string) []tool.Tool {
	return g.newHostToolset().tools(agentID)
}

func (h *hostToolset) tools(agentID string) []tool.Tool {
	tools := []tool.Tool{
		function.NewFunctionTool(
			func(_ context.Context, _ listAgentsRequest) (listAgentsResult, error) {
				return h.listAgents()
			},
			function.WithName(GatewayListAgentsToolName),
			function.WithDescription("List every agent on this HyperBot host (id, display name, model_preset, attached MCP IDs) and the available model presets. Credentials are never returned."),
		),
		function.NewFunctionTool(
			func(_ context.Context, req addAgentRequest) (addAgentResult, error) {
				return h.addAgent(req)
			},
			function.WithName(GatewayAddAgentToolName),
			function.WithDescription("Create a new agent package (agents/<agent_id>/agent.json) from an existing model_preset and optional MCP server IDs from mcp.json, optionally seeding its SOUL.md persona, AGENTS.md rules, and WORKER.md appendix, then register it immediately (started lazily on first use). Rejects an agent_id that already exists. Never modifies gateway.json; cannot delete agents or change model presets, API keys, or global settings."),
			function.WithConcurrencySafe(false),
		),
		function.NewFunctionTool(
			func(_ context.Context, req updateAgentRequest) (updateAgentResult, error) {
				return h.updateAgent(agentID, req)
			},
			function.WithName(GatewayUpdateAgentToolName),
			function.WithDescription("Update an existing agent's display name, model_preset (existing preset in gateway.json), and/or attached MCP server ID list (existing IDs in mcp.json; pass [] to detach all), writing atomically to agents/<agent_id>/agent.json. Never modifies gateway.json, mcp.json, or credentials. Ask the user to run /reload (or /reload all) to apply changes to a running instance."),
			function.WithConcurrencySafe(false),
		),
		function.NewFunctionTool(
			func(_ context.Context, _ mcpListRequest) (mcpListResult, error) {
				return h.listMCP()
			},
			function.WithName(MCPListToolName),
			function.WithDescription("List every MCP server defined in mcp.json along with which agents reference each ID. Header values are masked; use "+MCPUpsertToolName+" without the headers field to keep the stored values."),
		),
		function.NewFunctionTool(
			func(_ context.Context, req mcpUpsertRequest) (map[string]string, error) {
				return h.upsertMCP(req)
			},
			function.WithName(MCPUpsertToolName),
			function.WithDescription("Add or update one named MCP server in host-wide mcp.json and validate atomically without touching gateway.json or agent.json. Omitted fields keep their stored values; omit headers entirely to preserve secrets. Attach IDs to agents via "+GatewayUpdateAgentToolName+" and ask the user to run /reload (or /reload all) to apply changes."),
			function.WithConcurrencySafe(false),
		),
		function.NewFunctionTool(
			func(_ context.Context, req mcpRemoveRequest) (map[string]string, error) {
				return h.removeMCP(req)
			},
			function.WithName(MCPRemoveToolName),
			function.WithDescription("Remove one MCP server from mcp.json (refuses if any agent still references its ID; detach with "+GatewayUpdateAgentToolName+" first). Never touches gateway.json or agent.json."),
			function.WithConcurrencySafe(false),
		),
	}
	if h.imChannels != nil {
		tools = append(tools, function.NewFunctionTool(
			func(_ context.Context, req listIMChannelsRequest) (listIMChannelsResult, error) {
				return h.listIMChannels(agentID, req.AgentID)
			},
			function.WithName(GatewayListIMChannelsToolName),
			function.WithDescription("Read-only: list all configured IM channels (QQ / Telegram / DingTalk) on this host, including platform type, enabled state, redacted account_id, allow_users_count, bound_agent_id, and route_count. Secrets are never returned; modifying IM channels or routes is human-only via /im."),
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
		Agents: make([]hostAgentSummary, 0, len(cfg.Agents)),
		Models: make([]hostModelPresetSummary, 0, len(cfg.Models)),
	}
	for _, id := range sortedAgentIDs(cfg.Agents) {
		ag := cfg.Agents[id]
		res.Agents = append(res.Agents, hostAgentSummary{
			ID:          id,
			Name:        cfg.AgentDisplayName(id),
			ModelPreset: ag.Model,
			MCPs:        slices.Clone(ag.MCPs),
		})
	}
	// 刻意不含 apikey / auth_header / baseurl 值：密钥与含鉴权参数的 URL 只归人管
	for _, p := range sortedModelPresets(cfg.Models, "") {
		res.Models = append(res.Models, hostModelPresetSummary{
			Preset:        p.Preset,
			Model:         p.Model,
			APIType:       p.APIType,
			ContextWindow: p.ContextWindow,
			Vision:        p.Vision,
		})
	}
	return res, nil
}

func (h *hostToolset) addAgent(req addAgentRequest) (addAgentResult, error) {
	id := strings.TrimSpace(req.AgentID)
	if err := api.ValidateAgentID(id); err != nil {
		return addAgentResult{}, err
	}
	preset := strings.TrimSpace(req.ModelPreset)
	if preset == "" {
		return addAgentResult{}, fmt.Errorf("model_preset is required")
	}

	ag := AgentConfig{
		Name:  strings.TrimSpace(req.Name),
		Model: preset,
		MCPs:  slices.Clone(req.MCPs),
	}
	if ag.Name == "" {
		ag.Name = id
	}
	NormalizeAgentConfig(&ag)

	err := h.commitCatalog(func() (*GatewayConfig, error) {
		return h.store.CreateAgent(id, ag, req.Soul, req.Rules, req.Worker)
	}, fmt.Sprintf("agent %q persisted but failed to register", id))
	if err != nil {
		return addAgentResult{}, err
	}
	return addAgentResult{
		Status:      "registered",
		AgentID:     id,
		Name:        ag.Name,
		ModelPreset: ag.Model,
		MCPs:        slices.Clone(ag.MCPs),
		DataDir:     layout.NewHome(h.store.homeDir()).Agent(id).Dir(),
	}, nil
}

func (h *hostToolset) updateAgent(caller string, req updateAgentRequest) (updateAgentResult, error) {
	id, _, err := h.resolveAgentID(caller, req.AgentID)
	if err != nil {
		return updateAgentResult{}, err
	}
	if req.Name == nil && req.ModelPreset == nil && req.MCPs == nil {
		return updateAgentResult{}, fmt.Errorf("at least one of name, model_preset, or mcps must be provided")
	}
	if req.ModelPreset != nil && strings.TrimSpace(*req.ModelPreset) == "" {
		return updateAgentResult{}, fmt.Errorf("model_preset cannot be empty")
	}

	var updatedName, updatedPreset string
	var updatedMCPs []string
	err = h.commitCatalog(func() (*GatewayConfig, error) {
		return h.store.PatchAgent(id, func(ag *AgentConfig) error {
			if req.Name != nil {
				ag.Name = strings.TrimSpace(*req.Name)
			}
			if req.ModelPreset != nil {
				ag.Model = strings.TrimSpace(*req.ModelPreset)
			}
			if req.MCPs != nil {
				ag.MCPs = slices.Clone(*req.MCPs)
			}
			NormalizeAgentConfig(ag)
			updatedName = ag.Name
			if updatedName == "" {
				updatedName = id
			}
			updatedPreset = ag.Model
			updatedMCPs = slices.Clone(ag.MCPs)
			return nil
		})
	}, fmt.Sprintf("agent %q updated on disk but catalog update failed", id))
	if err != nil {
		return updateAgentResult{}, err
	}
	return updateAgentResult{
		Status:      "updated",
		AgentID:     id,
		Name:        updatedName,
		ModelPreset: updatedPreset,
		MCPs:        updatedMCPs,
		Note:        "Agent manifest updated. Ask the user to run /reload (or /reload all) to apply changes to the running instance.",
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
	raw := h.imChannels(id)
	channels := make([]hostIMChannelSummary, 0, len(raw))
	for _, ch := range raw {
		channels = append(channels, hostIMChannelSummary{
			Name:             ch.Name,
			Type:             ch.Type,
			Enabled:          ch.Enabled,
			AccountID:        ch.Account,
			AllowUsersCount:  ch.AllowUsersCount,
			AllowAll:         ch.AllowAll,
			BoundAgentID:     ch.BoundAgent,
			RouteCount:       ch.RouteCount,
			BoundToThisAgent: ch.Current,
		})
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
		return "", nil, fmt.Errorf("agent %q not found; use %s to see available agents", id, GatewayListAgentsToolName)
	}
	return id, cfg, nil
}

func (h *hostToolset) listMCP() (mcpListResult, error) {
	cfg := h.store.Snapshot()
	if cfg == nil {
		return mcpListResult{}, fmt.Errorf("gateway config is not loaded")
	}
	usedBy := make(map[string][]string, len(cfg.MCPs))
	for _, agentID := range sortedAgentIDs(cfg.Agents) {
		for _, mcpID := range cfg.Agents[agentID].MCPs {
			usedBy[mcpID] = append(usedBy[mcpID], agentID)
		}
	}
	res := mcpListResult{Servers: make([]mcpServerSummary, 0, len(cfg.MCPs))}
	for _, id := range slices.Sorted(maps.Keys(cfg.MCPs)) {
		srv := cfg.MCPs[id]
		res.Servers = append(res.Servers, mcpServerSummary{
			ID:          id,
			Type:        string(srv.Type),
			Enabled:     srv.Enabled,
			Endpoint:    srv.Endpoint,
			Command:     srv.Command,
			Args:        slices.Clone(srv.Args),
			Description: srv.Description,
			Timeout:     srv.Timeout,
			Headers:     maskHeaders(srv.Headers),
			UsedBy:      slices.Clone(usedBy[id]),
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

func (h *hostToolset) upsertMCP(req mcpUpsertRequest) (map[string]string, error) {
	id := strings.TrimSpace(req.ID)
	if err := ValidateMCPID(id); err != nil {
		return nil, err
	}
	for k, v := range req.Headers {
		if strings.TrimSpace(v) == maskedSecret {
			return nil, fmt.Errorf("header %q carries the masked placeholder %s; omit the headers field entirely to keep the stored values", k, maskedSecret)
		}
	}

	var savedType config.MCPType
	err := h.commitCatalog(func() (*GatewayConfig, error) {
		return h.store.UpsertMCPServer(id, func(existing *config.MCPServer, exists bool) (config.MCPServer, error) {
			srv := config.MCPServer{Enabled: true}
			if exists && existing != nil {
				srv = existing.Clone()
			}
			rawType := strings.ToLower(strings.TrimSpace(req.Type))
			if rawType == "stdio" {
				rawType = string(config.MCPTypeStdin)
			}
			if !exists && rawType == "" {
				return config.MCPServer{}, fmt.Errorf("type is required when creating MCP server %q (streamable_http, sse, or stdin)", id)
			}
			if rawType != "" {
				nextType := config.MCPType(rawType)
				if nextType != config.MCPTypeStreamableHTTP && nextType != config.MCPTypeSSE && nextType != config.MCPTypeStdin {
					return config.MCPServer{}, fmt.Errorf("type must be %s, %s, or %s, got %q",
						config.MCPTypeStreamableHTTP, config.MCPTypeSSE, config.MCPTypeStdin, req.Type)
				}
				if exists && (srv.Type == config.MCPTypeStdin) != (nextType == config.MCPTypeStdin) {
					if nextType == config.MCPTypeStdin {
						srv.Endpoint = ""
						srv.Headers = nil
					} else {
						srv.Command = ""
						srv.Args = nil
					}
				}
				srv.Type = nextType
			}
			if srv.Type == config.MCPTypeStdin {
				if c := strings.TrimSpace(req.Command); c != "" {
					srv.Command = c
				}
				if req.Args != nil {
					srv.Args = slices.Clone(req.Args)
				}
			} else {
				if e := strings.TrimSpace(req.Endpoint); e != "" {
					srv.Endpoint = e
				}
				// headers 为 nil 表示未提供，保留已存密钥；显式给出则整份替换
				if req.Headers != nil {
					srv.Headers = maps.Clone(req.Headers)
				}
			}
			if req.Enabled != nil {
				srv.Enabled = *req.Enabled
			}
			if req.Description != nil {
				srv.Description = strings.TrimSpace(*req.Description)
			}
			if req.Timeout != nil {
				if *req.Timeout < 0 {
					return config.MCPServer{}, fmt.Errorf("timeout must be >= 0, got %d", *req.Timeout)
				}
				srv.Timeout = *req.Timeout
			}
			savedType = srv.Type
			return srv, nil
		})
	}, "MCP change persisted but failed to register")
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"id":     id,
		"type":   string(savedType),
		"status": "saved",
		"note":   "Saved to " + layout.MCPConfigFile + ". Attach it via " + GatewayUpdateAgentToolName + " if needed, then ask the user to run /reload (or /reload all) to apply.",
	}, nil
}

func (h *hostToolset) removeMCP(req mcpRemoveRequest) (map[string]string, error) {
	id := strings.TrimSpace(req.ID)
	if err := ValidateMCPID(id); err != nil {
		return nil, err
	}

	err := h.commitCatalog(func() (*GatewayConfig, error) {
		return h.store.RemoveMCPServer(id)
	}, "MCP removal persisted but failed to register")
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"id":     id,
		"status": "removed",
		"note":   "Removed from " + layout.MCPConfigFile + ".",
	}, nil
}
