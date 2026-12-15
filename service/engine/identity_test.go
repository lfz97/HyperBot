package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"HyperBot/service/engine/config"
	functionTools "HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// newIdentityTestEngine 启动一个真实 SQLite 后端的引擎，用于验证存储归口与主键稳定性。
func newIdentityTestEngine(t *testing.T, agentName string, skillDirs []string, opts ...Option) (*Engine, string, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "agents", "main")
	ws := filepath.Join(root, "workspace")
	for _, d := range []string{dataDir, ws} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{
		AgentID:             "main",
		AgentName:           agentName,
		IncludeBuiltinGuide: true,
		DefaultUserID:       "uid-1",
		Workspace:           ws,
		DataDir:             dataDir,
		SkillDirs:           skillDirs,
		OutputDir:           filepath.Join(root, "output"),
		Model: config.Model{
			Model:         "deepseek-chat",
			BaseURL:       "https://api.deepseek.com",
			APIKey:        "sk-test",
			APIType:       config.APITypeOpenAI,
			ContextWindow: 64000,
			MaxTokens:     16384,
		},
	}
	e := New(opts...)
	if _, _, err := e.Start(context.Background(), cfg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(e.Shutdown)
	return e, dataDir, ws
}

func TestSessionAndMemoryDBLiveInDataDir(t *testing.T) {
	e, dataDir, ws := newIdentityTestEngine(t, "HyperBot", nil)

	for _, name := range []string{sessionDBFileName, memoryDBFileName} {
		if _, err := os.Stat(filepath.Join(dataDir, name)); err != nil {
			t.Errorf("%s must be created under DataDir: %v", name, err)
		}
	}
	// 业务工作目录不得再被写入 .hyperbot/
	if _, err := os.Stat(filepath.Join(ws, ".hyperbot")); !os.IsNotExist(err) {
		t.Errorf("workspace must stay clean, stat err = %v", err)
	}
	if e.runtime.sessionService == nil {
		t.Fatal("sessionService must be initialized")
	}
}

func TestRenameAgentKeepsSessionHistory(t *testing.T) {
	e, _, _ := newIdentityTestEngine(t, "HyperBot", nil)
	ctx := context.Background()

	key := session.Key{AppName: "main", UserID: "uid-1", SessionID: "chat-1"}
	if _, err := e.runtime.sessionService.CreateSession(ctx, key, session.StateMap{}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	e.runtime.tagSessionWorkspace(ctx, key)

	metas, err := e.ListSessions(ctx, "uid-1")
	if err != nil || len(metas) != 1 || metas[0].ID != "chat-1" {
		t.Fatalf("ListSessions before rename = (%+v, %v), want one chat-1", metas, err)
	}
	if metas[0].Workspace != e.runtime.workspace {
		t.Fatalf("SessionMeta.Workspace = %q, want %q", metas[0].Workspace, e.runtime.workspace)
	}

	// 改展示名后热应用：存储主键仍是 agentID，历史必须照常可见
	renamed := e.runtime.config.snapshot().Clone()
	renamed.AgentName = "代码审查员"
	if _, err := e.ApplyConfig(ctx, renamed); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	if got := e.runtime.displayName(); got != "代码审查员" {
		t.Fatalf("displayName = %q, want the renamed value", got)
	}
	metas, err = e.ListSessions(ctx, "uid-1")
	if err != nil || len(metas) != 1 || metas[0].ID != "chat-1" {
		t.Fatalf("ListSessions after rename = (%+v, %v), want history preserved", metas, err)
	}
	if _, err := e.LoadSession(ctx, "uid-1", "chat-1"); err != nil {
		t.Fatalf("LoadSession after rename: %v", err)
	}
}

func TestStartGoalTagsWorkspace(t *testing.T) {
	e, _, ws := newIdentityTestEngine(t, "HyperBot", nil)
	ctx := context.Background()

	if err := e.StartGoal(ctx, "uid-1", "goal-chat", "ship it"); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	metas, err := e.ListSessions(ctx, "uid-1")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	var found bool
	for _, m := range metas {
		if m.ID == "goal-chat" {
			found = true
			if m.Workspace != ws {
				t.Errorf("goal-created session Workspace = %q, want %q", m.Workspace, ws)
			}
		}
	}
	if !found {
		t.Fatal("goal-created session must be listed")
	}
}

func TestSkillDirsPrivateOverridesGlobal(t *testing.T) {
	root := t.TempDir()
	private := filepath.Join(root, "private")
	global := filepath.Join(root, "global")
	for _, dir := range []string{private, global} {
		if err := os.MkdirAll(filepath.Join(dir, "shared-name"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeSkill := func(dir, body string) {
		t.Helper()
		md := "---\nname: shared-name\ndescription: " + body + "\n---\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, "shared-name", "SKILL.md"), []byte(md), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSkill(private, "private wins")
	writeSkill(global, "global loses")
	if err := os.MkdirAll(filepath.Join(global, "global-only"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(global, "global-only", "SKILL.md"),
		[]byte("---\nname: global-only\ndescription: only global\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	e, _, _ := newIdentityTestEngine(t, "HyperBot", []string{private, global})
	items := e.SkillItems()
	byCmd := make(map[string]string, len(items))
	for _, it := range items {
		byCmd[it.Cmd] = it.Desc
	}
	if byCmd["shared-name"] != "private wins" {
		t.Errorf("shared-name desc = %q, want the private directory to win", byCmd["shared-name"])
	}
	if _, ok := byCmd["global-only"]; !ok {
		t.Error("global-only skill must still be visible")
	}
}

func TestWorkerSessionsExcludedFromListSessions(t *testing.T) {
	e, _, ws := newIdentityTestEngine(t, "HyperBot", nil)
	ctx := context.Background()

	mainKey := session.Key{AppName: "main", UserID: "uid-1", SessionID: "main-chat"}
	mainSess, err := e.runtime.sessionService.CreateSession(ctx, mainKey, session.StateMap{})
	if err != nil {
		t.Fatalf("CreateSession(main): %v", err)
	}
	e.runtime.tagInvocationWorkspace(ctx, agent.NewInvocation(
		agent.WithInvocationAgent(llmagent.New("main")),
		agent.WithInvocationSession(mainSess),
	))

	workerKey := session.Key{AppName: "main", UserID: "uid-1", SessionID: "worker-child"}
	workerSess, err := e.runtime.sessionService.CreateSession(ctx, workerKey, session.StateMap{})
	if err != nil {
		t.Fatalf("CreateSession(worker): %v", err)
	}
	e.runtime.tagInvocationWorker(ctx, agent.NewInvocation(
		agent.WithInvocationAgent(llmagent.New(workerAgentName)),
		agent.WithInvocationSession(workerSess),
	))
	if got := sessionWorkspace(workerSess); got != "" {
		t.Fatalf("worker session must not carry workspace tag, got %q", got)
	}

	metas, err := e.ListSessions(ctx, "uid-1")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(metas) != 1 || metas[0].ID != "main-chat" || metas[0].Workspace != ws {
		t.Fatalf("ListSessions = %+v, want only main-chat with workspace %q", metas, ws)
	}
}

func TestStartupInfoCountsHostTools(t *testing.T) {
	baseEng, _, _ := newIdentityTestEngine(t, "HyperBot", nil)
	hostEng, _, _ := newIdentityTestEngine(t, "HyperBot", nil, WithHostTools(functionTools.GetTodoTools()...))

	if got, want := hostEng.StartupInfo().Tools, baseEng.StartupInfo().Tools+1; got != want {
		t.Fatalf("StartupInfo().Tools with 1 host tool = %d, want %d", got, want)
	}
}
