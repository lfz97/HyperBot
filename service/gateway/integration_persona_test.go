package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/engine"
)

// TestRealEnginePersonaAndAgentPackages 用真实 Engine（非桩）验证端到端装配：
// 目录式 Agent 包、人设分层、全员宿主工具与内置运维技能注入、存储归口、技能优先级与改名不丢历史。不触发任何模型网络调用。
func TestRealEnginePersonaAndAgentPackages(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	repo := filepath.Join(root, "repo")
	for _, d := range []string{cfgDir, repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := DefaultGatewayConfig()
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
	cfgPath := filepath.Join(cfgDir, DefaultConfigFile)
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

	reviewerData := agentDir(cfgDir, "reviewer")
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(reviewerData, PersonaSoulFile), "# Soul\nYou are a meticulous Go reviewer. Be blunt.\n")
	write(filepath.Join(cfgDir, PersonaUserFile), "# User\nThe maintainer prefers concise Chinese replies.\n")
	// 私有技能覆盖同名共享技能
	write(filepath.Join(reviewerData, "skills", "lint", "SKILL.md"),
		"---\nname: lint\ndescription: private lint\n---\nprivate body\n")
	write(filepath.Join(cfgDir, "skills", "lint", "SKILL.md"),
		"---\nname: lint\ndescription: shared lint\n---\nshared body\n")

	store := NewConfigStore(StoreOptions{
		ConfigPath: cfgPath,
		ConfigDir:  cfgDir,
		WorkDir:    repo,
		OutputDir:  filepath.Join(root, "output"),
	})

	// 人设分层：Gateway 负责拼装，Engine 只消费注入结果
	mainCfg, err := cfg.ResolveAgentConfig(DefaultAgentID, store.Options())
	if err != nil {
		t.Fatalf("resolve main: %v", err)
	}
	reviewerCfg, err := cfg.ResolveAgentConfig("reviewer", store.Options())
	if err != nil {
		t.Fatalf("resolve reviewer: %v", err)
	}
	if !strings.Contains(mainCfg.AgentPrompt, "# Host Management Context") ||
		!strings.Contains(mainCfg.AgentPrompt, DefaultConfigFile) {
		t.Fatal("main must receive the host management context")
	}
	if !strings.Contains(reviewerCfg.AgentPrompt, "meticulous Go reviewer") ||
		!strings.Contains(reviewerCfg.AgentPrompt, "concise Chinese replies") ||
		!strings.Contains(reviewerCfg.AgentPrompt, "# Host Management Context") {
		t.Fatalf("reviewer must get its SOUL.md, global USER.md, and host management context:\n%s", reviewerCfg.AgentPrompt)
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
			)
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if gw.engineFor(DefaultAgentID) != nil || gw.engineFor("reviewer") != nil {
		t.Fatal("Init must register catalog only without eagerly starting engines")
	}
	if _, err := os.Stat(filepath.Join(reviewerData, "session.db")); !os.IsNotExist(err) {
		t.Fatalf("session.db must not be created before first lazy use, stat err = %v", err)
	}

	mainEng := mustEnsureAgent(t, gw, DefaultAgentID).(*engine.Engine)
	reviewerEng := mustEnsureAgent(t, gw, "reviewer").(*engine.Engine)
	if hostToolsByAgent[DefaultAgentID] != 5 || hostToolsByAgent["reviewer"] != 5 {
		t.Fatalf("host tool injection = %+v, want main:5 reviewer:5", hostToolsByAgent)
	}
	if !hasGuideByAgent[DefaultAgentID] || !hasGuideByAgent["reviewer"] {
		t.Fatalf("builtin guide injection = %+v, want both true", hasGuideByAgent)
	}
	for id, eng := range map[string]*engine.Engine{DefaultAgentID: mainEng, "reviewer": reviewerEng} {
		for _, it := range eng.SkillItems() {
			if it.Cmd == "hyperbot-guide" {
				t.Errorf("%s SkillItems() must not expose builtin hyperbot-guide", id)
			}
		}
	}

	// 存储归口：两个 Agent 各自 DataDir 下的 session.db / memory.db，业务工作目录保持干净
	for id, dir := range map[string]string{
		DefaultAgentID: agentDir(cfgDir, DefaultAgentID),
		"reviewer":     reviewerData,
	} {
		for _, name := range []string{"session.db", "memory.db"} {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				t.Errorf("agent %s: %s must live in its DataDir: %v", id, name, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".hyperbot")); !os.IsNotExist(err) {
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
	res, err := callHostTool(t, gw, "reviewer", "gateway_list_agents", `{}`)
	if err != nil {
		t.Fatalf("gateway_list_agents through real gateway: %v", err)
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
