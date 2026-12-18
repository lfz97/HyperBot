package api

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func assertJSONKeysAndRoundTrip[T any](t *testing.T, v T, wantKeys ...string) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal keys %T: %v", v, err)
	}
	for _, k := range wantKeys {
		if _, ok := m[k]; !ok {
			t.Fatalf("%T missing json key %q in %s", v, k, raw)
		}
	}
	var got T
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal %T: %v", v, err)
	}
	if !reflect.DeepEqual(got, v) {
		t.Fatalf("round-trip %T mismatch:\nwant %#v\ngot  %#v", v, v, got)
	}
}

func TestDTOJSONRoundTripAndKeys(t *testing.T) {
	ts := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	assertJSONKeysAndRoundTrip(t, RunState{Running: true}, "running")
	assertJSONKeysAndRoundTrip(t, Notice{
		Kind:   NoticeWarning,
		Code:   "busy_new",
		Params: map[string]string{"agents": "main"},
		SetAt:  ts,
	}, "kind", "code", "params", "setAt")
	assertJSONKeysAndRoundTrip(t, StartupInfo{
		Model:         "deepseek-reasoner",
		ContextWindow: 128000,
		Endpoint:      "api.example.com",
		CWD:           "~/workspace",
		Tools:         12,
		Skills:        3,
		MCP:           1,
		Agent:         "main",
		Session:       "abcd1234",
	}, "model", "contextWindow", "endpoint", "cwd", "tools", "skills", "mcp", "agent", "session")
	assertJSONKeysAndRoundTrip(t, ResumeItem{
		ID:        "s-1",
		Title:     "hello",
		UpdatedAt: "12-11 20:00",
		Current:   true,
		Workspace: "/tmp/ws",
	}, "id", "title", "updatedAt", "current", "workspace")
	assertJSONKeysAndRoundTrip(t, BootstrapState{
		State:  BootReady,
		Agents: []AgentSummary{{ID: "main", Name: "HyperBot", Model: "default", Running: true}},
	}, "state", "agents")
	assertJSONKeysAndRoundTrip(t, ModelPreset{
		Preset:        "claude",
		Model:         "claude-sonnet-4-6",
		APIType:       "anthropic",
		ContextWindow: 200000,
		Vision:        true,
		Current:       true,
	}, "preset", "model", "apitype", "contextWindow", "vision", "current")
	assertJSONKeysAndRoundTrip(t, ConfigState{
		State:  BootConfigNeeded,
		Fields: map[string]string{"model": "gpt-4o"},
	}, "state", "fields")
	assertJSONKeysAndRoundTrip(t, SkillItem{Cmd: "/help", Desc: "show help"}, "cmd", "desc")
	assertJSONKeysAndRoundTrip(t, TodoItem{
		Content:    "write tests",
		ActiveForm: "writing tests",
		Status:     TodoInProgress,
	}, "content", "activeForm", "status")

	rec := Record{
		Type: RecMessage,
		Msg: &Message{
			Role:             "assistant",
			Content:          "done",
			ReasoningContent: "thinking",
			ToolID:           "call-0",
			ToolCalls: []ToolCallSpec{{
				ID:       "call-1",
				Function: ToolFunction{Name: "read_file", Arguments: `{"Path":"a.go"}`},
			}},
		},
	}
	assertJSONKeysAndRoundTrip(t, rec, "type", "msg")

	rawMsg, err := json.Marshal(rec.Msg)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	var msgMap map[string]any
	if err := json.Unmarshal(rawMsg, &msgMap); err != nil {
		t.Fatalf("unmarshal message map: %v", err)
	}
	for _, k := range []string{"role", "content", "tool_id", "tool_calls", "reasoning_content"} {
		if _, ok := msgMap[k]; !ok {
			t.Fatalf("Message missing json key %q in %s", k, rawMsg)
		}
	}
}

func TestSessionKeyNormalizeAndValid(t *testing.T) {
	k := SessionKey{AgentID: " main ", UserID: "\tu-1\n", SessionID: " s-1 "}
	if !k.Valid() {
		t.Fatal("expected non-empty key to be valid")
	}
	norm := k.Normalize()
	if norm != (SessionKey{AgentID: "main", UserID: "u-1", SessionID: "s-1"}) {
		t.Fatalf("Normalize = %+v", norm)
	}
	if (SessionKey{AgentID: "main", UserID: "u-1"}).Valid() {
		t.Fatal("missing SessionID must not be valid")
	}
	if (SessionKey{UserID: "u-1", SessionID: "s-1"}).Valid() {
		t.Fatal("missing AgentID must not be valid")
	}
}
