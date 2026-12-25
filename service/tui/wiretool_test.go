package tui

import (
	"strings"
	"testing"

	"HyperBot/service/api"
	"github.com/charmbracelet/x/ansi"
)

func TestWireRecordWithMetaRendersToolBlock(t *testing.T) {
	args := `{"Path":"x.go"}`
	callRec1 := engineWireToolRecord(t, api.RecDelta, api.Message{
		Role: "assistant",
		ToolCalls: []api.ToolCallSpec{{
			ID:       "t1",
			Function: api.ToolFunction{Name: "write_file", Arguments: args[:4]},
		}},
	})
	callRec2 := engineWireToolRecord(t, api.RecDelta, api.Message{
		Role: "assistant",
		ToolCalls: []api.ToolCallSpec{{
			ID:       "t1",
			Function: api.ToolFunction{Name: "write_file", Arguments: args[4:]},
		}},
	})
	resultRec := engineWireToolRecord(t, api.RecMessage, api.Message{
		Role:    "tool",
		ToolID:  "t1",
		Content: `{"BytesWritten":44}`,
	})

	fake := &fakeView{
		records: []api.Record{callRec1, callRec2, resultRec},
	}
	ft := NewTUI(fake)
	ft.pull.width = 120
	view, spans := ft.composeView(ft.pull)
	flat := ansi.Strip(view)
	if !strings.Contains(flat, "write_file") || !strings.Contains(flat, "x.go") {
		t.Fatalf("collapsed tool header missing name/path:\n%s", flat)
	}
	if strings.Contains(flat, "44") {
		t.Fatalf("collapsed tool block leaked result content:\n%s", flat)
	}
	if len(spans) != 1 || spans[0].id != "tool:2" {
		t.Fatalf("want one tool span with stable id, got %#v", spans)
	}
	ft.expand.toggle("tool:2")
	view, spans = ft.composeView(ft.pull)
	flat = ansi.Strip(view)
	for _, want := range []string{"write_file", "Path", "x.go", "44"} {
		if !strings.Contains(flat, want) {
			t.Errorf("%q missing from expanded tool block:\n%s", want, flat)
		}
	}
	if len(spans) != 1 || spans[0].start != 0 {
		t.Fatalf("expanded block header must stay at line 0, got %#v", spans)
	}
}

func TestWireRecordDeltaAndFinalMessageDoesNotDuplicateToolArgs(t *testing.T) {
	// 贴近真实 OpenAI/Anthropic 流：只有首个增量块带 ToolCall ID，后续块仅按位置索引归并。
	args := `{"Path":"x.go"}`
	mk := func(id, a string) api.Message {
		return api.Message{
			Role: "assistant",
			ToolCalls: []api.ToolCallSpec{{
				ID:       id,
				Function: api.ToolFunction{Name: "write_file", Arguments: a},
			}},
		}
	}
	fake := &fakeView{
		records: []api.Record{
			engineWireToolRecord(t, api.RecDelta, mk("t1", args[:5])),
			engineWireToolRecord(t, api.RecDelta, mk("", args[5:])),
			engineWireToolRecord(t, api.RecMessage, mk("t1", args)),
			engineWireToolRecord(t, api.RecMessage, api.Message{Role: "tool", ToolID: "t1", Content: `{"BytesWritten":44}`}),
		},
	}
	ft := NewTUI(fake)
	ft.pull.width = 120
	view, _ := ft.composeView(ft.pull)
	flat := ansi.Strip(view)
	if !strings.Contains(flat, "x.go") {
		t.Fatalf("stream + finalized message must preserve collapsed arg summary:\n%s", flat)
	}

	ft.expand.toggle("tool:3")
	view, _ = ft.composeView(ft.pull)
	flat = ansi.Strip(view)
	for _, want := range []string{"Path", "x.go", "BytesWritten", "44"} {
		if !strings.Contains(flat, want) {
			t.Errorf("%q missing from expanded block after delta+message:\n%s", want, flat)
		}
	}
	// 参数必须是单个可解析 JSON 对象：重复拼接时解码失败会退回原文字段并带出花括号。
	if strings.Contains(flat, `{"Path"`) {
		t.Errorf("tool args were concatenated instead of overwritten:\n%s", flat)
	}
}

func TestParamMappersPreserveEmptyVsNilSlices(t *testing.T) {
	ft := NewTUI(&fakeView{})
	todo := ft.toolRenderer.mapper("todo_write")
	if todo == nil || todo.In == nil || len(todo.In) != 0 {
		t.Fatalf("todo_write In must remain non-nil empty slice, got %#v", todo)
	}
	if rows := ft.toolRenderer.argRows("todo_write", []byte(`{"todos":[]}`)); len(rows) != 0 {
		t.Fatalf("empty In whitelist must hide all arg rows, got %#v", rows)
	}
	grep := ft.toolRenderer.mapper("grep")
	if grep == nil || grep.Out != nil {
		t.Fatalf("grep Out must remain nil, got %#v", grep)
	}
	keys := ft.toolRenderer.orderedKeys("grep", map[string]any{"10": "a", "2": "b", "0": "c"}, false)
	if strings.Join(keys, ",") != "0,2,10" {
		t.Fatalf("nil Out must keep numeric fallback order, got %v", keys)
	}

	if sm := ft.toolRenderer.mapper("send_message"); sm == nil || strings.Join(sm.Out, ",") != "status,channel_id,message_id" {
		t.Fatalf("send_message mapper = %#v", sm)
	}
	if add := ft.toolRenderer.mapper("gateway_add_agent"); add == nil ||
		strings.Join(add.In, ",") != "agent_id,name,model_preset,mcps" ||
		strings.Join(add.Out, ",") != "status,agent_id,name,model_preset,mcps,data_dir" {
		t.Fatalf("gateway_add_agent mapper = %#v", add)
	}
	if upd := ft.toolRenderer.mapper("gateway_update_agent"); upd == nil ||
		strings.Join(upd.In, ",") != "agent_id,name,model_preset,mcps" ||
		strings.Join(upd.Out, ",") != "status,agent_id,name,model_preset,mcps" {
		t.Fatalf("gateway_update_agent mapper = %#v", upd)
	}
}
