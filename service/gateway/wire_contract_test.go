package gateway

// wire 契约：网关侧的 JSON 形状必须与 testdata/wire 下的固定样本一致；
// service/tui 的 wire_contract_test.go 用同一批样本反序列化，两边任何一侧
// 改字段名都会立刻暴露。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func decodeJSON(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	return v
}

func TestWireFixturesMatchGatewayStructs(t *testing.T) {
	ts := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	cases := map[string]any{
		"runstate.json":   RunState{Running: true, Fatal: &Fatal{Text: "boom"}},
		"notice.json":     engine.Notice{Kind: engine.NoticeWarning, Code: "busy_new", SetAt: ts},
		"startup.json":    StartupInfo{Model: "deepseek-reasoner", ContextWindow: 128000, Endpoint: "api.example.com", CWD: "~/workspace", Tools: 12, Skills: 3, MCP: 1, Agent: "main", Session: "abcd1234"},
		"resumeitem.json":  ResumeItem{ID: "s-1", Title: "hello", UpdatedAt: "12-11 20:00", Current: true, Workspace: "/tmp/ws"},
		"bootstrap.json":   BootstrapState{State: BootReady, Agents: []AgentSummary{{ID: "main", Name: "HyperBot", Model: "default", Running: true}}},
		"modelpreset.json": ModelPresetItem{Preset: "claude", Model: "claude-sonnet-4-6", APIType: "anthropic", ContextWindow: 200000, Vision: true, Current: true},
		"record.json": wireRecord{
			Type: engine.RecMessage,
			Msg: &model.Message{
				Role:             model.RoleAssistant,
				Content:          "done",
				ReasoningContent: "thinking",
				ToolID:           "call-0",
				ToolCalls: []model.ToolCall{{
					Type:     "function",
					ID:       "call-1",
					Function: model.FunctionDefinitionParam{Name: "read_file", Arguments: []byte(`{"Path":"a.go"}`)},
				}},
			},
		},
	}
	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join("testdata", "wire", name))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			got, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !reflect.DeepEqual(decodeJSON(t, want), decodeJSON(t, got)) {
				t.Fatalf("fixture drift:\nwant %s\ngot  %s", want, got)
			}
		})
	}
}
