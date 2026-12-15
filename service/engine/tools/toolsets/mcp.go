package toolsets

import (
	"HyperBot/service/engine/config"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/mcp"
)

// defaultMCPTimeout 单次 MCP 工具调用的默认超时，可在 agent.json 中通过 timeout（秒）覆盖。
const defaultMCPTimeout = 2 * time.Minute

type httpMCPFingerprint struct {
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Type        config.MCPtype    `json:"type"`
	Endpoint    string            `json:"endpoint"`
	Headers     map[string]string `json:"headers,omitempty"`
	Description string            `json:"description"`
	TimeoutNS   int64             `json:"timeout_ns"`
}

type stdinMCPFingerprint struct {
	Kind        string   `json:"kind"`
	Name        string   `json:"name"`
	Command     string   `json:"command"`
	Args        []string `json:"args,omitempty"`
	Description string   `json:"description"`
	TimeoutNS   int64    `json:"timeout_ns"`
}

func marshalMCPFingerprint(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%+v", v)
	}
	return string(b)
}

func mcpTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultMCPTimeout
	}
	return time.Duration(seconds) * time.Second
}

// HttpMCP 创建 HTTP/SSE 类型 MCP 工具集，并包装超时错误提示。
func HttpMCP(cfg config.HttpMCP) tool.ToolSet {
	timeout := mcpTimeout(cfg.Timeout)
	inner := mcp.NewMCPToolSet(
		mcp.ConnectionConfig{
			Transport:   string(cfg.Type),
			ServerURL:   cfg.Endpoint,
			Timeout:     timeout,
			Headers:     cfg.Headers,
			Description: cfg.Description,
		},
		mcp.WithName(cfg.Name), // 决定 {Name}_{toolName} 前缀，多 server 须唯一以防重名冲突
		mcp.WithSessionReconnect(3),
	)
	fp := marshalMCPFingerprint(httpMCPFingerprint{
		Kind:        "http",
		Name:        cfg.Name,
		Type:        cfg.Type,
		Endpoint:    cfg.Endpoint,
		Headers:     cfg.Headers,
		Description: cfg.Description,
		TimeoutNS:   timeout.Nanoseconds(),
	})
	return &friendlyToolSet{inner: inner, timeout: timeout, fingerprint: fp}
}

// StdinMCP 创建 stdio 类型 MCP 工具集，并包装超时错误提示。
func StdinMCP(cfg config.StdinMCP) tool.ToolSet {
	timeout := mcpTimeout(cfg.Timeout)
	inner := mcp.NewMCPToolSet(
		mcp.ConnectionConfig{
			Transport:   "stdio",
			Command:     cfg.Command,
			Args:        cfg.Args,
			Timeout:     timeout,
			Description: cfg.Description,
		},
		mcp.WithName(cfg.Name), // 决定 {Name}_{toolName} 前缀，多 server 须唯一以防重名冲突
		mcp.WithSessionReconnect(3),
	)
	fp := marshalMCPFingerprint(stdinMCPFingerprint{
		Kind:        "stdio",
		Name:        cfg.Name,
		Command:     cfg.Command,
		Args:        cfg.Args,
		Description: cfg.Description,
		TimeoutNS:   timeout.Nanoseconds(),
	})
	return &friendlyToolSet{inner: inner, timeout: timeout, fingerprint: fp}
}

// friendlyToolSet 包装 ToolSet，为其中的可调用工具注入超时错误提示改写。
type friendlyToolSet struct {
	inner       tool.ToolSet
	timeout     time.Duration
	fingerprint string
}

func (t *friendlyToolSet) Tools(ctx context.Context) []tool.Tool {
	var wrapped []tool.Tool
	for _, tl := range t.inner.Tools(ctx) {
		if _, ok := tl.(tool.CallableTool); !ok {
			wrapped = append(wrapped, tl)
			continue
		}
		wrapped = append(wrapped, &friendlyTool{inner: tl, timeout: t.timeout})
	}
	return wrapped
}

func (t *friendlyToolSet) Close() error { return t.inner.Close() }
func (t *friendlyToolSet) Name() string { return t.inner.Name() }

// ConfigFingerprint 返回当前 MCP 实例生效配置的稳定指纹，供热重载判断配置是否变更。
func (t *friendlyToolSet) ConfigFingerprint() string { return t.fingerprint }

// friendlyTool 包装 MCP 工具调用以改写超时错误，并转发 ToolMetadata 保留并发安全等元数据（mcpTool 无流式调用）。
type friendlyTool struct {
	inner   tool.Tool
	timeout time.Duration
}

func (t *friendlyTool) Declaration() *tool.Declaration { return t.inner.Declaration() }

func (t *friendlyTool) ToolMetadata() tool.ToolMetadata { return tool.MetadataOf(t.inner) }

func (t *friendlyTool) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	res, err := t.inner.(tool.CallableTool).Call(ctx, jsonArgs)
	// 仅改写 DeadlineExceeded 止住模型盲目重试；ESC 中断产生 context.Canceled，不受影响
	if errors.Is(err, context.DeadlineExceeded) {
		return res, fmt.Errorf(
			"MCP server call timed out after %s (context deadline exceeded); the operation did not complete. "+
				"Retrying the same call will time out again: use a narrower task, "+
				"or raise the 'timeout' field of this MCP server in agent.json (or via mcp_upsert)",
			t.timeout)
	}
	return res, err
}
