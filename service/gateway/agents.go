package gateway

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/engine/config"
	"HyperBot/service/fsutil"
	"HyperBot/service/layout"
)

// NormalizeAgentConfig 规范化单个 Agent 配置，去重 MCP ID 引用并补齐默认模型预设。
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

// ValidateAgentConfig 校验单个 Agent 的 ID、模型预设引用与 MCP 服务引用。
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
