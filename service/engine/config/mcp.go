package config

type MCPtype string

const (
	SSE             MCPtype = "sse"
	Streamable_HTTP MCPtype = "streamable_http"
)

type HttpMCP struct {
	Enabled     bool              `json:"enabled"`
	Name        string            `json:"name"` // 决定工具前缀 {Name}_{toolName}，多 server 间须唯一
	Type        MCPtype           `json:"type"`
	Endpoint    string            `json:"endpoint"`
	Headers     map[string]string `json:"headers,omitempty"`
	Description string            `json:"description,omitempty"`
	// Timeout 单次工具调用超时（秒），<=0 时使用默认值 defaultMCPTimeout。
	Timeout int `json:"timeout,omitempty"`
}

type StdinMCP struct {
	Enabled     bool     `json:"enabled"`
	Name        string   `json:"name"` // 决定工具前缀 {Name}_{toolName}，多 server 间须唯一
	Command     string   `json:"command"`
	Args        []string `json:"args,omitempty"`
	Description string   `json:"description,omitempty"`
	// Timeout 同 HttpMCP.Timeout
	Timeout int `json:"timeout,omitempty"`
}
