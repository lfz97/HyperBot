package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

type sinkRecordEntry struct {
	scope EventScope
	rec   Record
}

type sinkTodoEntry struct {
	scope EventScope
	items []todo.Item
}

type sinkNoticeEntry struct {
	scope  EventScope
	notice Notice
}

type recordingSink struct {
	mu       sync.Mutex
	records  []sinkRecordEntry
	discards []EventScope
	todos    []sinkTodoEntry
	notices  []sinkNoticeEntry
}

func (s *recordingSink) OnRecord(scope EventScope, rec Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, sinkRecordEntry{scope: scope, rec: rec})
}

func (s *recordingSink) OnDiscardDeltas(scope EventScope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.discards = append(s.discards, scope)
}

func (s *recordingSink) OnTodoSnapshot(scope EventScope, items []todo.Item) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.todos = append(s.todos, sinkTodoEntry{scope: scope, items: items})
}

func (s *recordingSink) OnNotice(scope EventScope, n Notice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notices = append(s.notices, sinkNoticeEntry{scope: scope, notice: n})
}

func (s *recordingSink) snapshotRecords() []sinkRecordEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sinkRecordEntry(nil), s.records...)
}

func (s *recordingSink) snapshotDiscards() []EventScope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]EventScope(nil), s.discards...)
}

func (s *recordingSink) snapshotTodos() []sinkTodoEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sinkTodoEntry(nil), s.todos...)
}

func (s *recordingSink) snapshotNotices() []sinkNoticeEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sinkNoticeEntry(nil), s.notices...)
}

type closeTrackRunner struct {
	*fakeManagedRunner
	closes int
}

func (r *closeTrackRunner) Close() error { r.closes++; return nil }

type closeTrackMemory struct {
	memory.Service
	closes int
}

func (m *closeTrackMemory) Close() error { m.closes++; return nil }

func TestShutdownIsIdempotentAndReleasesAllRuntimeAssets(t *testing.T) {
	mcpTS := &fakeToolset{name: "mcp"}
	builtinTS := &fakeToolset{name: "builtin"}
	workerTS := &fakeToolset{name: "worker"}
	r := &closeTrackRunner{fakeManagedRunner: newFakeManagedRunner()}
	mem := &closeTrackMemory{}
	sess := inmemory.NewSessionService()

	e := New()
	rt := e.runtime
	rt.agentRunner = &Agentrunner{Runner: r}
	rt.sessionService = sess
	rt.memoryService = mem
	rt.mcpToolsets = []tool.ToolSet{mcpTS}
	rt.builtinToolsets = []tool.ToolSet{builtinTS}
	rt.workerToolsets = []tool.ToolSet{workerTS}

	e.Shutdown()
	e.Shutdown()

	if r.closes != 1 {
		t.Fatalf("runner Close count = %d, want 1", r.closes)
	}
	if mem.closes != 1 {
		t.Fatalf("memory Close count = %d, want 1", mem.closes)
	}
	if !mcpTS.closed || !builtinTS.closed || !workerTS.closed {
		t.Fatalf("toolsets closed = (%v,%v,%v), want all true", mcpTS.closed, builtinTS.closed, workerTS.closed)
	}
	// 退出路径只关不清：在途回调仍无锁读取这些字段，置 nil 会形成数据竞争
	if e.runtime.agentRunner == nil || e.runtime.sessionService == nil || e.runtime.memoryService == nil {
		t.Fatal("shutdown must keep runtime pointers readable for late callbacks")
	}
	if _, ok := e.runs.begin(context.Background(), "after-shutdown"); ok {
		t.Fatal("new run must be rejected after shutdown")
	}
}

func TestCancelCancelsRunContext(t *testing.T) {
	e := New()
	ar, ok := e.runs.begin(context.Background(), "req-1")
	if !ok {
		t.Fatal("begin failed on idle engine")
	}
	defer e.runs.finish(ar)

	if !e.Cancel("req-1") {
		t.Fatal("Cancel must return true for active request")
	}

	select {
	case <-ar.ctx.Done():
	default:
		t.Fatal("Cancel must cancel the active run context")
	}
}

