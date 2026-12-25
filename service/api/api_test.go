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
		Running:   true,
		Workspace: "/tmp/ws",
	}, "id", "title", "updatedAt", "current", "running", "workspace")
	assertJSONKeysAndRoundTrip(t, BootstrapState{
		Ready:     true,
		HasModels: true,
		Agents:    []AgentSummary{{ID: "main", Name: "HyperBot", Model: "default", Running: true}},
	}, "ready", "hasModels", "agents")
	assertJSONKeysAndRoundTrip(t, ModelPreset{
		Preset:        "claude",
		Model:         "claude-sonnet-4-6",
		APIType:       "anthropic",
		ContextWindow: 200000,
		Vision:        true,
		Current:       true,
	}, "preset", "model", "apiType", "contextWindow", "vision", "current")
	assertJSONKeysAndRoundTrip(t, OutboundResult{
		Handled:   true,
		ChannelID: "qq-main",
		MessageID: "msg-1",
	}, "handled", "channelId", "messageId")
	if NoticeCleared != "cleared" {
		t.Fatalf("NoticeCleared = %q, want %q", NoticeCleared, "cleared")
	}
	if NoticeParamAgentID != "agent_id" || NoticeParamSessionID != "session_id" {
		t.Fatalf("NoticeParam constants = (%q, %q), want (%q, %q)", NoticeParamAgentID, NoticeParamSessionID, "agent_id", "session_id")
	}
	assertJSONKeysAndRoundTrip(t, SkillItem{Cmd: "/help", Desc: "show help"}, "cmd", "desc")
	assertJSONKeysAndRoundTrip(t, TodoItem{
		Content:    "write tests",
		ActiveForm: "writing tests",
		Status:     TodoInProgress,
	}, "content", "activeForm", "status")
	assertJSONKeysAndRoundTrip(t, IMTypeSpec{
		Type:          IMPlatformQQ,
		DisplayName:   "QQ Bot",
		SenderIDLabel: "user_openid",
		Fields: []IMFieldSpec{
			{
				Key:         IMFieldAppID,
				Label:       "App ID",
				Placeholder: "e.g. 102000001",
				Prompt:      "QQ App ID",
				Required:    true,
			},
			{
				Key:         IMFieldAllowUsers,
				Label:       "Allow Users",
				Placeholder: "openid1, openid2",
				Prompt:      "Allow users",
				Default:     "*",
				AppendPaste: true,
			},
			{
				Key:     IMFieldEnabled,
				Label:   "Enabled",
				Choices: []string{"true", "false"},
				Default: "true",
			},
		},
	}, "type", "displayName", "senderIdLabel", "fields")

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

func TestAppendRecordCompactsTrailingDeltasAndPreservesReasoning(t *testing.T) {
	var recs []Record
	recs, _ = AppendRecord(recs, Record{Type: RecUser, Text: "hi"})
	recs, _ = AppendRecord(recs, Record{Type: RecDelta, Msg: &Message{Role: "assistant", ReasoningContent: "step 1 "}})
	recs, _ = AppendRecord(recs, Record{Type: RecDelta, Msg: &Message{Role: "assistant", ReasoningContent: "step 2"}})
	recs, _ = AppendRecord(recs, Record{Type: RecDelta, Msg: &Message{Role: "assistant", Content: "ans"}})

	// 定稿消息 ReasoningContent 为空时，自动合并末尾 delta 的思考内容并压平所有同角色 delta，且不修改原入参指针。
	origMsg := &Message{Role: "assistant", Content: "answer"}
	recs, stored := AppendRecord(recs, Record{Type: RecMessage, Msg: origMsg})
	if origMsg.ReasoningContent != "" {
		t.Fatalf("AppendRecord must not mutate input Message pointer: %+v", origMsg)
	}
	if len(recs) != 2 || recs[0].Type != RecUser || recs[1].Type != RecMessage {
		t.Fatalf("compacted records = %+v, want [RecUser RecMessage]", recs)
	}
	if stored.Msg.ReasoningContent != "step 1 step 2" || recs[1].Msg.ReasoningContent != "step 1 step 2" {
		t.Fatalf("merged reasoning = %q, want %q", stored.Msg.ReasoningContent, "step 1 step 2")
	}

	// 定稿消息自带 ReasoningContent 时，以定稿为准不重复拼接。
	recs, _ = AppendRecord(recs, Record{Type: RecDelta, Msg: &Message{Role: "assistant", ReasoningContent: "partial"}})
	recs, stored = AppendRecord(recs, Record{Type: RecMessage, Msg: &Message{Role: "assistant", ReasoningContent: "authoritative", Content: "ok"}})
	if len(recs) != 3 || stored.Msg.ReasoningContent != "authoritative" {
		t.Fatalf("authoritative reasoning records = %+v", recs)
	}

	// 跨角色保护：assistant 工具调用 delta 后紧跟 tool 定稿消息时，不得误删 assistant delta。
	recs, _ = AppendRecord(recs, Record{Type: RecDelta, Msg: &Message{Role: "assistant", ToolCalls: []ToolCallSpec{{ID: "t1"}}}})
	recs, _ = AppendRecord(recs, Record{Type: RecDelta, Msg: &Message{Role: "tool", ToolID: "t1", Content: "part"}})
	recs, _ = AppendRecord(recs, Record{Type: RecMessage, Msg: &Message{Role: "tool", ToolID: "t1", Content: "full"}})
	if len(recs) != 5 || recs[3].Type != RecDelta || recs[3].Msg.Role != "assistant" || recs[4].Type != RecMessage || recs[4].Msg.Role != "tool" {
		t.Fatalf("cross-role delta compaction mismatch: %+v", recs)
	}

	// DiscardTrailingDeltas 裁去末尾所有 RecDelta。
	recs, _ = AppendRecord(recs, Record{Type: RecDelta, Msg: &Message{Role: "assistant", Content: "d1"}})
	recs, _ = AppendRecord(recs, Record{Type: RecDelta, Msg: &Message{Role: "assistant", Content: "d2"}})
	var trimmed bool
	recs, trimmed = DiscardTrailingDeltas(recs)
	if !trimmed || len(recs) != 5 {
		t.Fatalf("DiscardTrailingDeltas = (%v, len=%d), want (true, 5)", trimmed, len(recs))
	}
	if _, trimmed = DiscardTrailingDeltas(recs); trimmed {
		t.Fatal("second DiscardTrailingDeltas must report false")
	}
}

func TestValidateAgentID(t *testing.T) {
	valid := []string{"a", "main", "dev_1", "agent-09", "a1234567890123456789012345678901"}
	for _, id := range valid {
		if !IsValidAgentID(id) {
			t.Errorf("IsValidAgentID(%q) = false, want true", id)
		}
		if err := ValidateAgentID(id); err != nil {
			t.Errorf("ValidateAgentID(%q) = %v, want nil", id, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"Main",
		"1agent",
		"-agent",
		"_agent",
		"../escape",
		"a/b",
		"agent name",
		"a12345678901234567890123456789012", // 33 chars
	}
	for _, id := range invalid {
		if IsValidAgentID(id) {
			t.Errorf("IsValidAgentID(%q) = true, want false", id)
		}
		if err := ValidateAgentID(id); err == nil {
			t.Errorf("ValidateAgentID(%q) = nil, want error", id)
		}
	}
}
