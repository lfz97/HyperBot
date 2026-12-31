package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/layout"
)

func personaTestConfig() *GatewayConfig {
	cfg := newTestGatewayConfig()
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
	opsData := layout.NewHome(opts.HomeDir).Agent("ops").Dir()

	// 无任何 .md：所有主 Agent（main 与 ops）均用兜底人设 + 宿主管理段，且不在系统提示词重复工具名
	mainCfg, err := cfg.ResolveAgentConfig("main", opts)
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	if !strings.HasPrefix(mainCfg.AgentPrompt, "# Agent\nYou are HyperBot, an autonomous agent.") {
		t.Fatalf("main must lead with the default persona, got %q", mainCfg.AgentPrompt)
	}
	for _, want := range []string{"# Host Management Context", "- Config directory:", layout.GatewayConfigFile, layout.MCPConfigFile, layout.AdaptersConfigFile, layout.AdaptersFolder + "/", layout.RunFolder + "/", layout.StateFolder + "/", layout.CacheFolder + "/", layout.LogsFolder + "/", "agents/<agent-id>.log", "private `skills/`", "hyperbot-guide", opts.HomeDir, layout.NewHome(opts.HomeDir).Agent("main").Dir()} {
		if !strings.Contains(mainCfg.AgentPrompt, want) {
			t.Fatalf("main host context missing %q: %q", want, mainCfg.AgentPrompt)
		}
	}
	for _, repeatedTool := range []string{GatewayAddAgentToolName, MCPUpsertToolName} {
		if strings.Contains(mainCfg.AgentPrompt, repeatedTool) {
			t.Errorf("hostContext should not repeat tool %q", repeatedTool)
		}
	}

	opsCfg, err := cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops: %v", err)
	}
	for _, want := range []string{"# Host Management Context", layout.GatewayConfigFile, layout.MCPConfigFile, layout.AgentConfigFile, "hyperbot-guide", opsData} {
		if !strings.Contains(opsCfg.AgentPrompt, want) {
			t.Fatalf("ops must also receive host context %q, got %q", want, opsCfg.AgentPrompt)
		}
	}

	// 写齐三层人设 + 根目录 USER.md：顺序为 SOUL → AGENTS → 私有 USER → Host Management Context（根目录 USER.md 绝不泄露）
	writePersona(t, filepath.Join(opsData, layout.SoulFile), "# Soul\nBe terse.")
	writePersona(t, filepath.Join(opsData, layout.AgentsRulesFile), "# Rules\nAlways cite files.")
	writePersona(t, filepath.Join(opsData, layout.UserProfileFile), "# User\nPrivate profile.")
	writePersona(t, filepath.Join(opts.HomeDir, layout.UserProfileFile), "# User\nGlobal profile.")

	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops with persona: %v", err)
	}
	p := opsCfg.AgentPrompt
	if strings.Contains(p, personaBootstrapHeading) {
		t.Fatalf("initialized agent must not receive bootstrap signal: %q", p)
	}
	for _, want := range []string{"Be terse.", "Always cite files.", "Private profile.", "# Host Management Context", "- Agent identity: `Reviewer` (id: `ops`)."} {
		if !strings.Contains(p, want) {
			t.Fatalf("AgentPrompt missing %q: %q", want, p)
		}
	}
	// 修改 agent 展示名并重载配置后，即使 SOUL.md 未提名字，提示词中的身份声明也会同步更新
	renamed := cfg.Clone()
	opsAg := renamed.Agents["ops"]
	opsAg.Name = "Security Lead"
	renamed.Agents["ops"] = opsAg
	renamedOps, err := renamed.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve renamed ops: %v", err)
	}
	if !strings.Contains(renamedOps.AgentPrompt, "- Agent identity: `Security Lead` (id: `ops`).") {
		t.Fatalf("renamed AgentPrompt missing updated identity line:\n%s", renamedOps.AgentPrompt)
	}
	if strings.Contains(p, "Global profile.") {
		t.Fatal("global USER.md must not leak into agent prompt")
	}
	idxSoul := strings.Index(p, "Be terse.")
	idxRules := strings.Index(p, "Always cite files.")
	idxUser := strings.Index(p, "Private profile.")
	idxHost := strings.Index(p, "# Host Management Context")
	if !(idxSoul < idxRules && idxRules < idxUser && idxUser < idxHost) {
		t.Fatalf("persona sections out of order: %q", p)
	}

	// 删掉私有 USER.md 后不回落全局 USER.md
	if err := os.Remove(filepath.Join(opsData, layout.UserProfileFile)); err != nil {
		t.Fatal(err)
	}
	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops after removing private user: %v", err)
	}
	if strings.Contains(opsCfg.AgentPrompt, "Global profile.") {
		t.Fatal("must not fall back to global USER.md")
	}
}

