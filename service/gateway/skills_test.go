package gateway

import (
	"strings"
	"testing"

	"HyperBot/service/api"
)

func TestHostBuiltinSkillsLoadAndCoverGuideEssentials(t *testing.T) {
	if hostBuiltinSkills == nil {
		t.Fatal("hostBuiltinSkills must not be nil")
	}
	sums := hostBuiltinSkills.Summaries()
	if len(sums) == 0 {
		t.Fatal("hostBuiltinSkills returned no skills")
	}

	var found bool
	for _, s := range sums {
		if s.Name == "hyperbot-guide" {
			found = true
			if strings.TrimSpace(s.Description) == "" {
				t.Fatal("hyperbot-guide description must not be empty")
			}
		}
	}
	if !found {
		t.Fatalf("hyperbot-guide not found in summaries: %+v", sums)
	}

	sk, err := hostBuiltinSkills.Get("hyperbot-guide")
	if err != nil {
		t.Fatalf("Get(hyperbot-guide): %v", err)
	}
	if strings.TrimSpace(sk.Body) == "" {
		t.Fatal("hyperbot-guide body must not be empty")
	}
	if p, err := hostBuiltinSkills.Path("hyperbot-guide"); err == nil {
		t.Fatalf("Path(hyperbot-guide) = %q, want error for in-memory skill", p)
	}

	if !strings.Contains(sk.Body, "https://github.com/lfz97/HyperBot") {
		t.Fatal("hyperbot-guide must contain public GitHub repo URL")
	}
	for _, forbidden := range []string{"/mnt/", "/home/", `D:\`, `C:\`, "Complete Schema", "edit_file", "admin", "model_override", "skills_dir"} {
		if strings.Contains(sk.Body, forbidden) {
			t.Fatalf("hyperbot-guide must not contain %q", forbidden)
		}
	}

	required := []string{
		GatewayListAgentsToolName,
		GatewayAddAgentToolName,
		GatewayUpdateAgentToolName,
		GatewayListIMChannelsToolName,
		MCPListToolName,
		MCPUpsertToolName,
		MCPRemoveToolName,
		api.ScheduleUpsertToolName,
		api.ScheduleListToolName,
		api.ScheduleDeleteToolName,
		"agent_id",
		"model_preset",
		"api_type",
		"context_window",
		"account_id",
		"bound_agent_id",
		"bound_to_this_agent",
		"schedules.json",
		"serve install",
		"agent.json",
		"mcp.json",
		"mcps",
		"agent_ignored",
		"headers",
		"***",
		"SOUL.md",
		"AGENTS.md",
		"USER.md",
		"WORKER.md",
		"SKILL.md",
		"Knowledge-Only",
		"logs/daemon.log",
		"logs/adapter.log",
		"logs/tui.log",
		"logs/agents/<agent-id>.log",
		"/model",
		"/im",
		"/reload",
		"/agent",
		"+ Add agent",
		"/resume",
		"DingTalk",
		"/stop",
	}
	for _, token := range required {
		if !strings.Contains(sk.Body, token) {
			t.Errorf("hyperbot-guide is missing %q", token)
		}
	}
}
