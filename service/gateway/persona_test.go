package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/engine/config"
)

func personaTestConfig() *GatewayConfig {
	cfg := DefaultGatewayConfig("uid-persona")
	cfg.Agents.Items["ops"] = AgentConfig{
		Name:   "Reviewer",
		Model:  DefaultModelPreset,
		Prompt: "Inline instruction.",
	}
	return cfg
}

func writePersona(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAssembleAgentPromptLayerOrderAndFallbacks(t *testing.T) {
	store, _ := newTestConfigStore(t, personaTestConfig())
	if _, err := store.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg := store.Snapshot()
	if cfg == nil {
		t.Fatal("store must cache the written config")
	}
	opts := store.Options()
	opsData := filepath.Join(opts.ConfigDir, "agents", "ops")

	// 无任何 .md：main 用兜底人设 + 宿主管理段；ops 用兜底人设 + 内联 prompt，且不含宿主语境
	mainCfg, err := cfg.ResolveAgentConfig("main", opts)
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	if !strings.HasPrefix(mainCfg.AgentPrompt, "# Agent\nYou are HyperBot, an autonomous agent.") {
		t.Fatalf("main must lead with the default persona, got %q", mainCfg.AgentPrompt)
	}
	if !strings.Contains(mainCfg.AgentPrompt, "# Host Management Context") ||
		!strings.Contains(mainCfg.AgentPrompt, DefaultConfigFile) ||
		!strings.Contains(mainCfg.AgentPrompt, "hyperbot-guide") ||
		!strings.Contains(mainCfg.AgentPrompt, opts.ConfigDir) ||
		!strings.Contains(mainCfg.AgentPrompt, filepath.Join(opts.ConfigDir, "agents", "main")) {
		t.Fatalf("admin main must receive slimmed host management context with paths and guide hint, got %q", mainCfg.AgentPrompt)
	}
	for _, repeatedTool := range []string{"gateway_add_agent", "mcp_upsert"} {
		if strings.Contains(mainCfg.AgentPrompt, repeatedTool) {
			t.Errorf("hostAdminContext should not repeat tool %q", repeatedTool)
		}
	}
	opsCfg, err := cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops: %v", err)
	}
	for _, forbidden := range []string{"# Host Management Context", DefaultConfigFile, DefaultLogFile, "hyperbot-guide"} {
		if strings.Contains(opsCfg.AgentPrompt, forbidden) {
			t.Fatalf("non-admin ops must not see host concept %q, got %q", forbidden, opsCfg.AgentPrompt)
		}
	}
	if !strings.HasSuffix(opsCfg.AgentPrompt, "Inline instruction.") {
		t.Fatalf("inline prompt must come after the persona, got %q", opsCfg.AgentPrompt)
	}

	// 写齐三层人设 + 全局 USER.md：顺序为 SOUL → AGENTS → 私有 USER → 内联
	writePersona(t, filepath.Join(opsData, PersonaSoulFile), "# Soul\nBe terse.")
	writePersona(t, filepath.Join(opsData, PersonaAgentsFile), "# Rules\nAlways cite files.")
	writePersona(t, filepath.Join(opsData, PersonaUserFile), "# User\nPrivate profile.")
	writePersona(t, filepath.Join(opts.ConfigDir, PersonaUserFile), "# User\nGlobal profile.")

	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops with persona: %v", err)
	}
	p := opsCfg.AgentPrompt
	for _, want := range []string{"Be terse.", "Always cite files.", "Private profile.", "Inline instruction."} {
		if !strings.Contains(p, want) {
			t.Fatalf("AgentPrompt missing %q: %q", want, p)
		}
	}
	if strings.Contains(p, "Global profile.") {
		t.Fatal("private USER.md must take precedence over the global one")
	}
	if idxSoul, idxRules, idxUser, idxInline := strings.Index(p, "Be terse."), strings.Index(p, "Always cite files."),
		strings.Index(p, "Private profile."), strings.Index(p, "Inline instruction."); !(idxSoul < idxRules && idxRules < idxUser && idxUser < idxInline) {
		t.Fatalf("persona sections out of order: %q", p)
	}

	// 删掉私有 USER.md 后回落全局
	if err := os.Remove(filepath.Join(opsData, PersonaUserFile)); err != nil {
		t.Fatal(err)
	}
	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops after removing private user: %v", err)
	}
	if !strings.Contains(opsCfg.AgentPrompt, "Global profile.") {
		t.Fatal("must fall back to the global USER.md")
	}
}

