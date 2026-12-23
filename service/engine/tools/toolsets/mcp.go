package toolsets

import (
	"HyperBot/service/engine/config"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/mcp"
)

// defaultMCPTimeout 单次 MCP 工具调用的默认超时，可在配置中通过 timeout（秒）覆盖。
const defaultMCPTimeout = 2 * time.Minute

func mcpTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultMCPTimeout
	}
	return time.Duration(seconds) * time.Second
}

func wrapMCP(name string, conn mcp.ConnectionConfig, timeoutSec int) tool.ToolSet {
	timeout := mcpTimeout(timeoutSec)
	conn.Timeout = timeout
	inner := mcp.NewMCPToolSet(
		conn,
		mcp.WithName(name), // 决定 {Name}_{toolName} 前缀，多 server 须唯一以防重名冲突
		mcp.WithSessionReconnect(3),
	)
	return &friendlyToolSet{inner: inner, timeout: timeout}
}

// HttpMCP 创建 HTTP/SSE 类型 MCP 工具集，并包装超时错误提示。
func HttpMCP(cfg config.HttpMCP) tool.ToolSet {
	return wrapMCP(cfg.Name, mcp.ConnectionConfig{
		Transport:   string(cfg.Type),
		ServerURL:   cfg.Endpoint,
		Headers:     cfg.Headers,
		Description: cfg.Description,
	}, cfg.Timeout)
}

// StdinMCP 创建 stdio 类型 MCP 工具集，并包装超时错误提示。
func StdinMCP(cfg config.StdinMCP) tool.ToolSet {
	return wrapMCP(cfg.Name, mcp.ConnectionConfig{
		Transport:   "stdio",
		Command:     cfg.Command,
		Args:        cfg.Args,
		Description: cfg.Description,
	}, cfg.Timeout)
}

type resolvedMCP struct {
	name        string
	fingerprint string
	build       func() tool.ToolSet
}

func effectiveMCPTimeoutSeconds(seconds int) int {
	return int(mcpTimeout(seconds) / time.Second)
}

func httpMCPFingerprint(cfg config.HttpMCP) string {
	headers := cfg.Headers
	if len(headers) == 0 {
		headers = nil
	}
	payload := struct {
		Kind        string            `json:"kind"`
		Name        string            `json:"name"`
		Type        config.MCPtype    `json:"type"`
		Endpoint    string            `json:"endpoint"`
		Headers     map[string]string `json:"headers,omitempty"`
		Description string            `json:"description,omitempty"`
		Timeout     int               `json:"timeout"`
	}{
		Kind:        "http",
		Name:        cfg.Name,
		Type:        cfg.Type,
		Endpoint:    cfg.Endpoint,
		Headers:     headers,
		Description: cfg.Description,
		Timeout:     effectiveMCPTimeoutSeconds(cfg.Timeout),
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func stdinMCPFingerprint(cfg config.StdinMCP) string {
	args := cfg.Args
	if len(args) == 0 {
		args = nil
	}
	payload := struct {
		Kind        string   `json:"kind"`
		Name        string   `json:"name"`
		Command     string   `json:"command"`
		Args        []string `json:"args,omitempty"`
		Description string   `json:"description,omitempty"`
		Timeout     int      `json:"timeout"`
	}{
		Kind:        "stdin",
		Name:        cfg.Name,
		Command:     cfg.Command,
		Args:        args,
		Description: cfg.Description,
		Timeout:     effectiveMCPTimeoutSeconds(cfg.Timeout),
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

// resolveEnabledMCPs 过滤启用项、补全默认 server 名并计算规范化配置指纹。
func resolveEnabledMCPs(
	httpMCPs []config.HttpMCP,
	stdinMCPs []config.StdinMCP,
	newHTTP func(config.HttpMCP) tool.ToolSet,
	newStdin func(config.StdinMCP) tool.ToolSet,
) []resolvedMCP {
	var out []resolvedMCP
	idx := 0
	for _, cfg := range httpMCPs {
		if !cfg.Enabled {
			continue
		}
		if strings.TrimSpace(cfg.Name) == "" { // 缺省名称按序号补全，避免工具前缀冲突
			cfg.Name = fmt.Sprintf("mcp_%d", idx)
		}
		idx++
		c := cfg
		out = append(out, resolvedMCP{
			name:        c.Name,
			fingerprint: httpMCPFingerprint(c),
			build: func() tool.ToolSet {
				return newHTTP(c)
			},
		})
	}
	for _, cfg := range stdinMCPs {
		if !cfg.Enabled {
			continue
		}
		if strings.TrimSpace(cfg.Name) == "" {
			cfg.Name = fmt.Sprintf("mcp_%d", idx)
		}
		idx++
		c := cfg
		out = append(out, resolvedMCP{
			name:        c.Name,
			fingerprint: stdinMCPFingerprint(c),
			build: func() tool.ToolSet {
				return newStdin(c)
			},
		})
	}
	return out
}

// BuildMCPToolSets 为独立 Engine（未注入外部 ToolPool 时）按启用配置创建 MCP 工具集列表。
func BuildMCPToolSets(httpMCPs []config.HttpMCP, stdinMCPs []config.StdinMCP) []tool.ToolSet {
	resolved := resolveEnabledMCPs(httpMCPs, stdinMCPs, HttpMCP, StdinMCP)
	out := make([]tool.ToolSet, 0, len(resolved))
	for _, r := range resolved {
		out = append(out, r.build())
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
