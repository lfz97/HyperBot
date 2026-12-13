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
	sessionID string
	rec       Record
}

type sinkTodoEntry struct {
	sessionID string
	items     []todo.Item
}

type sinkNoticeEntry struct {
	sessionID string
	notice    Notice
}

type recordingSink struct {
	mu       sync.Mutex
	records  []sinkRecordEntry
	discards []string
	todos    []sinkTodoEntry
	notices  []sinkNoticeEntry
}

func (s *recordingSink) OnRecord(sessionID string, rec Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, sinkRecordEntry{sessionID: sessionID, rec: rec})
}

func (s *recordingSink) OnDiscardDeltas(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.discards = append(s.discards, sessionID)
}

func (s *recordingSink) OnTodoSnapshot(sessionID string, items []todo.Item) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.todos = append(s.todos, sinkTodoEntry{sessionID: sessionID, items: items})
}

func (s *recordingSink) OnNotice(sessionID string, n Notice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notices = append(s.notices, sinkNoticeEntry{sessionID: sessionID, notice: n})
}

func (s *recordingSink) snapshotRecords() []sinkRecordEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sinkRecordEntry(nil), s.records...)
}

func (s *recordingSink) snapshotDiscards() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.discards...)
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

type fakeObserver struct {
	stops int
}

func (f *fakeObserver) Start() error { return nil }
func (f *fakeObserver) Stop() error  { f.stops++; return nil }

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
	ob := &fakeObserver{}
	mem := &closeTrackMemory{}
	sess := inmemory.NewSessionService()

	e := GetEngineService("test")
	rt := e.runtime
	rt.agentRunner = &Agentrunner{Runner: r}
	rt.sessionService = sess
	rt.memoryService = mem
	rt.mcpToolsets = []tool.ToolSet{mcpTS}
	rt.builtinToolsets = []tool.ToolSet{builtinTS}
	rt.workerToolsets = []tool.ToolSet{workerTS}
	rt.observer = ob

	e.Shutdown()
	e.Shutdown()

	if r.closes != 1 {
		t.Fatalf("runner Close count = %d, want 1", r.closes)
	}
	if ob.stops != 1 {
		t.Fatalf("observer Stop count = %d, want 1", ob.stops)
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
	if e.runtime.observer != nil {
		t.Fatal("observability service must be cleared after Stop")
	}
	if _, ok := e.runs.begin(context.Background(), "after-shutdown"); ok {
		t.Fatal("new run must be rejected after shutdown")
	}
}

