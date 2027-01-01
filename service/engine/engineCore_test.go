package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets"
	"HyperBot/service/layout"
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
	builtinTS := &closeTrackToolset{name: "builtin"}
	workerTS := &closeTrackToolset{name: "worker"}
	r := &closeTrackRunner{fakeManagedRunner: newFakeManagedRunner()}
	mem := &closeTrackMemory{}
	sess := inmemory.NewSessionService()

	e := New()
	rt := e.runtime
	rt.agentRunner = r
	rt.sessionService = sess
	rt.memoryService = mem
	rt.mainToolSets = []tool.ToolSet{builtinTS}
	rt.workerToolSets = []tool.ToolSet{workerTS}

	e.Shutdown()
	e.Shutdown()

	if r.closes != 1 {
		t.Fatalf("runner Close count = %d, want 1", r.closes)
	}
	if mem.closes != 1 {
		t.Fatalf("memory Close count = %d, want 1", mem.closes)
	}
	if builtinTS.closed || workerTS.closed {
		t.Fatalf("Engine.Shutdown must not close externally managed toolsets: (%v,%v)", builtinTS.closed, workerTS.closed)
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
	e.runtime.agentRunner = newFakeManagedRunner()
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
	e.runtime.config.Store(&config.Config{Model: config.Model{Stream: false}})
	choice := model.Choice{Delta: model.Message{Role: model.RoleAssistant, Content: "chunk"}}
	scope := EventScope{UserID: "u1", SessionID: "s1", RequestID: "req-1"}

	e.emitChoice(scope, choice, true)
	if got := len(sink.snapshotRecords()); got != 0 {
		t.Fatalf("Stream=false must not emit delta records, got %d", got)
	}

	e.runtime.config.Store(&config.Config{Model: config.Model{Stream: true}})
	e.emitChoice(scope, choice, true)
	recs := sink.snapshotRecords()
	if len(recs) != 1 || recs[0].scope != scope || recs[0].rec.Type != RecDelta {
		t.Fatalf("Stream=true after reload must emit delta record for scope, got %+v", recs)
	}
}

func TestStartLifecycleAndImmutableConfig(t *testing.T) {
	servers := []string{"http1"}
	brokerTools := toolsets.MCPBrokerTools([]toolsets.NamedMCP{{
		ID:     "http1",
		Config: config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:1/mcp"},
	}})
	e := New(WithBorrowedTools(toolsets.AgentTools{
		MCPTools:   brokerTools,
		MCPServers: servers,
	}))
	servers[0] = "mutated"
	brokerTools[0] = nil
	if _, _, err := e.Start(context.Background(), nil); err == nil {
		t.Fatal("Start with nil config must fail")
	}
	if info := e.StartupInfo(); info.Model != "" || e.SkillItems() != nil {
		t.Fatalf("unstarted engine must report zero StartupInfo/SkillItems, got (%+v, %+v)", info, e.SkillItems())
	}

	root := t.TempDir()
	cfgDir := layout.DefaultHome(root).Dir()
	skillsDir := layout.NewHome(cfgDir).Agent("main").SkillsDir()
	skillDir := filepath.Join(skillsDir, "ops-check")
	dataDir := layout.NewHome(cfgDir).Agent("main").Dir()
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
		AgentID:      "main",
		AgentName:    "HyperBot",
		WorkDir:      cwd,
		DataDir:      dataDir,
		SkillDirs:    []string{skillsDir},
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
	}

	t.Cleanup(e.Shutdown)
	info, _, err := e.Start(context.Background(), initialCfg)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// 注入后修改调用方配置不应污染引擎内部快照
	initialCfg.Model.Model = "mutated-by-caller"
	initialCfg.SkillDirs[0] = "mutated-dir"

	if info.Model != "claude-opus-4-6" || info.ContextWindow != 200000 || !strings.Contains(info.Endpoint, "api.example.com") || info.MCP != 1 || info.Skills != 1 || info.WorkDir != cwd {
		t.Fatalf("unexpected RuntimeInfo: %+v", info)
	}
	if snap := e.runtime.config.Load(); snap == nil || snap.Model.Model != "claude-opus-4-6" {
		t.Fatalf("Start did not deep-clone config: %+v", snap)
	}
	if snap := e.runtime.config.Load(); len(snap.SkillDirs) != 1 || snap.SkillDirs[0] != skillsDir {
		t.Fatalf("Start did not deep-clone SkillDirs: %+v", snap.SkillDirs)
	}
	if e.runtime.mainAgent.Load() == nil || e.runtime.worker.Load() == nil {
		t.Fatalf("Start must initialize both mainAgent (%v) and worker (%v)", e.runtime.mainAgent.Load(), e.runtime.worker.Load())
	}
	if e.runtime.sessionService == nil || e.runtime.memoryService == nil {
		t.Fatal("sessionService and memoryService must be initialized after Start")
	}
	if !strings.Contains(e.runtime.mainSystemPrompt, "initial role extra") {
		t.Fatalf("Start did not prepend AgentPrompt in mainSystemPrompt")
	}
	if strings.Contains(e.runtime.mainSystemPrompt, "worker domain consensus") {
		t.Fatalf("WorkerPrompt must not leak into mainSystemPrompt")
	}
	if !strings.HasSuffix(e.runtime.workerSystemPrompt, "\n\nworker domain consensus {{NAME}}") {
		t.Fatalf("Start did not append WorkerPrompt verbatim to workerSystemPrompt:\n%s", e.runtime.workerSystemPrompt)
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
	cfgDir := layout.DefaultHome(root).Dir()
	skillsDir := layout.NewHome(cfgDir).Agent("main").SkillsDir()
	demoSkillDir := filepath.Join(skillsDir, "demo")
	dataDir := layout.NewHome(cfgDir).Agent("main").Dir()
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
		WorkDir:   cwd,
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
	}

	e := New(WithBorrowedTools(toolsets.AgentTools{
		MCPTools: toolsets.MCPBrokerTools([]toolsets.NamedMCP{{
			ID:     "http1",
			Config: config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:1/mcp"},
		}}),
		MCPServers: []string{"http1"},
	}))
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

