package toolsets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	mcpcfg "trpc.group/trpc-go/trpc-agent-go/tool/mcp"
	"trpc.group/trpc-go/trpc-agent-go/tool/mcpbroker"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

const (
	MCPListServersToolName  = "mcp_list_servers"
	MCPListToolsToolName    = "mcp_list_tools"
	MCPInspectToolsToolName = "mcp_inspect_tools"
	MCPCallToolName         = "mcp_call"
)

// defaultMCPTimeout 单次 MCP 工具调用的默认超时，可在配置中通过 timeout（秒）覆盖。
const defaultMCPTimeout = 2 * time.Minute

func mcpTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultMCPTimeout
	}
	return time.Duration(seconds) * time.Second
}

func normalizedMCPType(cfg config.MCPServer) config.MCPType {
	t := strings.ToLower(strings.TrimSpace(string(cfg.Type)))
	switch t {
	case "stdio", string(config.MCPTypeStdin):
		return config.MCPTypeStdin
	case string(config.MCPTypeSSE):
		return config.MCPTypeSSE
	case string(config.MCPTypeStreamableHTTP):
		return config.MCPTypeStreamableHTTP
	case "":
		if strings.TrimSpace(cfg.Command) != "" && strings.TrimSpace(cfg.Endpoint) == "" {
			return config.MCPTypeStdin
		}
		return config.MCPTypeStreamableHTTP
	default:
		return config.MCPType(t)
	}
}

func namedMCPToConnectionConfig(cfg config.MCPServer) mcpcfg.ConnectionConfig {
	t := normalizedMCPType(cfg)
	timeout := mcpTimeout(cfg.Timeout)
	if t == config.MCPTypeStdin {
		return mcpcfg.ConnectionConfig{
			Transport:   "stdio",
			Command:     cfg.Command,
			Args:        append([]string(nil), cfg.Args...),
			Timeout:     timeout,
			Description: cfg.Description,
		}
	}
	return mcpcfg.ConnectionConfig{
		Transport:   string(t),
		ServerURL:   cfg.Endpoint,
		Headers:     maps.Clone(cfg.Headers),
		Timeout:     timeout,
		Description: cfg.Description,
	}
}

// resolveEnabledMCPs 过滤启用项并按首见顺序去重，返回规范化副本。
func resolveEnabledMCPs(mcps []config.NamedMCP) []config.NamedMCP {
	var out []config.NamedMCP
	seen := make(map[string]bool, len(mcps))
	for _, m := range mcps {
		if !m.Config.Enabled {
			continue
		}
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		c := m.Config.Clone()
		c.Type = normalizedMCPType(c)
		out = append(out, config.NamedMCP{
			ID:     id,
			Config: c,
		})
	}
	return out
}

// EnabledMCPServers 返回按首见顺序去重后的已启用 MCP 服务 ID 列表；无启用项时返回 nil。
func EnabledMCPServers(mcps []config.NamedMCP) []string {
	enabled := resolveEnabledMCPs(mcps)
	if len(enabled) == 0 {
		return nil
	}
	servers := make([]string, len(enabled))
	for i, m := range enabled {
		servers[i] = m.ID
	}
	return servers
}

// MCPBrokerTools 为已启用的 MCP 服务构造按需发现与调用的 broker 工具集；无启用服务时返回 nil。
func MCPBrokerTools(mcps []config.NamedMCP) []tool.Tool {
	enabled := resolveEnabledMCPs(mcps)
	if len(enabled) == 0 {
		return nil
	}
	servers := make(map[string]mcpcfg.ConnectionConfig, len(enabled))
	timeouts := make(map[string]time.Duration, len(enabled))
	for _, m := range enabled {
		conn := namedMCPToConnectionConfig(m.Config)
		servers[m.ID] = conn
		timeouts[m.ID] = conn.Timeout
	}
	broker := mcpbroker.New(
		mcpbroker.WithServers(servers),
		mcpbroker.WithAllowAdHocHTTP(false),
		mcpbroker.WithClientOptionsProvider(func(_ context.Context, req *mcpbroker.ClientOptionsRequest) (*mcpbroker.ClientOptions, error) {
			if req == nil || req.TargetType != mcpbroker.TargetTypeHTTP || strings.EqualFold(req.Transport, string(config.MCPTypeSSE)) {
				return nil, nil
			}
			return &mcpbroker.ClientOptions{
				HTTP: []tmcp.ClientOption{tmcp.WithClientGetSSEEnabled(false)},
			}, nil
		}),
	)
	rawTools := broker.Tools()
	wrapped := make([]tool.Tool, 0, len(rawTools))
	for _, tl := range rawTools {
		ct, ok := tl.(tool.CallableTool)
		if !ok {
			wrapped = append(wrapped, tl)
			continue
		}
		wrapped = append(wrapped, &friendlyBrokerTool{
			inner:    ct,
			timeouts: timeouts,
		})
	}
	return wrapped
}

func matchBrokerServerTimeout(timeouts map[string]time.Duration, jsonArgs []byte) (time.Duration, bool) {
	if len(timeouts) == 0 || len(jsonArgs) == 0 {
		return 0, false
	}
	var payload struct {
		Selector string `json:"selector"`
	}
	if err := json.Unmarshal(jsonArgs, &payload); err != nil {
		return 0, false
	}
	sel := strings.TrimSpace(payload.Selector)
	if sel == "" {
		return 0, false
	}
	if d, ok := timeouts[sel]; ok {
		return d, true
	}
	bestName := ""
	for name := range timeouts {
		if strings.HasPrefix(sel, name+".") && len(name) > len(bestName) {
			bestName = name
		}
	}
	if bestName != "" {
		return timeouts[bestName], true
	}
	return 0, false
}

// friendlyBrokerTool 直接包装 broker 工具以统一改写 HTTP 与 stdio 的超时错误，并转发元数据。
type friendlyBrokerTool struct {
	inner    tool.CallableTool
	timeouts map[string]time.Duration
}

func (t *friendlyBrokerTool) Original() tool.Tool { return t.inner }

func (t *friendlyBrokerTool) Declaration() *tool.Declaration { return t.inner.Declaration() }

func (t *friendlyBrokerTool) ToolMetadata() tool.ToolMetadata { return tool.MetadataOf(t.inner) }

func (t *friendlyBrokerTool) IsConcurrencySafe() bool {
	return tool.MetadataOf(t.inner).ConcurrencySafe
}

func (t *friendlyBrokerTool) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx := ctx
	timeout, hasTimeout := matchBrokerServerTimeout(t.timeouts, jsonArgs)
	if hasTimeout && timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	res, err := t.inner.Call(callCtx, jsonArgs)
	if err == nil {
		return res, nil
	}
	// 仅改写 DeadlineExceeded（含被 trpc-mcp-go %v 打平的超时错误）止住模型盲目重试；
	// ESC 中断产生 context.Canceled，不受影响
	timedOut := errors.Is(err, context.DeadlineExceeded) ||
		(errors.Is(callCtx.Err(), context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.Canceled))
	if timedOut {
		if hasTimeout {
			return res, fmt.Errorf(
				"MCP server call timed out after %s (%w); the operation did not complete. "+
					"Retrying the same call will time out again: use a narrower task, "+
					"or raise the 'timeout' setting for this MCP server",
				timeout, context.DeadlineExceeded)
		}
		return res, fmt.Errorf(
			"MCP server call timed out (%w); the operation did not complete. "+
				"Retrying the same call will time out again: use a narrower task, "+
				"or raise the 'timeout' setting for this MCP server",
			context.DeadlineExceeded)
	}
	return res, err
}