func TestCancelCancelsRunContext(t *testing.T) {
	e := GetEngineService("test")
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
	e := GetEngineService("test")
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

func TestLoadConfigPreservesPreviousOnValidationError(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "hyperbot.yaml")
	if err := os.WriteFile(cfgPath, []byte("model:\n  model: \"\"\n  apitype: invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := &config.Config{Model: config.Model{Model: "good-model", APIType: config.APITypeOpenAI}}
	e := GetEngineService("test")
	sink := &recordingSink{}
	e.SetSink(sink)
	e.runtime.hyperBotConfigPath = cfgPath
	e.runtime.config.replace(prev)

	e.runtime.loadConfig()

	if got := e.runtime.config.snapshot(); got != prev {
		t.Fatalf("invalid reload must keep previous config snapshot, got %+v", got)
	}
	notices := sink.snapshotNotices()
	if len(notices) != 1 || notices[0].notice.Kind != NoticeWarning || notices[0].notice.Code != "config_reload_failed" {
		t.Fatalf("notices = %+v, want warning config_reload_failed", notices)
	}
}

func TestSinkReceivesClonedMessageSnapshot(t *testing.T) {
	e := GetEngineService("test")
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
	e.runtime.sink.emitMessage("s1", RecMessage, msg)

	msg.Content = "mutated"
	args[0] = '!'
	index = 9
	extra["provider"] = "b"

	recs := sink.snapshotRecords()
	if len(recs) != 1 || recs[0].sessionID != "s1" {
		t.Fatalf("records = %+v, want 1 record for s1", recs)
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
	e := GetEngineService("test")
	sink := &recordingSink{}
	e.SetSink(sink)
	e.runtime.config.replace(&config.Config{Model: config.Model{Stream: false}})
	choice := model.Choice{Delta: model.Message{Role: model.RoleAssistant, Content: "chunk"}}

	e.emitChoice("s1", choice, true)
	if got := len(sink.snapshotRecords()); got != 0 {
		t.Fatalf("Stream=false must not emit delta records, got %d", got)
	}

	e.runtime.config.replace(&config.Config{Model: config.Model{Stream: true}})
	e.emitChoice("s1", choice, true)
	recs := sink.snapshotRecords()
	if len(recs) != 1 || recs[0].sessionID != "s1" || recs[0].rec.Type != RecDelta {
		t.Fatalf("Stream=true after reload must emit delta record for s1, got %+v", recs)
	}
}

func TestModelFieldsFallbackAndActiveConfig(t *testing.T) {
	e := GetEngineService("test")
	cfgPath := filepath.Join(t.TempDir(), "nonexistent", "hyperbot.yaml")
	e.runtime.hyperBotConfigPath = cfgPath

	fields := e.ModelFields()
	wantKeys := []string{"model", "baseurl", "apikey", "apitype", "contextwindow", "reasoning_effort", "vision"}
	for _, k := range wantKeys {
		if _, ok := fields[k]; !ok {
			t.Fatalf("ModelFields missing key %q: %+v", k, fields)
		}
	}
	if fields["contextwindow"] != "1000000" || fields["vision"] != "false" {
		t.Fatalf("unexpected defaults: %+v", fields)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("ModelFields must not touch disk, stat err = %v", err)
	}

	e.runtime.config.replace(&config.Config{
		Model: config.Model{
			Model:           "active-model",
			BaseURL:         "https://active.example.com",
			APIKey:          "sk-active",
			APIType:         config.APITypeAnthropic,
			ContextWindow:   256000,
			ReasoningEffort: "high",
			Vision:          true,
		},
	})
	active := e.ModelFields()
	if active["model"] != "active-model" || active["apitype"] != "anthropic" ||
		active["contextwindow"] != "256000" || active["reasoning_effort"] != "high" || active["vision"] != "true" {
		t.Fatalf("ModelFields did not reflect active snapshot: %+v", active)
	}
}

func TestSaveConfigAndRefreshConfigLifecycle(t *testing.T) {
	e := GetEngineService("HyperBot")
	if err := e.SaveConfig(map[string]string{}); !errors.Is(err, ErrEngineNotReady) {
		t.Fatalf("SaveConfig before Prepare = %v, want ErrEngineNotReady", err)
	}
	if _, err := e.RefreshConfig(context.Background()); !errors.Is(err, ErrEngineNotReady) {
		t.Fatalf("RefreshConfig before Start = %v, want ErrEngineNotReady", err)
	}
	if _, _, err := e.Start(); !errors.Is(err, ErrEngineNotReady) {
		t.Fatalf("Start before Prepare = %v, want ErrEngineNotReady", err)
	}

	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDir := filepath.Join(cfgDir, "skills")
	cwd := filepath.Join(root, "cwd")
	for _, d := range []string{cfgDir, skillsDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(cfgDir, "hyperbot.yaml")
	r := e.runtime
	r.cwd = cwd
	r.exeDir = root
	r.configFolderPath = cfgDir
	r.hyperBotConfigPath = cfgPath
	r.skillFolderPath = skillsDir
	e.prepared.Store(true)
	t.Cleanup(e.Shutdown)

	// 校验失败不得写出配置文件
	if err := e.SaveConfig(map[string]string{"model": ""}); err == nil {
		t.Fatal("SaveConfig with invalid input must fail")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("invalid SaveConfig must not write disk, stat err = %v", err)
	}

	initial := map[string]string{
		"model":            "claude-opus-4-6",
		"baseurl":          "https://api.example.com",
		"apikey":           "sk-test",
		"apitype":          "anthropic",
		"auth_header":      "Authorization",
		"contextwindow":    "200000",
		"reasoning_effort": "high",
		"vision":           "true",
	}
	if err := e.SaveConfig(initial); err != nil {
		t.Fatalf("SaveConfig(initial): %v", err)
	}
	info, _, err := e.Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if info.Model != "claude-opus-4-6" || info.ContextWindow != 200000 || !strings.Contains(info.Endpoint, "api.example.com") {
		t.Fatalf("unexpected RuntimeInfo: %+v", info)
	}

	sessBefore := e.runtime.sessionService
	if sessBefore == nil {
		t.Fatal("sessionService must be initialized after Start")
	}

	// 运行期 /config 覆盖写入并热重载，保留 auth_header 与会话服务
	updated := map[string]string{
		"model":            "gpt-4o",
		"baseurl":          "https://api.openai.com/v1",
		"apikey":           "sk-updated",
		"apitype":          "openai",
		"contextwindow":    "128000",
		"reasoning_effort": "",
		"vision":           "false",
	}
	if err := e.SaveConfig(updated); err != nil {
		t.Fatalf("SaveConfig(runtime update): %v", err)
	}
	refreshedInfo, err := e.RefreshConfig(context.Background())
	if err != nil {
		t.Fatalf("RefreshConfig: %v", err)
	}
	if refreshedInfo.Model != "gpt-4o" || refreshedInfo.ContextWindow != 128000 || !strings.Contains(refreshedInfo.Endpoint, "api.openai.com") {
		t.Fatalf("unexpected refreshed RuntimeInfo: %+v", refreshedInfo)
	}
	if e.runtime.sessionService != sessBefore {
		t.Fatal("RefreshConfig must preserve existing sessionService")
	}
	if snap := e.runtime.config.snapshot(); snap == nil || snap.Model.AuthHeader != "Authorization" {
		t.Fatalf("runtime update clobbered auth_header: %+v", snap)
	}
	fieldsAfter := e.ModelFields()
	if fieldsAfter["model"] != "gpt-4o" || fieldsAfter["reasoning_effort"] != "" || fieldsAfter["vision"] != "false" {
		t.Fatalf("ModelFields after RefreshConfig = %+v", fieldsAfter)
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

func TestConcurrentRefreshAndAgentBuildIsRaceFree(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDir := filepath.Join(cfgDir, "skills")
	demoSkillDir := filepath.Join(skillsDir, "demo")
	cwd := filepath.Join(root, "cwd")
	for _, d := range []string{cfgDir, demoSkillDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	skillMD := "---\nname: demo\ndescription: demo skill\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(demoSkillDir, "SKILL.md"), []byte(skillMD), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "hyperbot.yaml")
	yamlBody := `user:
  userid: "uid-race"
model:
  model: "deepseek-chat"
  baseurl: "https://api.deepseek.com"
  apikey: "sk-race"
  apitype: "openai"
  contextwindow: 64000
http_mcp:
  - name: "http1"
    enabled: true
    type: "streamable_http"
    endpoint: "http://127.0.0.1:19999/mcp"
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatal(err)
	}

	e := GetEngineService("HyperBot")
	r := e.runtime
	r.cwd = cwd
	r.exeDir = root
	r.configFolderPath = cfgDir
	r.hyperBotConfigPath = cfgPath
	r.skillFolderPath = skillsDir
	if _, err := e.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	t.Cleanup(e.Shutdown)

	const workers = 6
	const iters = 8
	errs := make(chan error, workers*iters*4)
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				if err := e.runtime.refresh(context.Background()); err != nil {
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