type countingToolSet struct {
	name   string
	closed atomic.Int32
}

func (c *countingToolSet) Name() string                      { return c.name }
func (c *countingToolSet) Tools(context.Context) []tool.Tool { return nil }
func (c *countingToolSet) Close() error {
	c.closed.Add(1)
	return nil
}

func TestEngineBorrowedToolsPreservedAcrossRebuild(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, layout.AgentsFolder, "main")
	cwd := filepath.Join(root, "cwd")
	for _, d := range []string{dataDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	mainLE := &countingToolSet{name: ""}
	workerLE := &countingToolSet{name: ""}
	mcpTools := toolsets.MCPBrokerTools([]toolsets.NamedMCP{{
		ID:     "http1",
		Config: config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:1/mcp"},
	}})
	borrowed := toolsets.AgentTools{
		MainLocalExec:   mainLE,
		WorkerLocalExec: workerLE,
		MCPTools:        mcpTools,
		MCPServers:      []string{"http1"},
	}

	initialCfg := &config.Config{
		AgentID:   "main",
		AgentName: "HyperBot",
		WorkDir:   cwd,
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
	}

	e1 := New(WithBorrowedTools(borrowed))
	info1, _, err := e1.Start(context.Background(), initialCfg)
	if err != nil {
		t.Fatalf("e1.Start: %v", err)
	}
	if info1.MCP != 1 {
		t.Fatalf("e1 StartupInfo.MCP = %d, want 1", info1.MCP)
	}
	if e1.runtime.mainToolSets[0] != mainLE || e1.runtime.workerToolSets[0] != workerLE ||
		!slices.Equal(e1.runtime.mcpTools, mcpTools) || !slices.Equal(e1.runtime.mcpServers, []string{"http1"}) {
		t.Fatal("e1 must mount exact borrowed toolsets and MCP broker tools")
	}

	e1.Shutdown()
	if mainLE.closed.Load() != 0 || workerLE.closed.Load() != 0 {
		t.Fatalf("Engine.Shutdown must not close borrowed toolsets: mainLE=%d workerLE=%d",
			mainLE.closed.Load(), workerLE.closed.Load())
	}

	// Rebuild a fresh lightweight Engine shell with a different model reusing the exact same borrowed tools.
	maxImg := 42
	rebuiltCfg := initialCfg.Clone()
	rebuiltCfg.Model = config.Model{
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
	e2 := New(WithBorrowedTools(borrowed))
	info2, _, err := e2.Start(context.Background(), rebuiltCfg)
	if err != nil {
		t.Fatalf("e2.Start: %v", err)
	}
	defer e2.Shutdown()
	maxImg = 999

	if info2.Model != "claude-sonnet-4-6" || info2.ContextWindow != 200000 || info2.Endpoint != "api.anthropic.com" || info2.MCP != 1 {
		t.Fatalf("e2 StartupInfo = %+v", info2)
	}
	if e2.runtime.mainToolSets[0] != mainLE || e2.runtime.workerToolSets[0] != workerLE ||
		!slices.Equal(e2.runtime.mcpTools, mcpTools) || !slices.Equal(e2.runtime.mcpServers, []string{"http1"}) {
		t.Fatal("rebuilt Engine must reuse exact borrowed toolsets and MCP broker tools")
	}
	if got := e2.runtime.config.Load().Model.MaxViewImagesLimit(); got != 42 {
		t.Fatalf("MaxViewImagesLimit after rebuild = %d, want 42 (deep-cloned)", got)
	}

	hasTool := func(tools []tool.Tool, name string) bool {
		for _, tl := range tools {
			if tl != nil && tl.Declaration() != nil && tl.Declaration().Name == name {
				return true
			}
		}
		return false
	}
	if !hasTool(e2.runtime.mainAgent.Load().Tools(), "view_image") {
		t.Fatal("rebuilt mainAgent must expose view_image when Vision=true")
	}
	if hasTool(e2.runtime.worker.Load().Tools(), "view_image") {
		t.Fatal("rebuilt worker must not expose view_image even when Vision=true")
	}
}
