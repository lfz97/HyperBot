package gateway

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/fsutil"
	"HyperBot/service/layout"
	"HyperBot/service/logx"
)

// NormalizeAgentConfig 规范化单个 Agent 的目录清单字段，去重 MCP ID 引用并补齐默认模型预设。
func NormalizeAgentConfig(ag *AgentConfig) {
	if ag == nil {
		return
	}
	ag.Name = strings.TrimSpace(ag.Name)
	ag.Model = ag.modelPreset()
	if len(ag.MCPs) == 0 {
		ag.MCPs = nil
		return
	}
	seen := make(map[string]bool, len(ag.MCPs))
	out := make([]string, 0, len(ag.MCPs))
	for _, raw := range ag.MCPs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		ag.MCPs = nil
		return
	}
	ag.MCPs = out
}

// ValidateAgentConfig 校验单个目录式 Agent 的 ID、模型预设引用与 mcp.json 服务引用。
func ValidateAgentConfig(agentID string, ag AgentConfig, models map[string]config.Model, mcps map[string]config.MCPServer) error {
	if err := api.ValidateAgentID(agentID); err != nil {
		return fmt.Errorf("agent %q: %w", agentID, err)
	}
	preset := ag.modelPreset()
	modelCfg, ok := models[preset]
	if !ok {
		return fmt.Errorf("agent %q: unknown model preset %q", agentID, preset)
	}
	if err := ValidateModel(modelCfg); err != nil {
		return fmt.Errorf("agent %q: %w", agentID, err)
	}
	for _, mcpID := range ag.MCPs {
		if err := ValidateMCPID(mcpID); err != nil {
			return fmt.Errorf("agent %q: %w", agentID, err)
		}
		if _, ok := mcps[mcpID]; !ok {
			return fmt.Errorf("agent %q: unknown MCP server %q", agentID, mcpID)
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
		return AgentConfig{}, fmt.Errorf("parse %s: %w", layout.AgentConfigFile, err)
	}
	NormalizeAgentConfig(&ag)
	return ag, nil
}

func writeAgentManifestAtomic(homeDir, agentID string, ag AgentConfig) error {
	cp := cloneAgentConfig(ag)
	NormalizeAgentConfig(&cp)
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", layout.AgentConfigFile, err)
	}
	data = append(data, '\n')
	return fsutil.WriteFileAtomic(layout.NewHome(homeDir).Agent(agentID).Config(), data, 0o600)
}

// writePersonaSeed 把模型给出的人设/规范/Worker 补充提示词落进新 Agent 的数据目录。
func writePersonaSeed(dataDir, soul, rules, worker string) error {
	if strings.TrimSpace(soul) == "" && strings.TrimSpace(rules) == "" && strings.TrimSpace(worker) == "" {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create agent data directory: %w", err)
	}
	ag := layout.NewAgentDir(dataDir)
	for _, item := range []struct {
		name string
		path string
		body string
	}{
		{layout.SoulFile, ag.Soul(), soul},
		{layout.AgentsRulesFile, ag.AgentsRules(), rules},
		{layout.WorkerRulesFile, ag.WorkerRules(), worker},
	} {
		if strings.TrimSpace(item.body) == "" {
			continue
		}
		if err := fsutil.WriteFileAtomic(item.path, []byte(strings.TrimSpace(item.body)+"\n"), 0o600); err != nil {
			return fmt.Errorf("write %s: %w", item.name, err)
		}
	}
	return nil
}

// scanAgentsDir 按「约定大于配置」扫描 <homeDir>/agents/<agent-id>/agent.json。
// 缺少 agent.json 的普通文件夹静默跳过；格式非法、ID 不合法、模型或 MCP 引用无效的文件夹记录告警并忽略。
func scanAgentsDir(homeDir string, models map[string]config.Model, mcps map[string]config.MCPServer) (map[string]AgentConfig, []string) {
	agents := make(map[string]AgentConfig)
	home := layout.NewHome(homeDir)
	agentsRoot := home.AgentsDir()
	entries, err := os.ReadDir(agentsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return agents, nil
		}
		msg := fmt.Sprintf("read %s: %v", layout.AgentsFolder, err)
		warnLogf("scan agents: %s", msg)
		return agents, []string{msg}
	}

	var warnings []string
	for _, entry := range entries {
		agentID := entry.Name()
		info, err := os.Stat(filepath.Join(agentsRoot, agentID))
		if err != nil || !info.IsDir() {
			continue
		}
		manifestPath := home.Agent(agentID).Config()
		if _, err := os.Stat(manifestPath); err != nil {
			if os.IsNotExist(err) {
				// 没有 agent.json 的子目录静默跳过，对齐 skills/ 目录约定
				continue
			}
			msg := fmt.Sprintf("%s: stat %s: %v", agentID, layout.AgentConfigFile, err)
			warnLogf("scan agents: %s", msg)
			warnings = append(warnings, msg)
			continue
		}
		if err := api.ValidateAgentID(agentID); err != nil {
			msg := fmt.Sprintf("%s: %v", agentID, err)
			warnLogf("scan agents: %s", msg)
			warnings = append(warnings, msg)
			continue
		}
		ag, err := loadAgentManifest(manifestPath)
		if err != nil {
			msg := fmt.Sprintf("%s: %v", agentID, err)
			warnLogf("scan agents: %s", msg)
			warnings = append(warnings, msg)
			continue
		}
		if err := ValidateAgentConfig(agentID, ag, models, mcps); err != nil {
			msg := err.Error()
			warnLogf("scan agents: %s", msg)
			warnings = append(warnings, msg)
			continue
		}
		agents[agentID] = ag
	}
	return agents, warnings
}

// hasAnyAgentManifest 检查 <homeDir>/agents/ 下是否已存在任意 agent.json（含损坏或非法目录名），
// 用于确保自动初始化默认 main Agent 时绝不覆盖用户已有的目录或破损清单。
func hasAnyAgentManifest(homeDir string) bool {
	home := layout.NewHome(homeDir)
	if home.Dir() == "" {
		return false
	}
	entries, err := os.ReadDir(home.AgentsDir())
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := os.Stat(home.Agent(entry.Name()).Config()); err == nil || !os.IsNotExist(err) {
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
	cp.MCPs = slices.Clone(ag.MCPs)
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