func TestAssembleAgentPromptEnforcesRuneBudget(t *testing.T) {
	store, _ := newTestConfigStore(t, personaTestConfig())
	if _, err := store.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg := store.Snapshot()
	opts := store.Options()
	opsData := filepath.Join(opts.ConfigDir, "agents", "ops")

	writePersona(t, filepath.Join(opsData, PersonaSoulFile), strings.Repeat("s", personaFileMaxRunes+500))
	writePersona(t, filepath.Join(opsData, PersonaAgentsFile), strings.Repeat("r", personaFileMaxRunes+500))
	writePersona(t, filepath.Join(opsData, PersonaUserFile), strings.Repeat("u", personaFileMaxRunes+500))

	opsCfg, err := cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops: %v", err)
	}
	p := opsCfg.AgentPrompt
	if !strings.Contains(p, personaTruncateMarker) {
		t.Fatal("oversized persona files must be truncated with a marker")
	}
	if n := len([]rune(p)); n > agentPromptMaxRunes+len([]rune(personaTruncateMarker)) {
		t.Fatalf("AgentPrompt = %d runes, want <= %d", n, agentPromptMaxRunes)
	}
}

func TestReloadIfChangedWatchesPersonaFiles(t *testing.T) {
	store, cfgPath := newTestConfigStore(t, personaTestConfig())
	if _, err := store.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, changed, err := store.ReloadIfChanged(); changed || err != nil {
		t.Fatalf("unchanged store reported (%v, %v)", changed, err)
	}

	opsData := filepath.Join(store.Options().ConfigDir, "agents", "ops")
	soulPath := filepath.Join(opsData, PersonaSoulFile)

	// 只改人设文件、不动 gateway.json：必须触发重载
	writePersona(t, soulPath, "# Soul\nBe terse and direct.")
	_, changed, err := store.ReloadIfChanged()
	if err != nil || !changed {
		t.Fatalf("persona edit not detected: changed=%v err=%v", changed, err)
	}
	if _, changed, _ := store.ReloadIfChanged(); changed {
		t.Fatal("second reload must be a no-op")
	}

	// 从「不存在」到「存在」同样要触发（指纹表登记了缺失路径）
	writePersona(t, filepath.Join(opsData, PersonaAgentsFile), "# Rules\nCite every file you touch.")
	if _, changed, err := store.ReloadIfChanged(); !changed || err != nil {
		t.Fatalf("newly created persona file not detected: changed=%v err=%v", changed, err)
	}

	// 删除人设文件也算变更
	if err := os.Remove(soulPath); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := store.ReloadIfChanged(); !changed || err != nil {
		t.Fatalf("persona deletion not detected: changed=%v err=%v", changed, err)
	}

	// gateway.json 改坏：保留旧快照与旧指纹，返回 changed=true + err，下一轮继续重试
	if err := os.WriteFile(cfgPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := store.ReloadIfChanged(); !changed || err == nil {
		t.Fatalf("invalid config must report changed+err, got (%v, %v)", changed, err)
	}
	if store.Snapshot() == nil {
		t.Fatal("invalid edit must preserve the previous snapshot")
	}
	if _, changed, err := store.ReloadIfChanged(); !changed || err == nil {
		t.Fatal("invalid config must keep retrying on the next turn")
	}
}

func TestStructuralSignatureCoversRebuildFields(t *testing.T) {
	base := &config.Config{AgentID: "main", Workspace: "/ws", DataDir: "/data"}
	sig := structuralSignature(base, true)
	for _, tc := range []struct {
		admin bool
		edit  func(*config.Config)
	}{
		{true, func(c *config.Config) { c.Workspace = "/other" }},
		{true, func(c *config.Config) { c.DataDir = "/other" }},
		{false, func(c *config.Config) {}},
		{true, func(c *config.Config) { c.AgentID = "other" }},
	} {
		cp := *base
		tc.edit(&cp)
		if structuralSignature(&cp, tc.admin) == sig {
			t.Errorf("structural change (admin=%v %+v) did not change the signature", tc.admin, cp)
		}
	}
	// 展示名与模型/人设属轻量热应用，不应触发重建
	cp := *base
	cp.AgentName = "renamed"
	cp.AgentPrompt = "new persona"
	cp.Model.Model = "other-model"
	if structuralSignature(&cp, true) != sig {
		t.Error("display name / prompt / model changes must not force a rebuild")
	}
}
