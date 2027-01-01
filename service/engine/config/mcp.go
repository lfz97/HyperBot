package config

import (
	"maps"
	"slices"
)

// MCPType 区分 MCP 服务的传输协议类型。
type MCPType string

const (
	MCPTypeSSE            MCPType = "sse"
	MCPTypeStreamableHTTP MCPType = "streamable_http"
	MCPTypeStdin          MCPType = "stdin"
)

// MCPServer 描述宿主 gateway/gateway.db 中单个具名 MCP 服务的统一配置。
type MCPServer struct {
	Enabled     bool              `json:"enabled"`
	Type        MCPType           `json:"type"`
	Endpoint    string            `json:"endpoint,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Description string            `json:"description,omitempty"`
	// Timeout 单次工具调用超时（秒），<=0 时使用默认值 defaultMCPTimeout。
	Timeout int `json:"timeout,omitempty"`
}

// Clone 返回 MCPServer 的深拷贝（保留 Headers 与 Args 的 nil/空语义）。
func (s MCPServer) Clone() MCPServer {
	cp := s
	cp.Headers = maps.Clone(s.Headers)
	cp.Args = slices.Clone(s.Args)
	return cp
}

// CloneMCPServers 返回 MCPServer 映射的深拷贝（保留 nil 与空映射语义）。
func CloneMCPServers(in map[string]MCPServer) map[string]MCPServer {
	if in == nil {
		return nil
	}
	out := make(map[string]MCPServer, len(in))
	for id, srv := range in {
		out[id] = srv.Clone()
	}
	return out
}

// NamedMCP 将宿主 gateway/gateway.db 中的稳定服务 ID 与其统一配置绑定。
type NamedMCP struct {
	ID     string
	Config MCPServer
}

// Clone 返回 NamedMCP 的深拷贝。
func (m NamedMCP) Clone() NamedMCP {
	return NamedMCP{
		ID:     m.ID,
		Config: m.Config.Clone(),
	}
}

// CloneNamedMCPs 返回 NamedMCP 切片的深拷贝（保留 nil 与空切片语义）。
func CloneNamedMCPs(in []NamedMCP) []NamedMCP {
	if in == nil {
		return nil
	}
	out := make([]NamedMCP, len(in))
	for i, m := range in {
		out[i] = m.Clone()
	}
	return out
}
