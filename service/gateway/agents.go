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
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/logx"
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
	ag.Model = ag.modelPreset()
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
	modelPreset := ag.modelPreset()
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

// writePersonaSeed 把模型给出的人设/规范/Worker 补充提示词落进新 Agent 的数据目录。
func writePersonaSeed(dataDir, soul, rules, worker string) error {
	if strings.TrimSpace(soul) == "" && strings.TrimSpace(rules) == "" && strings.TrimSpace(worker) == "" {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create agent data directory: %w", err)
	}
	for name, body := range map[string]string{
		PersonaSoulFile:   soul,
		PersonaAgentsFile: rules,
		PersonaWorkerFile: worker,
	} {
		if strings.TrimSpace(body) == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dataDir, name), []byte(strings.TrimSpace(body)+"\n"), 0o600); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// scanAgentsDir 按「约定大于配置」扫描 <configDir>/agents/<agent-id>/agent.json。
// 缺少 agent.json 的普通文件夹静默跳过；格式非法、ID 不合法或模型引用无效的文件夹记录告警并忽略。
func scanAgentsDir(configDir string, models map[string]config.Model) (map[string]AgentConfig, []string) {
	agents := make(map[string]AgentConfig)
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
			continue
		}
		if err := ValidateAgentConfig(name, ag, models); err != nil {
			msg := err.Error()
			warnLogf("scan agents: %s", msg)
			warnings = append(warnings, msg)
			continue
		}
		agents[name] = ag
	}
	return agents, warnings
}

// hasAnyAgentManifest 检查 <configDir>/agents/ 下是否已存在任意 agent.json（含损坏或非法目录名），
// 用于确保自动初始化默认 main Agent 时绝不覆盖用户已有的目录或破损清单。
func hasAnyAgentManifest(configDir string) bool {
	if strings.TrimSpace(configDir) == "" {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(configDir, DefaultAgentsFolder))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(configDir, DefaultAgentsFolder, entry.Name(), DefaultAgentFile)); err == nil || !os.IsNotExist(err) {
			return true
		}
	}
	return false
}

func warnLogf(format string, args ...any) {
	logx.Gateway().Warnf(format, args...)
}

func defaultModelPresetFor(models map[string]config.Model) string {
	if _, ok := models[DefaultModelPreset]; ok {
		return DefaultModelPreset
	}
	if len(models) > 0 {
		return slices.Sorted(maps.Keys(models))[0]
	}
	return DefaultModelPreset
}

func cloneAgentConfig(ag AgentConfig) AgentConfig {
	cp := ag
	cp.HttpMcp = config.CloneHttpMCPs(ag.HttpMcp)
	cp.StdinMcp = config.CloneStdinMCPs(ag.StdinMcp)
	return cp
}

func agentIgnoredNotice(warnings []string) engine.Notice {
	return engine.Notice{
		Kind:   engine.NoticeWarning,
		Code:   api.NoticeCodeAgentIgnored,
		Params: map[string]string{"err": strings.Join(warnings, "; ")},
		SetAt:  time.Now(),
	}
}
