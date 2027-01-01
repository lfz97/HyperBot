package config

import (
	"encoding/json"
	"testing"
)

func TestModelHelpers(t *testing.T) {
	var nilModel *Model
	if got := nilModel.MaxViewImagesLimit(); got != DefaultMaxViewImages {
		t.Fatalf("nil Model.MaxViewImagesLimit() = %d, want %d", got, DefaultMaxViewImages)
	}
	if got := nilModel.ReasoningEffortPtr(); got != nil {
		t.Fatalf("nil Model.ReasoningEffortPtr() = %v, want nil", got)
	}

	m := Model{}
	if got := m.MaxViewImagesLimit(); got != DefaultMaxViewImages {
		t.Fatalf("omitted MaxViewImagesLimit() = %d, want %d", got, DefaultMaxViewImages)
	}
	if got := m.ReasoningEffortPtr(); got != nil {
		t.Fatalf("empty ReasoningEffortPtr() = %v, want nil", got)
	}

	zero := 0
	m.MaxViewImages = &zero
	if got := m.MaxViewImagesLimit(); got != 0 {
		t.Fatalf("explicit 0 MaxViewImagesLimit() = %d, want 0", got)
	}

	custom := 42
	m.MaxViewImages = &custom
	if got := m.MaxViewImagesLimit(); got != 42 {
		t.Fatalf("explicit 42 MaxViewImagesLimit() = %d, want 42", got)
	}

	m.ReasoningEffort = "  high "
	if ptr := m.ReasoningEffortPtr(); ptr == nil || *ptr != "high" {
		t.Fatalf("ReasoningEffortPtr() = %v, want \"high\"", ptr)
	}

	m.HTTPTimeout = 180
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal Model: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal Model payload: %v", err)
	}
	if got, ok := payload["httptimeout"].(float64); !ok || int(got) != 180 {
		t.Fatalf("Model JSON httptimeout = %v, want 180 (raw=%s)", payload["httptimeout"], raw)
	}
	var decoded Model
	if err := json.Unmarshal([]byte(`{"httptimeout":240}`), &decoded); err != nil {
		t.Fatalf("unmarshal Model httptimeout: %v", err)
	}
	if decoded.HTTPTimeout != 240 {
		t.Fatalf("decoded HTTPTimeout = %d, want 240", decoded.HTTPTimeout)
	}
}

func TestConfigCloneDeepCopyIsolation(t *testing.T) {
	var nilCfg *Config
	if nilCfg.Clone() != nil {
		t.Fatal("nil Config.Clone() must return nil")
	}

	limit := 12
	orig := &Config{
		AgentID:      "main",
		AgentName:    "HyperBot",
		WorkDir:      "/ws/main",
		SkillDirs:    []string{"/skills/a"},
		AgentPrompt:  "main prompt",
		WorkerPrompt: "worker extra",
		Model: Model{
			Model:         "deepseek-chat",
			MaxViewImages: &limit,
			HTTPTimeout:   120,
		},
	}

	cloned := orig.Clone()
	*orig.Model.MaxViewImages = 99
	orig.SkillDirs[0] = "/skills/mutated"

	if cloned.WorkDir != "/ws/main" {
		t.Fatalf("cloned WorkDir = %q, want %q", cloned.WorkDir, "/ws/main")
	}
	if cloned.Model.HTTPTimeout != 120 {
		t.Fatalf("cloned HTTPTimeout = %d, want 120", cloned.Model.HTTPTimeout)
	}
	if cloned.Model.MaxViewImages == nil || *cloned.Model.MaxViewImages != 12 {
		t.Fatalf("cloned MaxViewImages was mutated: %v", cloned.Model.MaxViewImages)
	}
	if cloned.SkillDirs[0] != "/skills/a" {
		t.Fatalf("cloned SkillDirs mutated: %v", cloned.SkillDirs)
	}
	if cloned.AgentPrompt != "main prompt" || cloned.WorkerPrompt != "worker extra" {
		t.Fatalf("cloned prompts = (%q, %q), want preserved", cloned.AgentPrompt, cloned.WorkerPrompt)
	}

	origMCPs := map[string]MCPServer{
		"http1": {
			Enabled: true,
			Type:    MCPTypeStreamableHTTP,
			Headers: map[string]string{"Authorization": "Bearer secret"},
		},
		"stdio1": {
			Enabled: true,
			Type:    MCPTypeStdin,
			Command: "npx",
			Args:    []string{"-y", "pkg"},
		},
	}
	clonedMCPs := CloneMCPServers(origMCPs)
	origMCPs["http1"].Headers["Authorization"] = "mutated"
	origMCPs["http1"].Headers["Extra"] = "x"
	origMCPs["stdio1"].Args[0] = "mutated-arg"

	if got := clonedMCPs["http1"].Headers["Authorization"]; got != "Bearer secret" {
		t.Fatalf("cloned Headers mutated: %q", got)
	}
	if _, exists := clonedMCPs["http1"].Headers["Extra"]; exists {
		t.Fatal("cloned Headers shared map with original")
	}
	if clonedMCPs["stdio1"].Args[0] != "-y" {
		t.Fatalf("cloned Args mutated: %v", clonedMCPs["stdio1"].Args)
	}

	orig.MCPs = []NamedMCP{
		{ID: "http1", Config: MCPServer{Enabled: true, Type: MCPTypeStreamableHTTP, Headers: map[string]string{"Authorization": "Bearer orig"}}},
		{ID: "stdio1", Config: MCPServer{Enabled: true, Type: MCPTypeStdin, Command: "npx", Args: []string{"-y", "pkg"}}},
	}
	clonedWithMCPs := orig.Clone()
	orig.MCPs[0].Config.Headers["Authorization"] = "mutated"
	orig.MCPs[1].Config.Args[0] = "mutated-arg"
	if got := clonedWithMCPs.MCPs[0].Config.Headers["Authorization"]; got != "Bearer orig" {
		t.Fatalf("cloned Config.MCPs Headers mutated: %q", got)
	}
	if clonedWithMCPs.MCPs[1].Config.Args[0] != "-y" {
		t.Fatalf("cloned Config.MCPs Args mutated: %v", clonedWithMCPs.MCPs[1].Config.Args)
	}
	if got := CloneNamedMCPs(nil); got != nil {
		t.Fatalf("CloneNamedMCPs(nil) = %v, want nil", got)
	}
}
