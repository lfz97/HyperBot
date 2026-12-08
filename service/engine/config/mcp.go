package config

type MCPtype string

const (
	SSE             MCPtype = "sse"
	Streamable_HTTP MCPtype = "streamable_http"
)

type HttpMCP struct {
	Enabled     bool
	Name        string // 决定工具前缀 {Name}_{toolName}，多 server 间须唯一
	Type        MCPtype
	Endpoint    string
	Headers     map[string]string
	Description string
	// Timeout 单次工具调用超时（秒），<=0 时使用默认值 defaultMCPTimeout。
	Timeout int
}

type StdinMCP struct {
	Enabled     bool
	Name        string // 决定工具前缀 {Name}_{toolName}，多 server 间须唯一
	Command     string
	Args        []string
	Description string
	// Timeout 同 HttpMCP.Timeout
	Timeout int
}
