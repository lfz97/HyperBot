package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"HyperBot/service/engine"
	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

// agentIDPattern 约束目录式 Agent 的主键：小写字母开头，仅字母/数字/下划线/短横，最长 32。
// 这条校验同时是路径护栏——agentID 会直接作为 agents/<id> 目录名，必须排除分隔符与 ".."。
var agentIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

func agentDir(configDir, agentID string) string {
	return filepath.Join(configDir, DefaultAgentsFolder, agentID)
}

func agentManifestPath(configDir, agentID string) string {
	return filepath.Join(agentDir(configDir, agentID), DefaultAgentFile)
}

// NormalizeAgentConfig 规范化单个 Agent 的目录清单字段，并补齐默认模型预设与 MCP 类型默认值。
func NormalizeAgentConfig(ag *AgentConfig) {
	if ag == nil {
		return
	}
	ag.Name = strings.TrimSpace(ag.Name)
	ag.Model = strings.TrimSpace(ag.Model)
	if ag.Model == "" {
		ag.Model = DefaultModelPreset
	}
	for i := range ag.HttpMcp {
		ag.HttpMcp[i].Name = strings.TrimSpace(ag.HttpMcp[i].Name)
		ag.HttpMcp[i].Endpoint = strings.TrimSpace(ag.HttpMcp[i].Endpoint)
		ag.HttpMcp[i].Description = strings.TrimSpace(ag.HttpMcp[i].Description)
		t := strings.ToLower(strings.TrimSpace(string(ag.HttpMcp[i].Type)))
		if t == "" {
			t = string(config.Streamable_HTTP)
		}
		ag.HttpMcp[i].Type = config.MCPtype(t)
	}
	for i := range ag.StdinMcp {
		ag.StdinMcp[i].Name = strings.TrimSpace(ag.StdinMcp[i].Name)
		ag.StdinMcp[i].Command = strings.TrimSpace(ag.StdinMcp[i].Command)
		ag.StdinMcp[i].Description = strings.TrimSpace(ag.StdinMcp[i].Description)
	}
}

// ValidateAgentConfig 校验单个目录式 Agent 的 ID、模型预设引用与 MCP 定义。
func ValidateAgentConfig(agentID string, ag AgentConfig, models map[string]config.Model) error {
	if !agentIDPattern.MatchString(agentID) {
		return fmt.Errorf("agent %q: invalid agent id (must match %s)", agentID, agentIDPattern.String())
	}
	modelPreset := strings.TrimSpace(ag.Model)
	if modelPreset == "" {
		modelPreset = DefaultModelPreset
	}
	preset, ok := models[modelPreset]
	if !ok {
		return fmt.Errorf("agent %q: unknown model preset %q", agentID, modelPreset)
	}
	if err := ValidateModel(preset); err != nil {
		return fmt.Errorf("agent %q: %w", agentID, err)
	}
	return validateAgentMCP(agentID, ag)
}

func validateAgentMCP(agentID string, ag AgentConfig) error {
	seen := make(map[string]string, len(ag.HttpMcp)+len(ag.StdinMcp))
	for _, h := range ag.HttpMcp {
		name := strings.TrimSpace(h.Name)
		if name == "" {
			return fmt.Errorf("agent %q: http_mcp server name is required", agentID)
		}
		if prev, dup := seen[name]; dup {
			return fmt.Errorf("agent %q: duplicate MCP server name %q (already used as %s)", agentID, name, prev)
		}
		seen[name] = "http"
		if strings.TrimSpace(h.Endpoint) == "" {
			return fmt.Errorf("agent %q: http_mcp[%q]: endpoint is required", agentID, name)
		}
		if h.Type != "" && h.Type != config.SSE && h.Type != config.Streamable_HTTP {
			return fmt.Errorf("agent %q: http_mcp[%q]: unsupported type %q", agentID, name, h.Type)
		}
	}
	for _, s := range ag.StdinMcp {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			return fmt.Errorf("agent %q: stdin_mcp server name is required", agentID)
		}
		if prev, dup := seen[name]; dup {
			return fmt.Errorf("agent %q: duplicate MCP server name %q (already used as %s)", agentID, name, prev)
		}
		seen[name] = "stdin"
		if strings.TrimSpace(s.Command) == "" {
			return fmt.Errorf("agent %q: stdin_mcp[%q]: command is required", agentID, name)
		}
	}
	return nil
}

func loadAgentManifest(path string) (AgentConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return AgentConfig{}, err
	}
	var ag AgentConfig
	if err := json.Unmarshal(data, &ag); err != nil {
		return AgentConfig{}, fmt.Errorf("parse %s: %w", DefaultAgentFile, err)
	}
	NormalizeAgentConfig(&ag)
	return ag, nil
}

