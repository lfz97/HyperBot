package gateway

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"HyperBot/service/engine/config"
	"HyperBot/service/fsutil"
)

// mcpIDPattern 约束 mcp.json 中服务 ID 的格式：字母或数字开头，仅含字母/数字/下划线/短横，最长 64。
var mcpIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// MCPFileConfig 描述宿主级 <ConfigDir>/mcp.json 的文件结构。
type MCPFileConfig struct {
	Servers map[string]config.MCPServer `json:"servers"`
}

// ValidateMCPID 校验 mcp.json 中 MCP 服务 ID 的合法性（不自动 trim，防止 map 键含首尾空白）。
func ValidateMCPID(id string) error {
	if id == "" {
		return fmt.Errorf("mcp server id is required")
	}
	if !mcpIDPattern.MatchString(id) {
		return fmt.Errorf("invalid mcp server id %q (must match %s)", id, mcpIDPattern.String())
	}
	return nil
}

func mcpConfigPath(configDir string) string {
	return filepath.Join(configDir, DefaultMCPFile)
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
		if strings.TrimSpace(s.Endpoint) == "" {
			return fmt.Errorf("mcp %q: endpoint is required for type %q", id, s.Type)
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

func loadMCPFile(configDir string) (map[string]config.MCPServer, error) {
	if strings.TrimSpace(configDir) == "" {
		return map[string]config.MCPServer{}, nil
	}
	path := mcpConfigPath(configDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]config.MCPServer{}, nil
		}
		return nil, fmt.Errorf("failed to read %s: %w", DefaultMCPFile, err)
	}
	var file MCPFileConfig
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", DefaultMCPFile, err)
	}
	out := make(map[string]config.MCPServer, len(file.Servers))
	for _, id := range slices.Sorted(maps.Keys(file.Servers)) {
		srv := file.Servers[id].Clone()
		NormalizeMCPServer(&srv)
		if err := ValidateMCPServer(id, srv); err != nil {
			return nil, fmt.Errorf("invalid %s: %w", DefaultMCPFile, err)
		}
		out[id] = srv
	}
	return out, nil
}

func writeMCPFileAtomic(configDir string, servers map[string]config.MCPServer) error {
	out := make(map[string]config.MCPServer, len(servers))
	for id, srv := range servers {
		cp := srv.Clone()
		NormalizeMCPServer(&cp)
		out[id] = cp
	}
	if err := validateMCPServers(out); err != nil {
		return err
	}
	data, err := json.MarshalIndent(MCPFileConfig{Servers: out}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", DefaultMCPFile, err)
	}
	data = append(data, '\n')
	return fsutil.WriteFileAtomic(mcpConfigPath(configDir), data, 0o600)
}
