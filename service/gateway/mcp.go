package gateway

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"HyperBot/service/engine/config"
)

// mcpIDPattern 约束 mcp_servers 中服务 ID 的格式：字母或数字开头，仅含字母/数字/下划线/短横，最长 64。
var mcpIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ValidateMCPID 校验 MCP 服务 ID 的合法性（不自动 trim，防止主键含首尾空白）。
func ValidateMCPID(id string) error {
	if id == "" {
		return fmt.Errorf("mcp server id is required")
	}
	if !mcpIDPattern.MatchString(id) {
		return fmt.Errorf("invalid mcp server id %q (must match %s)", id, mcpIDPattern.String())
	}
	return nil
}

// NormalizeMCPServer 规范化单个 MCP 服务条目（去空白、统一 type 别名并补全默认值）。
func NormalizeMCPServer(s *config.MCPServer) {
	if s == nil {
		return
	}
	s.Endpoint = strings.TrimSpace(s.Endpoint)
	s.Command = strings.TrimSpace(s.Command)
	s.Description = strings.TrimSpace(s.Description)
	t := strings.ToLower(strings.TrimSpace(string(s.Type)))
	switch t {
	case "stdio":
		t = string(config.MCPTypeStdin)
	case "":
		if s.Command != "" && s.Endpoint == "" {
			t = string(config.MCPTypeStdin)
		} else {
			t = string(config.MCPTypeStreamableHTTP)
		}
	}
	s.Type = config.MCPType(t)
}

// ValidateMCPServer 校验单个 MCP 服务的 ID、类型、必填连接参数与超时下界。
func ValidateMCPServer(id string, s config.MCPServer) error {
	if err := ValidateMCPID(id); err != nil {
		return err
	}
	if s.Timeout < 0 {
		return fmt.Errorf("mcp %q: timeout must be >= 0, got %d", id, s.Timeout)
	}
	switch s.Type {
	case config.MCPTypeStreamableHTTP, config.MCPTypeSSE:
		endpoint := strings.TrimSpace(s.Endpoint)
		if endpoint == "" {
			return fmt.Errorf("mcp %q: endpoint is required for type %q", id, s.Type)
		}
		u, err := url.Parse(endpoint)
		if err != nil || u.Opaque != "" || strings.TrimSpace(u.Hostname()) == "" {
			return fmt.Errorf("mcp %q: invalid endpoint URL %q for type %q", id, s.Endpoint, s.Type)
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("mcp %q: endpoint URL %q must use http or https scheme for type %q", id, s.Endpoint, s.Type)
		}
	case config.MCPTypeStdin:
		if strings.TrimSpace(s.Command) == "" {
			return fmt.Errorf("mcp %q: command is required for type %q", id, s.Type)
		}
	default:
		return fmt.Errorf("mcp %q: unsupported type %q (must be %s, %s, or %s)",
			id, s.Type, config.MCPTypeStreamableHTTP, config.MCPTypeSSE, config.MCPTypeStdin)
	}
	return nil
}

func validateMCPServers(servers map[string]config.MCPServer) error {
	for _, id := range slices.Sorted(maps.Keys(servers)) {
		if err := ValidateMCPServer(id, servers[id]); err != nil {
			return err
		}
	}
	return nil
}
