package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

// engineWireToolRecord 构造与引擎侧同形的记录 JSON。
func engineWireToolRecord(t *testing.T, typ string, m model.Message) string {
	t.Helper()
	b, err := json.Marshal(struct {
		Type string         `json:"type"`
		Msg  *model.Message `json:"msg,omitempty"`
	}{typ, &m})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWireRecordWithMetaRendersToolBlock(t *testing.T) {
	args := `{"Path":"x.go"}`
	callRec1 := engineWireToolRecord(t, "delta", model.Message{
		Role: "assistant",
		ToolCalls: []model.ToolCall{{
			ID:       "t1",
			Function: model.FunctionDefinitionParam{Name: "write_file", Arguments: []byte(args[:4])},
		}},
	})
	callRec2 := engineWireToolRecord(t, "delta", model.Message{
		Role: "assistant",
		ToolCalls: []model.ToolCall{{
			ID:       "t1",
			Function: model.FunctionDefinitionParam{Name: "write_file", Arguments: []byte(args[4:])},
		}},
	})
	resultRec := engineWireToolRecord(t, "message", model.Message{
		Role:    "tool",
		ToolID:  "t1",
		Content: `{"BytesWritten":44}`,
	})

	fake := &fakeView{
		records:     []string{callRec1, callRec2, resultRec},
		toolMappers: `[{"name":"write_file","in":["Path"],"out":["BytesWritten"]}]`,
	}
	ft := NewTui(fake)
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
	args := `{"Path":"x.go"}`
	mk := func(a string) model.Message {
		return model.Message{
			Role: "assistant",
			ToolCalls: []model.ToolCall{{
				ID:       "t1",
				Function: model.FunctionDefinitionParam{Name: "write_file", Arguments: []byte(a)},
			}},
		}
	}
	fake := &fakeView{
		records: []string{
			engineWireToolRecord(t, "delta", mk(args[:5])),
			engineWireToolRecord(t, "delta", mk(args[5:])),
			engineWireToolRecord(t, "message", mk(args)),
			engineWireToolRecord(t, "message", model.Message{Role: "tool", ToolID: "t1", Content: `{"BytesWritten":44}`}),
		},
		toolMappers: `[{"name":"write_file","in":["Path"],"out":["BytesWritten"]}]`,
	}
	ft := NewTui(fake)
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
}

func TestFetchToolMappersPreservesEmptyVsNilSlices(t *testing.T) {
	ft := NewTui(&fakeView{
		toolMappers: `[{"name":"todo_write","in":[],"out":["message"]},{"name":"grep","in":["Path","Regex"],"out":null}]`,
	})
	todo := ft.toolRender.mapper("todo_write")
	if todo == nil || todo.In == nil || len(todo.In) != 0 {
		t.Fatalf("todo_write In must remain non-nil empty slice, got %#v", todo)
	}
	if rows := ft.toolRender.argRows("todo_write", []byte(`{"todos":[]}`)); len(rows) != 0 {
		t.Fatalf("empty In whitelist must hide all arg rows, got %#v", rows)
	}
	grep := ft.toolRender.mapper("grep")
	if grep == nil || grep.Out != nil {
		t.Fatalf("grep Out must remain nil, got %#v", grep)
	}
	keys := ft.toolRender.orderedKeys("grep", map[string]any{"10": "a", "2": "b", "0": "c"}, false)
	if strings.Join(keys, ",") != "0,2,10" {
		t.Fatalf("nil Out must keep numeric fallback order, got %v", keys)
	}
}