func TestShutdownWaitsForInflightRun(t *testing.T) {
	e := New()
	e.runtime.agentRunner = &Agentrunner{Runner: newFakeManagedRunner()}
	ar, ok := e.runs.begin(context.Background(), "req-wait")
	if !ok {
		t.Fatal("begin failed on idle engine")
	}
	release := make(chan struct{})
	go func() {
		defer e.runs.finish(ar)
		<-release
	}()

	// 50ms 后才放行 run，Shutdown 必须等到它退出而不是提前关闭运行时
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(release)
	}()

	start := time.Now()
	e.Shutdown()
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
		t.Fatalf("Shutdown returned in %v, want to wait for in-flight run", elapsed)
	}
}

func TestSinkReceivesClonedMessageSnapshot(t *testing.T) {
	e := New()
	sink := &recordingSink{}
	e.SetSink(sink)

	args := []byte(`{"Path":"x"}`)
	index := 1
	extra := map[string]any{"provider": "a"}
	msg := model.Message{
		Role:    model.RoleAssistant,
		Content: "published",
		ToolCalls: []model.ToolCall{{
			ID:          "call-1",
			Index:       &index,
			ExtraFields: extra,
			Function:    model.FunctionDefinitionParam{Name: "read_file", Arguments: args},
		}},
	}
	e.runtime.sink.emitMessage(EventScope{UserID: "u1", SessionID: "s1", RequestID: "r1"}, RecMessage, msg)

	msg.Content = "mutated"
	args[0] = '!'
	index = 9
	extra["provider"] = "b"

	recs := sink.snapshotRecords()
	if len(recs) != 1 || recs[0].scope != (EventScope{UserID: "u1", SessionID: "s1", RequestID: "r1"}) {
		t.Fatalf("records = %+v, want 1 record with matching scope", recs)
	}
	stored := recs[0].rec.Msg
	if stored.Content != "published" {
		t.Fatalf("content = %q, want published snapshot", stored.Content)
	}
	call := stored.ToolCalls[0]
	if string(call.Function.Arguments) != `{"Path":"x"}` {
		t.Fatalf("arguments = %s, want published snapshot", call.Function.Arguments)
	}
	if *call.Index != 1 || call.ExtraFields["provider"] != "a" {
		t.Fatalf("tool call metadata mutated: index=%d extra=%v", *call.Index, call.ExtraFields)
	}
}

func TestEmitChoiceRespectsConfigStreamHotReload(t *testing.T) {
	e := New()
	sink := &recordingSink{}
	e.SetSink(sink)
	e.runtime.config.replace(&config.Config{Model: config.Model{Stream: false}})
	choice := model.Choice{Delta: model.Message{Role: model.RoleAssistant, Content: "chunk"}}
	scope := EventScope{UserID: "u1", SessionID: "s1", RequestID: "req-1"}

	e.emitChoice(scope, choice, true)
	if got := len(sink.snapshotRecords()); got != 0 {
		t.Fatalf("Stream=false must not emit delta records, got %d", got)
	}

	e.runtime.config.replace(&config.Config{Model: config.Model{Stream: true}})
	e.emitChoice(scope, choice, true)
	recs := sink.snapshotRecords()
	if len(recs) != 1 || recs[0].scope != scope || recs[0].rec.Type != RecDelta {
		t.Fatalf("Stream=true after reload must emit delta record for scope, got %+v", recs)
	}
}

