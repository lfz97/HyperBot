package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// setRunning 直接设置运行状态，仅供测试模拟忙碌态。
func (e *Engine) setRunning(running bool) {
	e.mu.Lock()
	e.runState.Running = running
	e.mu.Unlock()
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
	e := &Engine{AgentRunner_p: &Agentrunner{}}
	e.appendTyped(RecUser, "old message")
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
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(recs[0]), &only); err != nil {
		t.Fatalf("slash record json: %v", err)
	}
	if only.Type != RecSlash || only.Text != "/new" {
		t.Fatalf("record=%+v, want slash /new", only)
	}
	// 清屏与追加 /new 各递增一次版本
	if e.Version() != before+2 {
		t.Fatalf("NewConversation must bump version twice: before=%d after=%d", before, e.Version())
	}
	if e.AgentRunner_p.SessionId == "" {
		t.Fatal("/new must reset session id")
	}
	if got := noticeKind(t, e); got != NoticeNewConversation {
		t.Fatalf("notice kind=%q, want %q", got, NoticeNewConversation)
	}
}

func TestNewConversationRejectedWhileRunning(t *testing.T) {
	e := &Engine{}
	e.appendTyped(RecUser, "keep me")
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

	e := &Engine{
		AgentRunner_p:       &Agentrunner{Runner: r},
		SessionService_p:    sess,
		SqliteMemoryService: mem,
		mcpToolsets:         []tool.ToolSet{mcpTS},
		builtinToolsets:     []tool.ToolSet{builtinTS},
		workerToolsets:      []tool.ToolSet{workerTS},
		ob:                  ob,
	}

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
	if e.AgentRunner_p != nil || e.SessionService_p != nil || e.SqliteMemoryService != nil || e.ob != nil {
		t.Fatal("runtime pointers must be cleared after Shutdown")
	}
}

func TestLoadConfigPreservesPreviousOnValidationError(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "hyperbot.yaml")
	if err := os.WriteFile(cfgPath, []byte("model:\n  model: \"\"\n  apitype: invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := &config.Config{Model: config.Model{Model: "good-model", APIType: config.APITypeOpenAI}}
	e := &Engine{HyperBotConfigPath: cfgPath}
	e.config.replace(prev)

	e.loadConfig()

	if got := e.config.snapshot(); got != prev {
		t.Fatalf("invalid reload must keep previous config snapshot, got %+v", got)
	}
	if got := noticeKind(t, e); got != NoticeWarning {
		t.Fatalf("notice kind = %q, want %q", got, NoticeWarning)
	}
}

func TestEmitChoiceRespectsConfigStreamHotReload(t *testing.T) {
	e := GetEngineService("test")
	e.config.replace(&config.Config{Model: config.Model{Stream: false}})
	choice := model.Choice{Delta: model.Message{Role: model.RoleAssistant, Content: "chunk"}}

	e.emitChoice(choice, true)
	if got := len(e.Records()); got != 0 {
		t.Fatalf("Stream=false must not emit delta records, got %d", got)
	}

	e.config.replace(&config.Config{Model: config.Model{Stream: true}})
	e.emitChoice(choice, true)
	if got := len(e.Records()); got != 1 {
		t.Fatalf("Stream=true after reload must emit delta record, got %d", got)
	}
}

func TestToolMappersJSONRoundTripPreservesEmptyAndNilSlices(t *testing.T) {
	e := GetEngineService("test")
	raw := e.ToolMappersJSON()
	var decoded []struct {
		Name string   `json:"name"`
		In   []string `json:"in"`
		Out  []string `json:"out"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("ToolMappersJSON unmarshal failed: %v\nraw=%s", err, raw)
	}
	byName := make(map[string]int, len(decoded))
	for i, m := range decoded {
		byName[m.Name] = i
	}
	if idx, ok := byName["todo_write"]; !ok {
		t.Fatal("todo_write mapper missing")
	} else if decoded[idx].In == nil || len(decoded[idx].In) != 0 {
		t.Fatalf("todo_write In must remain non-nil empty slice, got %#v", decoded[idx].In)
	}
	if idx, ok := byName["grep"]; !ok {
		t.Fatal("grep mapper missing")
	} else if decoded[idx].Out != nil {
		t.Fatalf("grep Out must remain nil for numeric-key fallback, got %#v", decoded[idx].Out)
	}
}