func TestAssembleAgentPromptEnforcesRuneBudget(t *testing.T) {
	store, _ := newTestConfigStore(t, personaTestConfig())
	if _, err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	cfg := store.Snapshot()
	opts := store.Options()
	opsData := layout.NewHome(opts.HomeDir).Agent("ops").Dir()

	writePersona(t, filepath.Join(opsData, layout.SoulFile), strings.Repeat("s", personaFileMaxRunes+500))
	writePersona(t, filepath.Join(opsData, layout.AgentsRulesFile), strings.Repeat("r", personaFileMaxRunes+500))
	writePersona(t, filepath.Join(opsData, layout.UserProfileFile), strings.Repeat("u", personaFileMaxRunes+500))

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
	opsData := layout.NewHome(store.homeDir()).Agent("ops").Dir()
	soulPath := filepath.Join(opsData, layout.SoulFile)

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

	writePersona(t, filepath.Join(opsData, layout.AgentsRulesFile), "# Rules\nCite every file you touch.")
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

func TestPersonaBootstrapSignalLifecycle(t *testing.T) {
	store, _ := newTestConfigStore(t, personaTestConfig())
	if _, err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	cfg := store.Snapshot()
	opts := store.Options()
	opsData := layout.NewHome(opts.HomeDir).Agent("ops").Dir()
	soulPath := filepath.Join(opsData, layout.SoulFile)
	rulesPath := filepath.Join(opsData, layout.AgentsRulesFile)

	// 1. 全新白板（无 SOUL/AGENTS/USER）：注入未初始化引导信号，含路径、/reload 与可选私有 USER.md 提示
	opsCfg, err := cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve blank ops: %v", err)
	}
	for _, want := range []string{
		personaBootstrapHeading,
		soulPath,
		rulesPath,
		"/reload",
		"optional user preferences",
		filepath.Join(opsData, layout.UserProfileFile),
	} {
		if !strings.Contains(opsCfg.AgentPrompt, want) {
			t.Fatalf("blank agent prompt missing %q:\n%s", want, opsCfg.AgentPrompt)
		}
	}
	if strings.Contains(opsCfg.AgentPrompt, filepath.Join(opts.HomeDir, layout.UserProfileFile)) {
		t.Fatalf("bootstrap signal must not reference removed global USER.md:\n%s", opsCfg.AgentPrompt)
	}
	if strings.Index(opsCfg.AgentPrompt, personaBootstrapHeading) >= strings.Index(opsCfg.AgentPrompt, "# Host Management Context") {
		t.Fatalf("bootstrap signal must precede host management context:\n%s", opsCfg.AgentPrompt)
	}

	// 2. 根目录存在 USER.md 但无私有 USER.md 时，仍应提示询问私有 USER.md（不共享全局画像）
	writePersona(t, filepath.Join(opts.HomeDir, layout.UserProfileFile), "# User\nPrefers concise Chinese.")
	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve blank ops with global USER: %v", err)
	}
	if !strings.Contains(opsCfg.AgentPrompt, personaBootstrapHeading) {
		t.Fatalf("agent without SOUL/AGENTS must still receive bootstrap signal")
	}
	if !strings.Contains(opsCfg.AgentPrompt, "optional user preferences") {
		t.Fatalf("global USER.md must not suppress private USER.md ask:\n%s", opsCfg.AgentPrompt)
	}
	if strings.Contains(opsCfg.AgentPrompt, "Prefers concise Chinese.") {
		t.Fatalf("global USER.md content must not leak into blank agent prompt:\n%s", opsCfg.AgentPrompt)
	}

	// 3. 仅空白内容视为未初始化
	writePersona(t, soulPath, "   \n\t  ")
	writePersona(t, rulesPath, "\n")
	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve whitespace-only persona: %v", err)
	}
	if !strings.Contains(opsCfg.AgentPrompt, personaBootstrapHeading) {
		t.Fatalf("whitespace-only SOUL/AGENTS must still trigger bootstrap signal")
	}

	// 4. 仅写 SOUL.md 并重载后，引导信号自动消失
	writePersona(t, soulPath, "# Soul\nYou are a focused SRE assistant.")
	if _, err := store.Reload(); err != nil {
		t.Fatalf("Reload after SOUL.md: %v", err)
	}
	opsCfg, err = store.Snapshot().ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops with SOUL.md: %v", err)
	}
	if strings.Contains(opsCfg.AgentPrompt, personaBootstrapHeading) {
		t.Fatalf("writing SOUL.md must clear bootstrap signal:\n%s", opsCfg.AgentPrompt)
	}

	// 5. 删除 SOUL.md、仅留 AGENTS.md：仍视为已初始化，不注入引导信号
	if err := os.Remove(soulPath); err != nil {
		t.Fatal(err)
	}
	writePersona(t, rulesPath, "# Rules\nAlways verify before replying.")
	opsCfg, err = store.Snapshot().ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops with AGENTS.md only: %v", err)
	}
	if strings.Contains(opsCfg.AgentPrompt, personaBootstrapHeading) {
		t.Fatalf("having AGENTS.md alone must suppress bootstrap signal:\n%s", opsCfg.AgentPrompt)
	}

	// 6. 两者都删除后重新进入未初始化态
	if err := os.Remove(rulesPath); err != nil {
		t.Fatal(err)
	}
	opsCfg, err = store.Snapshot().ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops after removing both: %v", err)
	}
	if !strings.Contains(opsCfg.AgentPrompt, personaBootstrapHeading) {
		t.Fatalf("removing both SOUL.md and AGENTS.md must re-enable bootstrap signal")
	}

	// 7. 无 dataDir（如零值路径）时不注入带悬空路径的引导信号
	prompt, err := assembleAgentPrompt("ops", "Reviewer", agentPaths{})
	if err != nil {
		t.Fatalf("assembleAgentPrompt empty paths: %v", err)
	}
	if strings.Contains(prompt, personaBootstrapHeading) {
		t.Fatalf("empty dataDir must not inject bootstrap signal:\n%s", prompt)
	}
}

