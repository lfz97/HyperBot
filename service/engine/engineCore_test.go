package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// setRunning 直接设置运行状态，仅供测试模拟忙碌态。
func (e *Engine) setRunning(running bool) {
	e.turns.mu.Lock()
	if running {
		if e.turns.curTurn == nil {
			e.turns.curTurn = newTurn()
		}
		e.turns.mu.Unlock()
		return
	}
	t := e.turns.curTurn
	e.turns.curTurn = nil
	e.turns.mu.Unlock()
	if t != nil {
		t.cancel()
	}
}

func noticeKind(t *testing.T, e *Engine) string {
	t.Helper()
	var n struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal([]byte(e.NoticeJSON()), &n); err != nil {
		t.Fatalf("notice json: %v", err)
	}
	return n.Kind
}

func TestNewConversationResetsSessionAndRecords(t *testing.T) {
	e := GetEngineService("test")
	e.runtime.agentRunner = &Agentrunner{}
	e.view.appendTyped(RecUser, "old message")
	before := e.Version()

	if !e.NewConversation() {
		t.Fatal("NewConversation must succeed when idle")
	}
	recs := e.Records()
	if len(recs) != 1 {
		t.Fatalf("NewConversation must clear old records and leave only /new, got %d: %v", len(recs), recs)
	}
	var only struct {
		Type string `json:"type"`
		Cmd  string `json:"cmd"`
	}
	if err := json.Unmarshal([]byte(recs[0]), &only); err != nil {
		t.Fatalf("slash record json: %v", err)
	}
	if only.Type != RecSlash || only.Cmd != "new" {
		t.Fatalf("record=%+v, want slash cmd new", only)
	}
	// 清屏与追加 /new 各递增一次版本
	if e.Version() != before+2 {
		t.Fatalf("NewConversation must bump version twice: before=%d after=%d", before, e.Version())
	}
	if e.runtime.agentRunner.SessionID() == "" {
		t.Fatal("/new must reset session id")
	}
	if got := noticeKind(t, e); got != NoticeNewConversation {
		t.Fatalf("notice kind=%q, want %q", got, NoticeNewConversation)
	}
}

func TestNewConversationRejectedWhileRunning(t *testing.T) {
	e := GetEngineService("test")
	e.view.appendTyped(RecUser, "keep me")
	e.setRunning(true)
	before := e.Version()

	if e.NewConversation() {
		t.Fatal("NewConversation must reject while running")
	}
	if got := e.Records(); len(got) != 1 {
		t.Fatalf("rejected /new must keep records, got %d: %v", len(got), got)
	}
	if e.Version() != before {
		t.Fatalf("rejected /new must not bump version: before=%d after=%d", before, e.Version())
	}
	if got := noticeKind(t, e); got != NoticeWarning {
		t.Fatalf("notice kind=%q, want %q", got, NoticeWarning)
	}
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
	if _, ok := e.turns.begin(); ok {
		t.Fatal("new turn must be rejected after shutdown")
	}
}

func TestInterruptCancelsTurnContext(t *testing.T) {
	e := GetEngineService("test")
	ts, ok := e.turns.begin()
	if !ok {
		t.Fatal("beginTurn failed on idle engine")
	}
	defer e.turns.finish(ts)

	e.Interrupt()

	select {
	case <-ts.ctx.Done():
	default:
		t.Fatal("Interrupt must cancel the turn context")
	}
}

func TestShutdownWaitsForInflightTurn(t *testing.T) {
	e := GetEngineService("test")
	e.runtime.agentRunner = &Agentrunner{Runner: newFakeManagedRunner()}
	ts, ok := e.turns.begin()
	if !ok {
		t.Fatal("beginTurn failed on idle engine")
	}
	release := make(chan struct{})
	go func() {
		defer e.turns.finish(ts)
		<-release
	}()

	// 50ms 后才放行 turn，Shutdown 必须等到它退出而不是提前关闭运行时
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(release)
	}()

	start := time.Now()
	e.Shutdown()
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
		t.Fatalf("Shutdown returned in %v, want to wait for in-flight turn", elapsed)
	}
}

func TestLoadConfigPreservesPreviousOnValidationError(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "hyperbot.yaml")
	if err := os.WriteFile(cfgPath, []byte("model:\n  model: \"\"\n  apitype: invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := &config.Config{Model: config.Model{Model: "good-model", APIType: config.APITypeOpenAI}}
	e := GetEngineService("test")
	e.runtime.hyperBotConfigPath = cfgPath
	e.runtime.config.replace(prev)

	e.runtime.loadConfig()

	if got := e.runtime.config.snapshot(); got != prev {
		t.Fatalf("invalid reload must keep previous config snapshot, got %+v", got)
	}
	if got := noticeKind(t, e); got != NoticeWarning {
		t.Fatalf("notice kind = %q, want %q", got, NoticeWarning)
	}
}

func TestViewRecordsOwnMessageSnapshot(t *testing.T) {
	e := GetEngineService("test")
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
	e.view.appendMessage(RecMessage, msg)

	msg.Content = "mutated"
	args[0] = '!'
	index = 9
	extra["provider"] = "b"

	stored := e.view.recordsSnapshot()[0].msg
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
	e.runtime.config.replace(&config.Config{Model: config.Model{Stream: false}})
	choice := model.Choice{Delta: model.Message{Role: model.RoleAssistant, Content: "chunk"}}

	e.emitChoice(choice, true)
	if got := len(e.Records()); got != 0 {
		t.Fatalf("Stream=false must not emit delta records, got %d", got)
	}

	e.runtime.config.replace(&config.Config{Model: config.Model{Stream: true}})
	e.emitChoice(choice, true)
	if got := len(e.Records()); got != 1 {
		t.Fatalf("Stream=true after reload must emit delta record, got %d", got)
	}
}
