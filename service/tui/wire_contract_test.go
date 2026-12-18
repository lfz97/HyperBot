package tui

// wire 契约（消费侧）：用网关 testdata/wire 下的固定样本反序列化 TUI 自己的
// wire 结构，任何一侧改字段名都会在这里暴露。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func readWireFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "gateway", "testdata", "wire", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

func TestWireRunStateFixture(t *testing.T) {
	var rs wireRunState
	if err := json.Unmarshal(readWireFixture(t, "runstate.json"), &rs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !rs.Running || rs.Fatal == nil || rs.Fatal.Text != "boom" {
		t.Fatalf("runstate=%+v, want running with fatal text", rs)
	}
}

func TestWireNoticeFixture(t *testing.T) {
	var n wireNotice
	if err := json.Unmarshal(readWireFixture(t, "notice.json"), &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if n.Kind != "warning" || n.Code != "busy_new" || n.SetAt == "" {
		t.Fatalf("notice=%+v, want kind/code/setAt parsed", n)
	}
	if got := noticeText(n.Code, n.Params); got == "" {
		t.Fatalf("notice code %q has no TUI text", n.Code)
	}
}

func TestWireStartupFixture(t *testing.T) {
	var info wireStartupInfo
	if err := json.Unmarshal(readWireFixture(t, "startup.json"), &info); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if info.Model == "" || info.ContextWindow != 128000 || info.Session != "abcd1234" || info.MCP != 1 || info.Agent != "main" {
		t.Fatalf("startup=%+v, want all fields parsed", info)
	}
	if lines := newBanner(info).infoLines(); len(lines) != 5 {
		t.Fatalf("banner lines=%d, want 5", len(lines))
	}
}

func TestWireResumeItemFixture(t *testing.T) {
	var item wireResumeItem
	if err := json.Unmarshal(readWireFixture(t, "resumeitem.json"), &item); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if item.ID != "s-1" || item.Title != "hello" || !item.Current || item.UpdatedAt == "" || item.Workspace != "/tmp/ws" {
		t.Fatalf("resume item=%+v, want all fields parsed", item)
	}
}

func TestWireBootstrapFixture(t *testing.T) {
	var bs wireBootstrap
	if err := json.Unmarshal(readWireFixture(t, "bootstrap.json"), &bs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if bs.State != "ready" {
		t.Fatalf("bootstrap=%+v, want state=ready", bs)
	}
	if len(bs.Agents) != 1 || bs.Agents[0].ID != "main" || bs.Agents[0].Name != "HyperBot" || bs.Agents[0].Model != "default" || !bs.Agents[0].Running {
		t.Fatalf("bootstrap agents=%+v, want one fully parsed running agent", bs.Agents)
	}
}

func TestWireModelPresetFixture(t *testing.T) {
	var mp wireModelPreset
	if err := json.Unmarshal(readWireFixture(t, "modelpreset.json"), &mp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if mp.Preset != "claude" || mp.Model != "claude-sonnet-4-6" || mp.APIType != "anthropic" || mp.ContextWindow != 200000 || !mp.Vision || !mp.Current {
		t.Fatalf("modelpreset=%+v, want all fields parsed", mp)
	}
}

func TestWireRecordFixture(t *testing.T) {
	var rec wireRecord
	if err := json.Unmarshal(readWireFixture(t, "record.json"), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if rec.Type != "message" || len(rec.Msg) == 0 {
		t.Fatalf("record=%+v, want message with payload", rec)
	}
	var m wireMessage
	if err := json.Unmarshal(rec.Msg, &m); err != nil {
		t.Fatalf("unmarshal wireMessage: %v", err)
	}
	if m.Role != "assistant" || m.Content != "done" || m.ReasoningContent != "thinking" || m.ToolID != "call-0" {
		t.Fatalf("wireMessage=%+v, want assistant/done/thinking/call-0", m)
	}
	if len(m.ToolCalls) != 1 || m.ToolCalls[0].ID != "call-1" ||
		m.ToolCalls[0].Function.Name != "read_file" || m.ToolCalls[0].Function.Arguments != `{"Path":"a.go"}` {
		t.Fatalf("toolCalls=%+v, want parsed id/name/args", m.ToolCalls)
	}
}
