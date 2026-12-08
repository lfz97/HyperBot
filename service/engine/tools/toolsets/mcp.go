package toolsets

import (
	"HyperBot/service/engine/config"
	"context"
	"errors"
	"fmt"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/mcp"
)

// defaultMCPTimeout 单次 MCP 工具调用的默认超时，可在 yaml 中通过 timeout（秒）覆盖。
const defaultMCPTimeout = 2 * time.Minute

func mcpTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultMCPTimeout
	}
	return time.Duration(seconds) * time.Second
}

// HttpMCP 创建 HTTP/SSE 类型 MCP 工具集，并包装超时错误提示。
func HttpMCP(config config.HttpMCP) tool.ToolSet {
	timeout := mcpTimeout(config.Timeout)
	inner := mcp.NewMCPToolSet(
		mcp.ConnectionConfig{
			Transport:   string(config.Type),
			ServerURL:   config.Endpoint,
			Timeout:     timeout,
			Headers:     config.Headers,
			Description: config.Description,
		},
		mcp.WithName(config.Name), // 决定 {Name}_{toolName} 前缀，多 server 须唯一以防重名冲突
		mcp.WithSessionReconnect(3),
	)
	return &friendlyToolSet{inner: inner, timeout: timeout}
}

// StdinMCP 创建 stdio 类型 MCP 工具集，并包装超时错误提示。
func StdinMCP(config config.StdinMCP) tool.ToolSet {
	timeout := mcpTimeout(config.Timeout)
	inner := mcp.NewMCPToolSet(
		mcp.ConnectionConfig{
			Transport:   "stdio",
			Command:     config.Command,
			Args:        config.Args,
			Timeout:     timeout,
			Description: config.Description,
		},
		mcp.WithName(config.Name), // 决定 {Name}_{toolName} 前缀，多 server 须唯一以防重名冲突
		mcp.WithSessionReconnect(3),
	)
	return &friendlyToolSet{inner: inner, timeout: timeout}
}

// friendlyToolSet 包装 ToolSet，为其中的可调用工具注入超时错误提示改写。
type friendlyToolSet struct {
	inner   tool.ToolSet
	timeout time.Duration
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
				"or raise the 'timeout' field of this MCP server in hyperbot.yaml",
			t.timeout)
	}
	return res, err
}
