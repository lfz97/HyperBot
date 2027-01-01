package toolsets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	mcpcfg "trpc.group/trpc-go/trpc-agent-go/tool/mcp"
	"trpc.group/trpc-go/trpc-agent-go/tool/mcpbroker"
)

const (
	MCPListServersToolName  = "mcp_list_servers"
	MCPListToolsToolName    = "mcp_list_tools"
	MCPInspectToolsToolName = "mcp_inspect_tools"
	MCPCallToolName         = "mcp_call"
)

// defaultMCPTimeout 单次 MCP 工具调用的默认超时，可在配置中通过 timeout（秒）覆盖。
const defaultMCPTimeout = 2 * time.Minute

// NamedMCP 将宿主 gateway/gateway.db 中的稳定服务 ID 与其统一配置绑定传给 ToolPool。
type NamedMCP struct {
	ID     string
	Config config.MCPServer
}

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

func effectiveMCPTimeoutSeconds(seconds int) int {
	return int(mcpTimeout(seconds) / time.Second)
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

func mcpFingerprint(id string, cfg config.MCPServer) string {
	type headerKV struct {
		Key   string `json:"k"`
		Value string `json:"v"`
	}
	t := normalizedMCPType(cfg)
	payload := struct {
		ID          string         `json:"id"`
		Type        config.MCPType `json:"type"`
		Endpoint    string         `json:"endpoint,omitempty"`
		Headers     []headerKV     `json:"headers,omitempty"`
		Command     string         `json:"command,omitempty"`
		Args        []string       `json:"args,omitempty"`
		Description string         `json:"description,omitempty"`
		Timeout     int            `json:"timeout"`
	}{
		ID:          id,
		Type:        t,
		Description: cfg.Description,
		Timeout:     effectiveMCPTimeoutSeconds(cfg.Timeout),
	}
	if t == config.MCPTypeStdin {
		payload.Command = cfg.Command
		if len(cfg.Args) > 0 {
			payload.Args = cfg.Args
		}
	} else {
		payload.Endpoint = cfg.Endpoint
		if len(cfg.Headers) > 0 {
			hs := make([]headerKV, 0, len(cfg.Headers))
			for k, v := range cfg.Headers {
				hs = append(hs, headerKV{
					Key:   strings.ToLower(strings.TrimSpace(k)),
					Value: v,
				})
			}
			sort.Slice(hs, func(i, j int) bool {
				if hs[i].Key != hs[j].Key {
					return hs[i].Key < hs[j].Key
				}
				return hs[i].Value < hs[j].Value
			})
			payload.Headers = hs
		}
	}
	b, _ := json.Marshal(payload)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// resolveEnabledMCPs 过滤启用项、按首见顺序去重并计算组合配置指纹。
func resolveEnabledMCPs(mcps []NamedMCP) ([]NamedMCP, string) {
	var out []NamedMCP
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
		out = append(out, NamedMCP{
			ID:     id,
			Config: c,
		})
	}
	if len(out) == 0 {
		return nil, ""
	}
	h := sha256.New()
	for _, m := range out {
		_, _ = h.Write([]byte(mcpFingerprint(m.ID, m.Config)))
		_, _ = h.Write([]byte{'\n'})
	}
	return out, hex.EncodeToString(h.Sum(nil))
}

// MCPBrokerTools 为已启用的 MCP 服务构造按需发现与调用的 broker 工具集；无启用服务时返回 nil。
func MCPBrokerTools(mcps []NamedMCP) []tool.Tool {
	enabled, _ := resolveEnabledMCPs(mcps)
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

func (t *friendlyBrokerTool) Declaration() *tool.Declaration { return t.inner.Declaration() }

func (t *friendlyBrokerTool) ToolMetadata() tool.ToolMetadata { return tool.MetadataOf(t.inner) }

func (t *friendlyBrokerTool) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	res, err := t.inner.Call(ctx, jsonArgs)
	// 仅改写 DeadlineExceeded 止住模型盲目重试；ESC 中断产生 context.Canceled，不受影响
	if errors.Is(err, context.DeadlineExceeded) {
		if timeout, ok := matchBrokerServerTimeout(t.timeouts, jsonArgs); ok {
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
