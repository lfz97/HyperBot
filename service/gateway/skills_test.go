package gateway

import (
	"strings"
	"testing"
)

func TestAdminBuiltinSkillsLoadAndCoverGuideEssentials(t *testing.T) {
	if adminBuiltinSkills == nil {
		t.Fatal("adminBuiltinSkills must not be nil")
	}
	sums := adminBuiltinSkills.Summaries()
	if len(sums) == 0 {
		t.Fatal("adminBuiltinSkills returned no skills")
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

	sk, err := adminBuiltinSkills.Get("hyperbot-guide")
	if err != nil {
		t.Fatalf("Get(hyperbot-guide): %v", err)
	}
	if strings.TrimSpace(sk.Body) == "" {
		t.Fatal("hyperbot-guide body must not be empty")
	}
	if p, err := adminBuiltinSkills.Path("hyperbot-guide"); err == nil {
		t.Fatalf("Path(hyperbot-guide) = %q, want error for in-memory skill", p)
	}

	if !strings.Contains(sk.Body, "https://github.com/lfz97/HyperBot") {
		t.Fatal("hyperbot-guide must contain public GitHub repo URL")
	}
	for _, forbidden := range []string{"/mnt/", "/home/", `D:\`, `C:\`, "Complete Schema", "edit_file"} {
		if strings.Contains(sk.Body, forbidden) {
			t.Fatalf("hyperbot-guide must not contain %q", forbidden)
		}
	}

	required := []string{
		"gateway_list_agents",
		"gateway_add_agent",
		"mcp_list",
		"mcp_upsert",
		"mcp_remove",
		"headers",
		"***",
		"next user turn",
		"SOUL.md",
		"AGENTS.md",
		"USER.md",
		"SKILL.md",
		"Knowledge-Only",
		"hyperbot.log",
		"/config",
		"/agent",
		"/resume",
	}
	for _, token := range required {
		if !strings.Contains(sk.Body, token) {
			t.Errorf("hyperbot-guide is missing %q", token)
		}
	}
}
