package toolsets

import (
	"HyperBot/service/engine/config"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/mcp"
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

func wrapMCP(name string, conn mcp.ConnectionConfig, timeoutSec int) tool.ToolSet {
	timeout := mcpTimeout(timeoutSec)
	conn.Timeout = timeout
	inner := mcp.NewMCPToolSet(
		conn,
		mcp.WithName(name), // 决定 {id}_{toolName} 前缀，多 server 须唯一以防重名冲突
		mcp.WithSessionReconnect(3),
	)
	return &friendlyToolSet{inner: inner, timeout: timeout}
}

// MCP 按统一 MCPServer 配置创建单个 MCP 工具集（支持 sse / streamable_http / stdin），并包装超时错误提示。
func MCP(id string, cfg config.MCPServer) tool.ToolSet {
	t := normalizedMCPType(cfg)
	if t == config.MCPTypeStdin {
		return wrapMCP(id, mcp.ConnectionConfig{
			Transport:   "stdio",
			Command:     cfg.Command,
			Args:        cfg.Args,
			Description: cfg.Description,
		}, cfg.Timeout)
	}
	return wrapMCP(id, mcp.ConnectionConfig{
		Transport:   string(t),
		ServerURL:   cfg.Endpoint,
		Headers:     cfg.Headers,
		Description: cfg.Description,
	}, cfg.Timeout)
}

type resolvedMCP struct {
	id          string
	fingerprint string
	build       func() tool.ToolSet
}

func effectiveMCPTimeoutSeconds(seconds int) int {
	return int(mcpTimeout(seconds) / time.Second)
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

// resolveEnabledMCPs 过滤启用项、去重并计算规范化配置指纹。
func resolveEnabledMCPs(
	mcps []NamedMCP,
	newMCP func(id string, cfg config.MCPServer) tool.ToolSet,
) []resolvedMCP {
	var out []resolvedMCP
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
		out = append(out, resolvedMCP{
			id:          id,
			fingerprint: mcpFingerprint(id, c),
			build: func() tool.ToolSet {
				return newMCP(id, c)
			},
		})
	}
	return out
}

// friendlyToolSet 包装 ToolSet，为其中的可调用工具注入超时错误提示改写。
type friendlyToolSet struct {
	inner   tool.ToolSet
	timeout time.Duration
}

func (t *friendlyToolSet) Tools(ctx context.Context) []tool.Tool {
	var wrapped []tool.Tool
	for _, tl := range t.inner.Tools(ctx) {
		ct, ok := tl.(tool.CallableTool)
		if !ok {
			wrapped = append(wrapped, tl)
			continue
		}
		wrapped = append(wrapped, &friendlyTool{inner: ct, timeout: t.timeout})
	}
	return wrapped
}

func (t *friendlyToolSet) Close() error { return t.inner.Close() }
func (t *friendlyToolSet) Name() string { return t.inner.Name() }

func (t *friendlyToolSet) Description() string {
	if d, ok := t.inner.(interface{ Description() string }); ok {
		return d.Description()
	}
	return ""
}

// friendlyTool 包装 MCP 工具调用以改写超时错误，并转发 ToolMetadata 保留并发安全等元数据（mcpTool 无流式调用）。
type friendlyTool struct {
	inner   tool.CallableTool
	timeout time.Duration
}

func (t *friendlyTool) Declaration() *tool.Declaration { return t.inner.Declaration() }

func (t *friendlyTool) ToolMetadata() tool.ToolMetadata { return tool.MetadataOf(t.inner) }

func (t *friendlyTool) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	res, err := t.inner.Call(ctx, jsonArgs)
	// 仅改写 DeadlineExceeded 止住模型盲目重试；ESC 中断产生 context.Canceled，不受影响
	if errors.Is(err, context.DeadlineExceeded) {
		return res, fmt.Errorf(
			"MCP server call timed out after %s (context deadline exceeded); the operation did not complete. "+
				"Retrying the same call will time out again: use a narrower task, "+
				"or raise the 'timeout' setting for this MCP server",
			t.timeout)
	}
	return res, err
}