func writeAgentManifestAtomic(configDir, agentID string, ag AgentConfig) error {
	cp := cloneAgentConfig(ag)
	NormalizeAgentConfig(&cp)
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", DefaultAgentFile, err)
	}
	data = append(data, '\n')
	dir := agentDir(configDir, agentID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create agent directory: %w", err)
	}
	return writeFileAtomic(agentManifestPath(configDir, agentID), data, 0o600)
}

// scanAgentsDir 按「约定大于配置」扫描 <configDir>/agents/<agent-id>/agent.json。
// 缺少 agent.json 的普通文件夹静默跳过；格式非法、ID 不合法或模型引用无效的文件夹记录告警并忽略；
// 若已运行中的 Agent 在新磁盘版本损坏（且旧配置在当前模型池下仍有效），热重载阶段保留旧配置避免强杀正在对话的实例。
func scanAgentsDir(configDir string, models map[string]config.Model, prev map[string]AgentConfig) (map[string]AgentConfig, []string) {
	agents := make(map[string]AgentConfig)
	if strings.TrimSpace(configDir) == "" {
		return agents, nil
	}
	agentsRoot := filepath.Join(configDir, DefaultAgentsFolder)
	entries, err := os.ReadDir(agentsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return agents, nil
		}
		msg := fmt.Sprintf("read %s: %v", DefaultAgentsFolder, err)
		warnLogf("scan agents: %s", msg)
		return agents, []string{msg}
	}

	var warnings []string
	keepPrev := func(id string) {
		if prev == nil {
			return
		}
		if old, ok := prev[id]; ok && ValidateAgentConfig(id, old, models) == nil {
			agents[id] = cloneAgentConfig(old)
		}
	}

	for _, entry := range entries {
		name := entry.Name()
		info, err := os.Stat(filepath.Join(agentsRoot, name))
		if err != nil || !info.IsDir() {
			continue
		}
		manifestPath := filepath.Join(agentsRoot, name, DefaultAgentFile)
		if _, err := os.Stat(manifestPath); err != nil {
			if os.IsNotExist(err) {
				// 没有 agent.json 的子目录静默跳过，对齐 skills/ 目录约定
				continue
			}
			msg := fmt.Sprintf("%s: stat %s: %v", name, DefaultAgentFile, err)
			warnLogf("scan agents: %s", msg)
			warnings = append(warnings, msg)
			keepPrev(name)
			continue
		}
		if !agentIDPattern.MatchString(name) {
			msg := fmt.Sprintf("%s: invalid agent id (must match %s)", name, agentIDPattern.String())
			warnLogf("scan agents: %s", msg)
			warnings = append(warnings, msg)
			continue
		}
		ag, err := loadAgentManifest(manifestPath)
		if err != nil {
			msg := fmt.Sprintf("%s: %v", name, err)
			warnLogf("scan agents: %s", msg)
			warnings = append(warnings, msg)
			keepPrev(name)
			continue
		}
		if err := ValidateAgentConfig(name, ag, models); err != nil {
			msg := err.Error()
			warnLogf("scan agents: %s", msg)
			warnings = append(warnings, msg)
			keepPrev(name)
			continue
		}
		agents[name] = ag
	}
	return agents, warnings
}

func warnLogf(format string, args ...any) {
	if log.Default != nil {
		log.Default.Warnf(format, args...)
	}
}

func resolveDefaultAgentID(configured string, agents map[string]AgentConfig) string {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		if _, ok := agents[configured]; ok {
			return configured
		}
	}
	if _, ok := agents[DefaultAgentID]; ok {
		return DefaultAgentID
	}
	if ids := sortedAgentIDs(agents); len(ids) > 0 {
		return ids[0]
	}
	return ""
}

func defaultModelPresetFor(models map[string]config.Model) string {
	if _, ok := models[DefaultModelPreset]; ok {
		return DefaultModelPreset
	}
	if len(models) > 0 {
		names := make([]string, 0, len(models))
		for k := range models {
			names = append(names, k)
		}
		sort.Strings(names)
		return names[0]
	}
	return DefaultModelPreset
}

func cloneAgentConfig(ag AgentConfig) AgentConfig {
	cp := ag
	cp.HttpMcp = cloneHttpMCPs(ag.HttpMcp)
	cp.StdinMcp = cloneStdinMCPs(ag.StdinMcp)
	return cp
}

func agentIgnoredNotice(warnings []string) engine.Notice {
	return engine.Notice{
		Kind:   engine.NoticeWarning,
		Code:   "agent_ignored",
		Params: map[string]string{"err": strings.Join(warnings, "; ")},
		SetAt:  time.Now(),
	}
}
