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

type closeTrackToolset struct {
	name   string
	closed bool
}

func (f *closeTrackToolset) Tools(context.Context) []tool.Tool { return nil }
func (f *closeTrackToolset) Close() error                      { f.closed = true; return nil }
func (f *closeTrackToolset) Name() string                      { return f.name }

func TestShutdownIsIdempotentAndReleasesAllRuntimeAssets(t *testing.T) {
	mcpTS := &closeTrackToolset{name: "mcp"}
	builtinTS := &closeTrackToolset{name: "builtin"}
	workerTS := &closeTrackToolset{name: "worker"}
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

func TestStartLifecycleAndImmutableConfig(t *testing.T) {
	e := New()
	if _, _, err := e.Start(context.Background(), nil); err == nil {
		t.Fatal("Start with nil config must fail")
	}
	if info := e.StartupInfo(); info.Model != "" || e.SkillItems() != nil {
		t.Fatalf("unstarted engine must report zero StartupInfo/SkillItems, got (%+v, %+v)", info, e.SkillItems())
	}

	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDir := filepath.Join(cfgDir, "skills")
	skillDir := filepath.Join(skillsDir, "ops-check")
	dataDir := filepath.Join(cfgDir, "agents", "main")
	cwd := filepath.Join(root, "cwd")
	outDir := filepath.Join(root, "output")
	for _, d := range []string{cfgDir, skillDir, dataDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: ops-check\ndescription: check ops\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	initialCfg := &config.Config{
		AgentID:     "main",
		AgentName:   "HyperBot",
		Workspace:   cwd,
		DataDir:     dataDir,
		SkillDirs:   []string{skillsDir},
		OutputDir:    outDir,
		AgentPrompt:  "initial role extra",
		WorkerPrompt: "worker domain consensus {{NAME}}",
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

	if info.Model != "claude-opus-4-6" || info.ContextWindow != 200000 || !strings.Contains(info.Endpoint, "api.example.com") || info.MCP != 1 || info.Skills != 1 || info.CWD != cwd {
		t.Fatalf("unexpected RuntimeInfo: %+v", info)
	}
	if snap := e.runtime.config.snapshot(); snap == nil || snap.Model.Model != "claude-opus-4-6" || snap.HttpMcp[0].Headers["Authorization"] != "Bearer secret" {
		t.Fatalf("Start did not deep-clone config: %+v", snap)
	}
	if snap := e.runtime.config.snapshot(); len(snap.SkillDirs) != 1 || snap.SkillDirs[0] != skillsDir {
		t.Fatalf("Start did not deep-clone SkillDirs: %+v", snap.SkillDirs)
	}
	if e.runtime.mainAgent.Load() == nil || e.runtime.worker.Load() == nil {
		t.Fatalf("Start must initialize both mainAgent (%v) and worker (%v)", e.runtime.mainAgent.Load(), e.runtime.worker.Load())
	}
	if e.runtime.sessionService == nil || e.runtime.memoryService == nil {
		t.Fatal("sessionService and memoryService must be initialized after Start")
	}
	if !strings.Contains(e.runtime.systemPrompt, "initial role extra") {
		t.Fatalf("Start did not prepend AgentPrompt in systemPrompt")
	}
	if strings.Contains(e.runtime.systemPrompt, "worker domain consensus") {
		t.Fatalf("WorkerPrompt must not leak into main systemPrompt")
	}
	if !strings.HasSuffix(e.runtime.workerPrompt, "\n\nworker domain consensus {{NAME}}") {
		t.Fatalf("Start did not append WorkerPrompt verbatim to workerPrompt:\n%s", e.runtime.workerPrompt)
	}
	if _, _, err := e.Start(context.Background(), initialCfg); err == nil {
		t.Fatal("second Start on an already started engine must fail")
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

func TestConcurrentReadsOnImmutableEngineAreRaceFree(t *testing.T) {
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
		AgentID:   "main",
		AgentName: "HyperBot",
		Workspace: cwd,
		DataDir:   dataDir,
		SkillDirs: []string{skillsDir},
		OutputDir: filepath.Join(root, "output"),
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
	const iters = 16
	errs := make(chan error, workers*iters*2)
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				info := e.StartupInfo()
				if info.MCP != 1 || info.Skills != 1 {
					errs <- errors.New("unexpected runtimeInfo counts during concurrent reads")
					return
				}
				if items := e.SkillItems(); len(items) != 1 {
					errs <- errors.New("unexpected skillItems count during concurrent reads")
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent read error: %v", err)
	}
}

func TestUpdateModelHotSwapsAgentsWithoutRebuildingInfrastructure(t *testing.T) {
	e := New()
	if _, err := e.UpdateModel(config.Model{Model: "x", APIType: config.APITypeOpenAI}); !errors.Is(err, ErrEngineNotReady) {
		t.Fatalf("UpdateModel before Start = %v, want ErrEngineNotReady", err)
	}

	root := t.TempDir()
	dataDir := filepath.Join(root, "agents", "main")
	cwd := filepath.Join(root, "cwd")
	for _, d := range []string{dataDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	initialCfg := &config.Config{
		AgentID:   "main",
		AgentName: "HyperBot",
		Workspace: cwd,
		DataDir:   dataDir,
		OutputDir: filepath.Join(root, "output"),
		Model: config.Model{
			Model:         "deepseek-reasoner",
			BaseURL:       "https://api.deepseek.com",
			APIKey:        "sk-old",
			APIType:       config.APITypeOpenAI,
			ContextWindow: 1000000,
			MaxTokens:     25600,
			Vision:        false,
		},
		HttpMcp: []config.HttpMCP{{
			Name:     "http1",
			Enabled:  true,
			Type:     config.Streamable_HTTP,
			Endpoint: "http://127.0.0.1:19999/mcp",
		}},
	}
	if _, _, err := e.Start(context.Background(), initialCfg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(e.Shutdown)

	// 记录基础设施实例与初代 LLMAgent 指针，确认热换只换 LLMAgent 不动 Runner/MCP/DB/localexec/tasks。
	origRunner := e.runtime.agentRunner
	origSess := e.runtime.sessionService
	origMem := e.runtime.memoryService
	origTasks := e.runtime.tasks
	origMCP := e.runtime.mcpToolsets[0]
	origLocalExec := e.runtime.builtinToolsets[0]
	origMain := e.runtime.mainAgent.Load()
	origWorker := e.runtime.worker.Load()

	// 1. 非法协议更新必须失败且零副作用：旧模型与旧 Agent 保持原样。
	if _, err := e.UpdateModel(config.Model{Model: "bad", APIType: "bogus"}); err == nil {
		t.Fatal("UpdateModel with unsupported APIType must fail")
	}
	if e.runtime.mainAgent.Load() != origMain || e.runtime.worker.Load() != origWorker {
		t.Fatal("failed UpdateModel must not replace mainAgent or worker")
	}
	if got := e.StartupInfo().Model; got != "deepseek-reasoner" {
		t.Fatalf("failed UpdateModel mutated StartupInfo.Model = %q", got)
	}

	// 2. 合法模型更新（切协议 + 开 Vision + 改 ContextWindow）：重建一对 LLMAgent，基础设施原样复用。
	maxImg := 42
	nextModel := config.Model{
		Model:           "claude-sonnet-4-6",
		BaseURL:         "https://api.anthropic.com",
		APIKey:          "sk-ant",
		APIType:         config.APITypeAnthropic,
		ContextWindow:   200000,
		MaxTokens:       16000,
		ReasoningEffort: "high",
		Vision:          true,
		MaxViewImages:   &maxImg,
	}
	info, err := e.UpdateModel(nextModel)
	if err != nil {
		t.Fatalf("UpdateModel: %v", err)
	}
	// 写后篡改调用方指针不应污染内部快照
	maxImg = 999

	if info.Model != "claude-sonnet-4-6" || info.ContextWindow != 200000 || info.Endpoint != "api.anthropic.com" {
		t.Fatalf("StartupInfo after UpdateModel = %+v", info)
	}
	if e.runtime.mainAgent.Load() == origMain || e.runtime.worker.Load() == origWorker {
		t.Fatal("UpdateModel must publish fresh mainAgent and worker instances")
	}
	if e.runtime.agentRunner != origRunner || e.runtime.sessionService != origSess ||
		e.runtime.memoryService != origMem || e.runtime.tasks != origTasks ||
		e.runtime.mcpToolsets[0] != origMCP || e.runtime.builtinToolsets[0] != origLocalExec {
		t.Fatal("UpdateModel must preserve Runner, SQLite, tasks, MCP, and localexec instances")
	}
	if got := e.runtime.config.snapshot().Model.MaxViewImagesLimit(); got != 42 {
		t.Fatalf("MaxViewImagesLimit after UpdateModel = %d, want 42 (deep-cloned)", got)
	}

	// Vision=true 后新主 Agent 必须挂上 view_image 工具，Worker 依然不挂。
	hasTool := func(tools []tool.Tool, name string) bool {
		for _, tl := range tools {
			if tl != nil && tl.Declaration() != nil && tl.Declaration().Name == name {
				return true
			}
		}
		return false
	}
	if !hasTool(e.runtime.mainAgent.Load().Tools(), "view_image") {
		t.Fatal("mainAgent must expose view_image after UpdateModel(Vision=true)")
	}
	if hasTool(e.runtime.worker.Load().Tools(), "view_image") {
		t.Fatal("worker must not expose view_image even when Vision=true")
	}
}