func TestStartAndApplyConfigLifecycle(t *testing.T) {
	e := New()
	if _, _, err := e.Start(context.Background(), nil); err == nil {
		t.Fatal("Start with nil config must fail")
	}
	if _, err := e.ApplyConfig(context.Background(), &config.Config{}); !errors.Is(err, ErrEngineNotReady) {
		t.Fatalf("ApplyConfig before Start = %v, want ErrEngineNotReady", err)
	}

	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDir := filepath.Join(cfgDir, "skills")
	dataDir := filepath.Join(cfgDir, "agents", "main")
	cwd := filepath.Join(root, "cwd")
	outDir := filepath.Join(root, "output")
	for _, d := range []string{cfgDir, skillsDir, dataDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	initialCfg := &config.Config{
		AgentID:             "main",
		AgentName:           "HyperBot",
		IncludeBuiltinGuide: true,
		DefaultUserID:       "uid-1",
		Workspace:     cwd,
		DataDir:       dataDir,
		SkillDirs:     []string{skillsDir},
		OutputDir:     outDir,
		AgentPrompt:   "initial role extra",
		Model: config.Model{
			Model:           "claude-opus-4-6",
			BaseURL:         "https://api.example.com",
			APIKey:          "sk-test",
			APIType:         config.APITypeAnthropic,
			AuthHeader:      "Authorization",
			ContextWindow:   200000,
			MaxTokens:       25600,
			ReasoningEffort: "high",
			Vision:          true,
		},
		HttpMcp: []config.HttpMCP{{
			Enabled:  true,
			Name:     "http1",
			Type:     config.Streamable_HTTP,
			Endpoint: "http://127.0.0.1:19999/mcp",
			Headers:  map[string]string{"Authorization": "Bearer secret"},
		}},
	}

	t.Cleanup(e.Shutdown)
	info, _, err := e.Start(context.Background(), initialCfg)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// 注入后修改调用方配置不应污染引擎内部快照
	initialCfg.Model.Model = "mutated-by-caller"
	initialCfg.HttpMcp[0].Headers["Authorization"] = "mutated"
	initialCfg.SkillDirs[0] = "mutated-dir"

	if info.Model != "claude-opus-4-6" || info.ContextWindow != 200000 || !strings.Contains(info.Endpoint, "api.example.com") || info.MCP != 1 || info.CWD != cwd {
		t.Fatalf("unexpected RuntimeInfo: %+v", info)
	}
	if snap := e.runtime.config.snapshot(); snap == nil || snap.Model.Model != "claude-opus-4-6" || snap.HttpMcp[0].Headers["Authorization"] != "Bearer secret" {
		t.Fatalf("Start did not deep-clone config: %+v", snap)
	}
	if snap := e.runtime.config.snapshot(); len(snap.SkillDirs) != 1 || snap.SkillDirs[0] != skillsDir {
		t.Fatalf("Start did not deep-clone SkillDirs: %+v", snap.SkillDirs)
	}
	if e.runtime.worker.Load() == nil {
		t.Fatal("Start must initialize Worker atomically")
	}

	sessBefore := e.runtime.sessionService
	memBefore := e.runtime.memoryService
	if sessBefore == nil || memBefore == nil {
		t.Fatal("sessionService and memoryService must be initialized after Start")
	}

	if _, err := e.ApplyConfig(context.Background(), nil); err == nil {
		t.Fatal("ApplyConfig with nil config must fail")
	}

	// 新增用户技能并通过 ApplyConfig 热更新模型、AgentPrompt 与 MCP
	skillDir := filepath.Join(skillsDir, "ops-check")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: ops-check\ndescription: check ops\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	updatedCfg := &config.Config{
		AgentID:             "main",
		AgentName:           "HyperBot",
		IncludeBuiltinGuide: true,
		DefaultUserID:       "uid-1",
		Workspace:     cwd,
		DataDir:       dataDir,
		SkillDirs:     []string{skillsDir},
		OutputDir:     outDir,
		AgentPrompt:   "updated role extra",
		Model: config.Model{
			Model:         "gpt-4o",
			BaseURL:       "https://api.openai.com/v1",
			APIKey:        "sk-updated",
			APIType:       config.APITypeOpenAI,
			ContextWindow: 128000,
			MaxTokens:     16384,
		},
	}
	refreshedInfo, err := e.ApplyConfig(context.Background(), updatedCfg)
	if err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	if refreshedInfo.Model != "gpt-4o" || refreshedInfo.ContextWindow != 128000 ||
		!strings.Contains(refreshedInfo.Endpoint, "api.openai.com") ||
		refreshedInfo.MCP != 0 || refreshedInfo.Skills != 1 {
		t.Fatalf("unexpected refreshed RuntimeInfo: %+v", refreshedInfo)
	}
	if e.runtime.sessionService != sessBefore || e.runtime.memoryService != memBefore {
		t.Fatal("ApplyConfig must preserve existing sessionService and memoryService")
	}
	sysPrompt, _ := e.runtime.promptsSnapshot()
	if !strings.Contains(sysPrompt, "updated role extra") {
		t.Fatalf("ApplyConfig did not refresh AgentPrompt in systemPrompt")
	}
}

func TestBuildGenerationConfigAnthropicThinking(t *testing.T) {
	antWithEffort := buildGenerationConfig(config.Model{
		APIType:         config.APITypeAnthropic,
		MaxTokens:       16000,
		ReasoningEffort: "high",
	})
	if antWithEffort.ReasoningEffort == nil || *antWithEffort.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %v, want high", antWithEffort.ReasoningEffort)
	}
	if antWithEffort.ThinkingEnabled == nil || !*antWithEffort.ThinkingEnabled {
		t.Fatalf("Anthropic with ReasoningEffort must enable ThinkingEnabled, got %v", antWithEffort.ThinkingEnabled)
	}

	antEmptyEffort := buildGenerationConfig(config.Model{
		APIType:         config.APITypeAnthropic,
		MaxTokens:       16000,
		ReasoningEffort: "",
	})
	if antEmptyEffort.ReasoningEffort != nil || antEmptyEffort.ThinkingEnabled != nil {
		t.Fatalf("empty ReasoningEffort must leave ThinkingEnabled nil, got effort=%v thinking=%v",
			antEmptyEffort.ReasoningEffort, antEmptyEffort.ThinkingEnabled)
	}

	openaiWithEffort := buildGenerationConfig(config.Model{
		APIType:         config.APITypeOpenAI,
		MaxTokens:       16000,
		ReasoningEffort: "high",
	})
	if openaiWithEffort.ReasoningEffort == nil || *openaiWithEffort.ReasoningEffort != "high" {
		t.Fatalf("openai ReasoningEffort = %v, want high", openaiWithEffort.ReasoningEffort)
	}
	if openaiWithEffort.ThinkingEnabled != nil {
		t.Fatalf("openai should not set ThinkingEnabled, got %v", *openaiWithEffort.ThinkingEnabled)
	}
}

