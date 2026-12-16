package config

import "testing"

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
		Workspace:    "/ws/main",
		AgentPrompt:  "main prompt",
		WorkerPrompt: "worker extra",
		Model: Model{
			Model:         "deepseek-chat",
			MaxViewImages: &limit,
		},
		HttpMcp: []HttpMCP{{
			Enabled: true,
			Name:    "http1",
			Headers: map[string]string{"Authorization": "Bearer secret"},
		}},
		StdinMcp: []StdinMCP{{
			Enabled: true,
			Name:    "stdio1",
			Command: "npx",
			Args:    []string{"-y", "pkg"},
		}},
	}

	cloned := orig.Clone()
	*orig.Model.MaxViewImages = 99
	orig.HttpMcp[0].Headers["Authorization"] = "mutated"
	orig.HttpMcp[0].Headers["Extra"] = "x"
	orig.StdinMcp[0].Args[0] = "mutated-arg"

	if cloned.Model.MaxViewImages == nil || *cloned.Model.MaxViewImages != 12 {
		t.Fatalf("cloned MaxViewImages was mutated: %v", cloned.Model.MaxViewImages)
	}
	if got := cloned.HttpMcp[0].Headers["Authorization"]; got != "Bearer secret" {
		t.Fatalf("cloned Headers mutated: %q", got)
	}
	if _, exists := cloned.HttpMcp[0].Headers["Extra"]; exists {
		t.Fatal("cloned Headers shared map with original")
	}
	if cloned.StdinMcp[0].Args[0] != "-y" {
		t.Fatalf("cloned Args mutated: %v", cloned.StdinMcp[0].Args)
	}
	if cloned.AgentPrompt != "main prompt" || cloned.WorkerPrompt != "worker extra" {
		t.Fatalf("cloned prompts = (%q, %q), want preserved", cloned.AgentPrompt, cloned.WorkerPrompt)
	}
}