func TestAssembleWorkerPrompt(t *testing.T) {
	store, _ := newTestConfigStore(t, personaTestConfig())
	if _, err := store.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	cfg := store.Snapshot()
	opts := store.Options()
	opsData := layout.NewHome(opts.HomeDir).Agent("ops").Dir()
	workerPath := filepath.Join(opsData, layout.WorkerRulesFile)

	// 未提供 WORKER.md 时为空，且仅空白同样为空
	opsCfg, err := cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops without WORKER.md: %v", err)
	}
	if opsCfg.WorkerPrompt != "" {
		t.Fatalf("WorkerPrompt without WORKER.md = %q, want empty", opsCfg.WorkerPrompt)
	}
	writePersona(t, workerPath, "   \n\t ")
	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops whitespace WORKER.md: %v", err)
	}
	if opsCfg.WorkerPrompt != "" {
		t.Fatalf("whitespace WORKER.md must resolve empty, got %q", opsCfg.WorkerPrompt)
	}

	// 只有 WORKER.md 时：填充 WorkerPrompt，不泄露进主 AgentPrompt，也不抑制新 Agent 引导信号
	writePersona(t, workerPath, "# Domain Consensus\nAlways return verified paths.")
	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops with WORKER.md: %v", err)
	}
	if !strings.Contains(opsCfg.WorkerPrompt, "Always return verified paths.") {
		t.Fatalf("WorkerPrompt missing WORKER.md content: %q", opsCfg.WorkerPrompt)
	}
	if strings.Contains(opsCfg.AgentPrompt, "Always return verified paths.") {
		t.Fatalf("WORKER.md must not be injected into main AgentPrompt:\n%s", opsCfg.AgentPrompt)
	}
	if !strings.Contains(opsCfg.AgentPrompt, personaBootstrapHeading) {
		t.Fatalf("WORKER.md alone must not suppress persona bootstrap signal")
	}

	// 超长 WORKER.md 受单文件 rune 上限裁剪
	writePersona(t, workerPath, strings.Repeat("w", personaFileMaxRunes+200))
	opsCfg, err = cfg.ResolveAgentConfig("ops", opts)
	if err != nil {
		t.Fatalf("resolve ops oversized WORKER.md: %v", err)
	}
	if !strings.Contains(opsCfg.WorkerPrompt, personaTruncateMarker) {
		t.Fatalf("oversized WORKER.md must be truncated with marker")
	}
	if n := len([]rune(opsCfg.WorkerPrompt)); n > personaFileMaxRunes+len([]rune(personaTruncateMarker)) {
		t.Fatalf("WorkerPrompt runes = %d, want <= %d + marker", n, personaFileMaxRunes)
	}
}
