package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/engine"
	"HyperBot/service/layout"
)

// TestRealEnginePersonaAndAgentPackages 用真实 Engine（非桩）验证端到端装配：
// 目录式 Agent 包、人设分层、全员宿主工具与内置运维技能注入、存储归口、技能优先级与改名不丢历史。不触发任何模型网络调用。
func TestRealEnginePersonaAndAgentPackages(t *testing.T) {
	root := t.TempDir()
	cfgDir := layout.DefaultHome(root).Dir()
	repo := filepath.Join(root, "repo")
	for _, d := range []string{cfgDir, repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.Model = "deepseek-chat"
	m.APIKey = "sk-integration"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["reviewer"] = AgentConfig{
		Name:  "Reviewer",
		Model: DefaultModelPreset,
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test config: %v", err)
	}
	cfgPath := filepath.Join(cfgDir, layout.GatewayConfigFile)
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range sortedAgentIDs(cfg.Agents) {
		if err := writeAgentManifestAtomic(cfgDir, id, cfg.Agents[id]); err != nil {
			t.Fatal(err)
		}
	}

	reviewerData := layout.NewHome(cfgDir).Agent("reviewer").Dir()
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(reviewerData, layout.SoulFile), "# Soul\nYou are a meticulous Go reviewer. Be blunt.\n")
	write(filepath.Join(reviewerData, layout.WorkerRulesFile), "# Domain Consensus\nWrite raw output to files and open final reply with status paths.\n")
	write(filepath.Join(reviewerData, layout.UserProfileFile), "# User\nThe maintainer prefers concise Chinese replies.\n")
	write(filepath.Join(cfgDir, layout.UserProfileFile), "# User\nLEAKED GLOBAL PROFILE.\n")
	// 仅加载 Agent 私有技能目录，根目录 skills/ 不得注入
	write(filepath.Join(layout.NewAgentDir(reviewerData).SkillsDir(), "lint", "SKILL.md"),
		"---\nname: lint\ndescription: private lint\n---\nprivate body\n")
	write(filepath.Join(cfgDir, layout.SkillsFolder, "lint", "SKILL.md"),
		"---\nname: lint\ndescription: shared lint\n---\nshared body\n")

	store := NewConfigStore(StoreOptions{
		ConfigPath: cfgPath,
		HomeDir:    cfgDir,
		WorkDir:    repo,
		OutputDir:  filepath.Join(root, "output"),
	})

	// 人设分层：Gateway 负责拼装，Engine 只消费注入结果
	mainCfg, err := cfg.ResolveAgentConfig(testAgentID, store.Options())
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	reviewerCfg, err := cfg.ResolveAgentConfig("reviewer", store.Options())
	if err != nil {
		t.Fatalf("resolve reviewer: %v", err)
	}
	if !strings.Contains(mainCfg.AgentPrompt, "# Host Management Context") ||
		!strings.Contains(mainCfg.AgentPrompt, layout.GatewayConfigFile) ||
		!strings.Contains(mainCfg.AgentPrompt, personaBootstrapHeading) ||
		strings.Contains(mainCfg.AgentPrompt, "LEAKED GLOBAL PROFILE") {
		t.Fatal("uninitialized main must receive host management context and bootstrap signal without global USER.md leak")
	}
	if mainCfg.WorkerPrompt != "" {
		t.Fatalf("uninitialized main WorkerPrompt = %q, want empty", mainCfg.WorkerPrompt)
	}
	if !strings.Contains(reviewerCfg.AgentPrompt, "meticulous Go reviewer") ||
		!strings.Contains(reviewerCfg.AgentPrompt, "concise Chinese replies") ||
		strings.Contains(reviewerCfg.AgentPrompt, "LEAKED GLOBAL PROFILE") ||
		!strings.Contains(reviewerCfg.AgentPrompt, "# Host Management Context") ||
		!strings.Contains(reviewerCfg.AgentPrompt, "- Agent identity: `Reviewer` (id: `reviewer`).") ||
		strings.Contains(reviewerCfg.AgentPrompt, personaBootstrapHeading) {
		t.Fatalf("reviewer must get its SOUL.md, private USER.md, identity line, and host management context without global leak or bootstrap signal:\n%s", reviewerCfg.AgentPrompt)
	}
	if !strings.Contains(reviewerCfg.WorkerPrompt, "open final reply with status paths") {
		t.Fatalf("reviewer must get WORKER.md in WorkerPrompt: %q", reviewerCfg.WorkerPrompt)
	}
	if strings.Contains(reviewerCfg.AgentPrompt, "open final reply with status paths") {
		t.Fatalf("WORKER.md must not appear in main AgentPrompt:\n%s", reviewerCfg.AgentPrompt)
	}

	hostToolsByAgent := map[string]int{}
	hasGuideByAgent := map[string]bool{}
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, opts EngineOptions) Engine {
			hostToolsByAgent[agentID] = len(opts.HostTools)
			if opts.BuiltinSkills != nil {
				for _, s := range opts.BuiltinSkills.Summaries() {
					if s.Name == "hyperbot-guide" {
						hasGuideByAgent[agentID] = true
					}
				}
			}
			return engine.New(
				engine.WithHostTools(opts.HostTools...),
				engine.WithBuiltinSkills(opts.BuiltinSkills),
				engine.WithToolFilter(opts.ToolFilter),
				engine.WithToolGuard(opts.ToolGuard),
			)
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if gw.engineFor(testAgentID) != nil || gw.engineFor("reviewer") != nil {
		t.Fatal("Init must register catalog only without eagerly starting engines")
	}
	if _, err := os.Stat(layout.NewAgentDir(reviewerData).SessionDB()); !os.IsNotExist(err) {
		t.Fatalf("session.db must not be created before first lazy use, stat err = %v", err)
	}

	mainEng := mustEnsureAgent(t, gw, testAgentID).(*engine.Engine)
	reviewerEng := mustEnsureAgent(t, gw, "reviewer").(*engine.Engine)
	if hostToolsByAgent[testAgentID] != 7 || hostToolsByAgent["reviewer"] != 7 {
		t.Fatalf("host tool injection = %+v, want main:7 reviewer:7", hostToolsByAgent)
	}
	if !hasGuideByAgent[testAgentID] || !hasGuideByAgent["reviewer"] {
		t.Fatalf("builtin guide injection = %+v, want both true", hasGuideByAgent)
	}
	for id, eng := range map[string]*engine.Engine{testAgentID: mainEng, "reviewer": reviewerEng} {
		for _, it := range eng.SkillItems() {
			if it.Cmd == "hyperbot-guide" {
				t.Errorf("%s SkillItems() must not expose builtin hyperbot-guide", id)
			}
		}
	}

	// 存储归口：两个 Agent 各自 DataDir 下的 session.db / memory.db，业务工作目录保持干净
	for id, dir := range map[string]string{
		testAgentID: layout.NewHome(cfgDir).Agent(testAgentID).Dir(),
		"reviewer":  reviewerData,
	} {
		for _, name := range []string{layout.SessionDBFile, layout.MemoryDBFile} {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				t.Errorf("agent %s: %s must live in its DataDir: %v", id, name, err)
			}
		}
	}
	if _, err := os.Stat(layout.DefaultHome(repo).Dir()); !os.IsNotExist(err) {
		t.Errorf("business workspace must stay clean, stat err = %v", err)
	}

	// 技能优先级：私有 lint 覆盖共享 lint
	var lintDesc string
	for _, it := range reviewerEng.SkillItems() {
		if it.Cmd == "lint" {
			lintDesc = it.Desc
		}
	}
	if lintDesc != "private lint" {
		t.Fatalf("private skill must override the shared one, got %q", lintDesc)
	}

	// 宿主工具经真实框架入口可调用且不泄密
	res, err := callHostTool(t, gw, "reviewer", GatewayListAgentsToolName, `{}`)
	if err != nil {
		t.Fatalf("%s through real gateway: %v", GatewayListAgentsToolName, err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "sk-integration") {
		t.Fatalf("credentials leaked: %s", raw)
	}
	if !strings.Contains(string(raw), "reviewer") {
		t.Fatalf("agent list must include reviewer: %s", raw)
	}

	// 改展示名并执行 /reload 后，退役旧实例并重建，真实引擎的会话历史仍按 agentID 可查且带 workspace 标签
	ctx := context.Background()
	if err := reviewerEng.StartGoal(ctx, "uid-integration", "rev-chat", "review the diff"); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	ag := store.Snapshot().Agents["reviewer"]
	ag.Name = "代码审查员"
	if err := writeAgentManifestAtomic(cfgDir, "reviewer", ag); err != nil {
		t.Fatalf("writeAgentManifestAtomic: %v", err)
	}
	if err := gw.Reload("reviewer"); err != nil {
		t.Fatalf("Reload(reviewer): %v", err)
	}
	rebuiltReviewer, err := gw.ensureAgent(ctx, "reviewer")
	if err != nil {
		t.Fatalf("ensureAgent(reviewer) after reload: %v", err)
	}
	if rebuiltReviewer == reviewerEng {
		t.Fatal("Reload must rebuild engine instance for renamed agent")
	}
	reviewerEng = rebuiltReviewer.(*engine.Engine)
	metas, err := reviewerEng.ListSessions(ctx, "uid-integration")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	var found bool
	for _, mt := range metas {
		if mt.ID == "rev-chat" {
			found = true
			if mt.Workspace != repo {
				t.Errorf("session workspace tag = %q, want %q", mt.Workspace, repo)
			}
		}
	}
	if !found {
		t.Fatal("renaming the agent must not lose its session history")
	}
	if _, err := mainEng.ListSessions(ctx, "uid-integration"); err != nil {
		t.Fatalf("main ListSessions: %v", err)
	}
}
