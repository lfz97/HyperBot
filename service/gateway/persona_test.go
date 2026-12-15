package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func personaTestConfig() *GatewayConfig {
	cfg := DefaultGatewayConfig()
	cfg.Agents["ops"] = AgentConfig{
		Name:  "Reviewer",
		Model: DefaultModelPreset,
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
	if _, err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	cfg := store.Snapshot()
	if cfg == nil {
		t.Fatal("store must cache the written config")
	}
	opts := store.Options()
	opsData := agentDir(opts.ConfigDir, "ops")

	// 无任何 .md：所有主 Agent（main 与 ops）均用兜底人设 + 宿主管理段，且不在系统提示词重复工具名
	mainCfg, err := cfg.ResolveAgentConfig("main", opts)
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	if !strings.HasPrefix(mainCfg.AgentPrompt, "# Agent\nYou are HyperBot, an autonomous agent.") {
		t.Fatalf("main must lead with the default persona, got %q", mainCfg.AgentPrompt)
	}
	for _, want := range []string{"# Host Management Context", DefaultConfigFile, DefaultAgentFile, "hyperbot-guide", opts.ConfigDir, agentDir(opts.ConfigDir, "main")} {
		if !strings.Contains(mainCfg.AgentPrompt, want) {
			t.Fatalf("main host context missing %q: %q", want, mainCfg.AgentPrompt)
		}
	}
	for _, repeatedTool := range []string{"gateway_add_agent", "mcp_upsert"} {
		if strings.Contains(mainCfg.AgentPrompt, repeatedTool) {
			t.Errorf("hostContext should not repeat tool %q", repeatedTool)
		}
	}

	opsCfg, err := cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops: %v", err)
	}
	for _, want := range []string{"# Host Management Context", DefaultConfigFile, DefaultAgentFile, "hyperbot-guide", opsData} {
		if !strings.Contains(opsCfg.AgentPrompt, want) {
			t.Fatalf("ops must also receive host context %q, got %q", want, opsCfg.AgentPrompt)
		}
	}

	// 写齐三层人设 + 全局 USER.md：顺序为 SOUL → AGENTS → 私有 USER → Host Management Context
	writePersona(t, filepath.Join(opsData, PersonaSoulFile), "# Soul\nBe terse.")
	writePersona(t, filepath.Join(opsData, PersonaAgentsFile), "# Rules\nAlways cite files.")
	writePersona(t, filepath.Join(opsData, PersonaUserFile), "# User\nPrivate profile.")
	writePersona(t, filepath.Join(opts.ConfigDir, PersonaUserFile), "# User\nGlobal profile.")

	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops with persona: %v", err)
	}
	p := opsCfg.AgentPrompt
	for _, want := range []string{"Be terse.", "Always cite files.", "Private profile.", "# Host Management Context"} {
		if !strings.Contains(p, want) {
			t.Fatalf("AgentPrompt missing %q: %q", want, p)
		}
	}
	if strings.Contains(p, "Global profile.") {
		t.Fatal("private USER.md must take precedence over the global one")
	}
	idxSoul := strings.Index(p, "Be terse.")
	idxRules := strings.Index(p, "Always cite files.")
	idxUser := strings.Index(p, "Private profile.")
	idxHost := strings.Index(p, "# Host Management Context")
	if !(idxSoul < idxRules && idxRules < idxUser && idxUser < idxHost) {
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
	if _, err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	cfg := store.Snapshot()
	opts := store.Options()
	opsData := agentDir(opts.ConfigDir, "ops")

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

func TestReloadPicksUpPersonaFilesAndPreservesSnapshotOnInvalidJSON(t *testing.T) {
	store, cfgPath := newTestConfigStore(t, personaTestConfig())
	if _, err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	opts := store.Options()
	opsData := agentDir(store.configDir(), "ops")
	soulPath := filepath.Join(opsData, PersonaSoulFile)

	// 修改 / 新增 / 删除人设文件后，显式 Reload 均可重新拼装出最新提示词
	writePersona(t, soulPath, "# Soul\nBe terse and direct.")
	cfg, err := store.Reload()
	if err != nil {
		t.Fatalf("Reload after adding SOUL.md: %v", err)
	}
	opsCfg, err := cfg.ResolveAgentConfig("ops", opts)
	if err != nil || !strings.Contains(opsCfg.AgentPrompt, "Be terse and direct.") {
		t.Fatalf("opsCfg after SOUL edit = (%+v, %v)", opsCfg, err)
	}

	writePersona(t, filepath.Join(opsData, PersonaAgentsFile), "# Rules\nCite every file you touch.")
	cfg, err = store.Reload()
	if err != nil {
		t.Fatalf("Reload after adding AGENTS.md: %v", err)
	}
	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil || !strings.Contains(opsCfg.AgentPrompt, "Cite every file you touch.") {
		t.Fatalf("opsCfg after AGENTS add = (%+v, %v)", opsCfg, err)
	}

	if err := os.Remove(soulPath); err != nil {
		t.Fatal(err)
	}
	cfg, err = store.Reload()
	if err != nil {
		t.Fatalf("Reload after removing SOUL.md: %v", err)
	}
	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil || strings.Contains(opsCfg.AgentPrompt, "Be terse and direct.") {
		t.Fatalf("opsCfg after SOUL removal still contained old soul: (%+v, %v)", opsCfg, err)
	}

	// gateway.json 改坏：返回错误且保留原快照，修好后 Reload 恢复
	origRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reload(); err == nil {
		t.Fatal("invalid config Reload must fail")
	}
	if snap := store.Snapshot(); snap == nil || snap.Models[DefaultModelPreset].APIKey == "" {
		t.Fatalf("invalid Reload must preserve previous snapshot, got %+v", snap)
	}
	if err := os.WriteFile(cfgPath, origRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reload(); err != nil {
		t.Fatalf("Reload after fixing config: %v", err)
	}
}