func TestConcurrentApplyConfigRefreshAndAgentBuildIsRaceFree(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDir := filepath.Join(cfgDir, "skills")
	demoSkillDir := filepath.Join(skillsDir, "demo")
	dataDir := filepath.Join(cfgDir, "agents", "main")
	cwd := filepath.Join(root, "cwd")
	for _, d := range []string{cfgDir, demoSkillDir, dataDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	skillMD := "---\nname: demo\ndescription: demo skill\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(demoSkillDir, "SKILL.md"), []byte(skillMD), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		AgentID:             "main",
		AgentName:           "HyperBot",
		IncludeBuiltinGuide: true,
		DefaultUserID:       "uid-race",
		Workspace:     cwd,
		DataDir:       dataDir,
		SkillDirs:     []string{skillsDir},
		OutputDir:     filepath.Join(root, "output"),
		Model: config.Model{
			Model:         "deepseek-chat",
			BaseURL:       "https://api.deepseek.com",
			APIKey:        "sk-race",
			APIType:       config.APITypeOpenAI,
			ContextWindow: 64000,
			MaxTokens:     16384,
		},
		HttpMcp: []config.HttpMCP{{
			Name:     "http1",
			Enabled:  true,
			Type:     config.Streamable_HTTP,
			Endpoint: "http://127.0.0.1:19999/mcp",
		}},
	}

	e := New()
	if _, _, err := e.Start(context.Background(), cfg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(e.Shutdown)

	const workers = 6
	const iters = 8
	errs := make(chan error, workers*iters*5)
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				if id%2 == 0 {
					if _, err := e.ApplyConfig(context.Background(), cfg); err != nil {
						errs <- err
						return
					}
				} else if err := e.runtime.refreshSkills(context.Background()); err != nil {
					errs <- err
					return
				}
				if _, err := e.runtime.initMainAgent(); err != nil {
					errs <- err
					return
				}
				info := e.StartupInfo()
				if info.MCP != 1 || info.Skills != 1 {
					errs <- errors.New("unexpected runtimeInfo counts during concurrent refresh")
					return
				}
				if items := e.SkillItems(); len(items) != 1 {
					errs <- errors.New("unexpected skillItems count during concurrent refresh")
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent refresh/build error: %v", err)
	}
}
