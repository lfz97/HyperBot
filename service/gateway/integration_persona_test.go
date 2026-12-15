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

// TestRealEnginePersonaAndAdminIsolation 用真实 Engine（非桩）验证 Phase 2 的端到端装配：
// 人设分层、admin 隔离、存储归口、技能优先级与改名不丢历史。不触发任何模型网络调用。
func TestRealEnginePersonaAndAdminIsolation(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	repo := filepath.Join(root, "repo")
	for _, d := range []string{cfgDir, repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := DefaultGatewayConfig("uid-integration")
	m := cfg.Models[DefaultModelPreset]
	m.Model = "deepseek-chat"
	m.APIKey = "sk-integration"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents.Items["reviewer"] = AgentConfig{
		Name:      "Reviewer",
		Model:     DefaultModelPreset,
		Workspace: repo,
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

	reviewerData := filepath.Join(cfgDir, "agents", "reviewer")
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
		WorkDir:    filepath.Join(root, "ws"),
		OutputDir:  filepath.Join(root, "output"),
		LogFile:    DefaultLogFile,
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
		t.Fatal("admin main must receive the host management context")
	}
	if !strings.Contains(reviewerCfg.AgentPrompt, "meticulous Go reviewer") ||
		!strings.Contains(reviewerCfg.AgentPrompt, "concise Chinese replies") {
		t.Fatalf("reviewer must get its SOUL.md and the global USER.md:\n%s", reviewerCfg.AgentPrompt)
	}
	for _, hostConcept := range []string{"# Host Management Context", DefaultConfigFile, DefaultLogFile} {
		if strings.Contains(reviewerCfg.AgentPrompt, hostConcept) {
			t.Errorf("non-admin reviewer must not see host concept %q", hostConcept)
		}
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
	if hostToolsByAgent[DefaultAgentID] != 5 || hostToolsByAgent["reviewer"] != 0 {
		t.Fatalf("host tool injection = %+v, want main:5 reviewer:0", hostToolsByAgent)
	}
	if !hasGuideByAgent[DefaultAgentID] || hasGuideByAgent["reviewer"] {
		t.Fatalf("builtin guide injection = %+v, want main:true reviewer:false", hasGuideByAgent)
	}

	mainEng := gw.engineFor(DefaultAgentID).(*engine.Engine)
	reviewerEng := gw.engineFor("reviewer").(*engine.Engine)
	for id, eng := range map[string]*engine.Engine{DefaultAgentID: mainEng, "reviewer": reviewerEng} {
		for _, it := range eng.SkillItems() {
			if it.Cmd == "hyperbot-guide" {
				t.Errorf("%s SkillItems() must not expose builtin hyperbot-guide", id)
			}
		}
	}

	// 存储归口：两个 Agent 各自 DataDir 下的 session.db / memory.db，业务工作目录保持干净
	for id, dir := range map[string]string{
		DefaultAgentID: filepath.Join(cfgDir, "agents", DefaultAgentID),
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
	res, err := callAdminTool(t, gw, DefaultAgentID, "gateway_list_agents", `{}`)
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

	// 改展示名热应用后，真实引擎的会话历史仍按 agentID 可查，且带 workspace 标签
	ctx := context.Background()
	if err := reviewerEng.StartGoal(ctx, "uid-integration", "rev-chat", "review the diff"); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	renamed := store.Snapshot()
	ag := renamed.Agents.Items["reviewer"]
	ag.Name = "代码审查员"
	renamed.Agents.Items["reviewer"] = ag
	if err := gw.ApplyGatewayConfig(ctx, renamed); err != nil {
		t.Fatalf("ApplyGatewayConfig: %v", err)
	}
	if gw.engineFor("reviewer") != reviewerEng {
		t.Fatal("a display-name change must hot-apply, not rebuild the instance")
	}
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
