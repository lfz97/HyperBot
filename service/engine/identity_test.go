package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"HyperBot/service/engine/config"
	s "HyperBot/service/engine/session"
	"HyperBot/service/engine/tools/functions"
	"HyperBot/service/layout"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sqlitesession "trpc.group/trpc-go/trpc-agent-go/session/sqlite"
)

// newIdentityTestEngine 启动一个真实 SQLite 后端的引擎，用于验证存储归口与主键稳定性。
func newIdentityTestEngine(t *testing.T, agentName string, skillDirs []string, opts ...Option) (*Engine, string, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, layout.AgentsFolder, "main")
	ws := filepath.Join(root, "workspace")
	for _, d := range []string{dataDir, ws} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{
		AgentID:   "main",
		AgentName: agentName,
		WorkDir:   ws,
		DataDir:   dataDir,
		SkillDirs: skillDirs,
		OutputDir: filepath.Join(root, "output"),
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

	for _, name := range []string{layout.SessionDBFile, layout.MemoryDBFile} {
		if _, err := os.Stat(filepath.Join(dataDir, name)); err != nil {
			t.Errorf("%s must be created under DataDir: %v", name, err)
		}
	}
	// 业务工作目录不得再被写入 .hyperbot/
	if _, err := os.Stat(layout.DefaultHome(ws).Dir()); !os.IsNotExist(err) {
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

	metas, err := e.ListSessions(ctx, "uid-1")
	if err != nil || len(metas) != 1 || metas[0].ID != "chat-1" {
		t.Fatalf("ListSessions before rename = (%+v, %v), want one chat-1", metas, err)
	}
	if metas[0].Workspace != e.runtime.workDir {
		t.Fatalf("SessionMeta.Workspace = %q, want %q", metas[0].Workspace, e.runtime.workDir)
	}

	// 改展示名重载（重建新 Engine）：存储主键仍是 agentID，历史必须照常可见
	renamed := e.runtime.config.Load().Clone()
	renamed.AgentName = "代码审查员"
	e.Shutdown()
	e2 := New()
	if _, _, err := e2.Start(ctx, renamed); err != nil {
		t.Fatalf("Start renamed: %v", err)
	}
	t.Cleanup(e2.Shutdown)
	if got := e2.runtime.displayName(); got != "代码审查员" {
		t.Fatalf("displayName = %q, want the renamed value", got)
	}
	metas, err = e2.ListSessions(ctx, "uid-1")
	if err != nil || len(metas) != 1 || metas[0].ID != "chat-1" {
		t.Fatalf("ListSessions after rename = (%+v, %v), want history preserved", metas, err)
	}
	if _, err := e2.LoadSession(ctx, "uid-1", "chat-1"); err != nil {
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
	if got := sessionWorkspace(mainSess); got != ws {
		t.Fatalf("CreateSession(main) workspace = %q, want %q", got, ws)
	}

	workerKey := session.Key{AppName: "main", UserID: "uid-1", SessionID: "worker-child"}
	workerSess, err := e.runtime.sessionService.CreateSession(ctx, workerKey, session.StateMap{})
	if err != nil {
		t.Fatalf("CreateSession(worker): %v", err)
	}
	e.runtime.tagInvocationWorker(ctx, agent.NewInvocation(
		agent.WithInvocationAgent(llmagent.New(workerAgentName)),
		agent.WithInvocationSession(workerSess),
	))
	if !isWorkerSession(workerSess) {
		t.Fatal("worker session must satisfy isWorkerSession")
	}

	metas, err := e.ListSessions(ctx, "uid-1")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(metas) != 1 || metas[0].ID != "main-chat" || metas[0].Workspace != ws {
		t.Fatalf("ListSessions = %+v, want only main-chat with workspace %q", metas, ws)
	}
}

func TestWorkspaceSessionServiceDecorator(t *testing.T) {
	e, _, ws := newIdentityTestEngine(t, "HyperBot", nil)
	ctx := context.Background()

	// 1. SQLite 会话服务经具体指针嵌入包装后应保留全部导出方法（零方法裁剪），且不虚报 StateInitializationService。
	if got, want := reflect.TypeOf(e.runtime.sessionService).NumMethod(), reflect.TypeOf((*sqlitesession.Service)(nil)).NumMethod(); got != want {
		t.Errorf("wrapped SQLite NumMethod() = %d, want %d (must expose every underlying method)", got, want)
	}
	if _, ok := e.runtime.sessionService.(session.TrackService); !ok {
		t.Error("wrapped SQLite sessionService must preserve session.TrackService")
	}
	if _, ok := e.runtime.sessionService.(session.WindowService); !ok {
		t.Error("wrapped SQLite sessionService must preserve session.WindowService")
	}
	if _, ok := e.runtime.sessionService.(session.StateInitializationService); ok {
		t.Error("wrapped SQLite sessionService must not claim session.StateInitializationService")
	}

	// 2. nil state 与非 nil state 创建会话均自动注入 workspace，且绝不修改调用方传入的 map。
	nilSess, err := e.runtime.sessionService.CreateSession(ctx, session.Key{
		AppName: "main", UserID: "uid-1", SessionID: "nil-state",
	}, nil)
	if err != nil {
		t.Fatalf("CreateSession(nil): %v", err)
	}
	if got := sessionWorkspace(nilSess); got != ws {
		t.Errorf("CreateSession(nil) workspace = %q, want %q", got, ws)
	}

	callerState := session.StateMap{"other": []byte("v")}
	mapSess, err := e.runtime.sessionService.CreateSession(ctx, session.Key{
		AppName: "main", UserID: "uid-1", SessionID: "map-state",
	}, callerState)
	if err != nil {
		t.Fatalf("CreateSession(map): %v", err)
	}
	if got := sessionWorkspace(mapSess); got != ws {
		t.Errorf("CreateSession(map) workspace = %q, want %q", got, ws)
	}
	if got, _ := mapSess.GetState("other"); string(got) != "v" {
		t.Errorf("caller key 'other' = %q, want 'v'", got)
	}
	if _, mutated := callerState[sessionStateWorkspace]; mutated {
		t.Error("CreateSession must not mutate caller StateMap")
	}

	// 3. 调用方显式传入 hyperbot:workspace 时予以保留。
	customSess, err := e.runtime.sessionService.CreateSession(ctx, session.Key{
		AppName: "main", UserID: "uid-1", SessionID: "custom-ws",
	}, session.StateMap{
		sessionStateWorkspace: []byte("/custom/ws"),
	})
	if err != nil {
		t.Fatalf("CreateSession(custom): %v", err)
	}
	if got := sessionWorkspace(customSess); got != "/custom/ws" {
		t.Errorf("CreateSession(custom) workspace = %q, want %q", got, "/custom/ws")
	}

	// 4. 空 workspace 传参直接返回原服务，不注入标签。
	rawMem := s.NewMemorySessionService(nil)
	t.Cleanup(func() { _ = rawMem.Close() })
	unwrapped := wrapWorkspaceSessionService(rawMem, "   ")
	if unwrapped != rawMem {
		t.Error("wrapWorkspaceSessionService with empty workspace must return base unchanged")
	}
	untaggedSess, err := unwrapped.CreateSession(ctx, session.Key{
		AppName: "main", UserID: "uid-1", SessionID: "no-ws",
	}, session.StateMap{})
	if err != nil {
		t.Fatalf("unwrapped.CreateSession: %v", err)
	}
	if got := sessionWorkspace(untaggedSess); got != "" {
		t.Errorf("unwrapped session workspace = %q, want empty", got)
	}

	// 5. 内存会话服务包装后应完整保留全部导出方法及可选扩展接口。
	memSvc := s.NewMemorySessionService(nil)
	t.Cleanup(func() { _ = memSvc.Close() })
	wrappedMem := wrapWorkspaceSessionService(memSvc, ws)
	if got, want := reflect.TypeOf(wrappedMem).NumMethod(), reflect.TypeOf(memSvc).NumMethod(); got != want {
		t.Errorf("wrapped inmemory NumMethod() = %d, want %d (must expose every underlying method)", got, want)
	}
	if _, ok := wrappedMem.(session.TrackService); !ok {
		t.Error("wrapped inmemory sessionService must preserve session.TrackService")
	}
	if _, ok := wrappedMem.(session.WindowService); !ok {
		t.Error("wrapped inmemory sessionService must preserve session.WindowService")
	}
	if _, ok := wrappedMem.(session.StateInitializationService); !ok {
		t.Error("wrapped inmemory sessionService must preserve session.StateInitializationService")
	}
	memSess, err := wrappedMem.CreateSession(ctx, session.Key{
		AppName: "main", UserID: "uid-1", SessionID: "mem-ws",
	}, nil)
	if err != nil {
		t.Fatalf("wrappedMem.CreateSession: %v", err)
	}
	if got := sessionWorkspace(memSess); got != ws {
		t.Errorf("wrappedMem session workspace = %q, want %q", got, ws)
	}
}

func TestStartupInfoCountsHostTools(t *testing.T) {
	baseEng, _, _ := newIdentityTestEngine(t, "HyperBot", nil)
	hostEng, _, _ := newIdentityTestEngine(t, "HyperBot", nil, WithHostTools(functions.GetTodoTools()...))

	if got, want := hostEng.StartupInfo().Tools, baseEng.StartupInfo().Tools+1; got != want {
		t.Fatalf("StartupInfo().Tools with 1 host tool = %d, want %d", got, want)
	}
}
