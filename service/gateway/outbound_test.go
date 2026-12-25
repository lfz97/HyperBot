package gateway

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

func findTool(tools []tool.Tool, name string) (tool.Tool, bool) {
	for _, tl := range tools {
		if d := tl.Declaration(); d != nil && d.Name == name {
			return tl, true
		}
	}
	return nil, false
}

func TestSendMessageToolChannelAgnosticAndSessionSnapshot(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-test"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["ops"] = AgentConfig{Name: "Ops", Model: DefaultModelPreset}

	engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
	gw, seenOpts := newHostToolGateway(t, cfg, engines)

	for _, id := range []string{"main", "ops"} {
		mustEnsureAgent(t, gw, id)
		if _, ok := findTool(seenOpts[id].HostTools, api.SendMessageToolName); !ok {
			t.Fatalf("agent %q must receive channel-agnostic %s tool", id, api.SendMessageToolName)
		}
		if seenOpts[id].ToolFilter == nil {
			t.Fatalf("agent %q must receive non-nil ToolFilter", id)
		}
		if strings.Contains(engines[id].startedCfgs[0].AgentPrompt, "# IM Channel Context") {
			t.Fatalf("gateway must not inject IM Channel Context into agent %q prompt", id)
		}
	}

	tl, _ := findTool(seenOpts["main"].HostTools, api.SendMessageToolName)
	otherTool, ok := findTool(seenOpts["main"].HostTools, GatewayListAgentsToolName)
	if !ok {
		t.Fatal(GatewayListAgentsToolName + " tool missing")
	}
	filter := seenOpts["main"].ToolFilter
	callable := tl.(tool.CallableTool)
	key := api.SessionKey{AgentID: "main", UserID: "tui-u1", SessionID: "sess-1"}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{UserID: key.UserID, ID: key.SessionID}),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-1"}),
	)
	invCtx := agent.NewInvocationContext(context.Background(), inv)

	// 1. 参数校验：空内容、相对路径、非法 media_type 均报错。
	if _, err := callable.Call(invCtx, []byte(`{}`)); err == nil {
		t.Fatal("empty send_message must error")
	}
	if _, err := callable.Call(invCtx, []byte(`{"file_path":"relative/a.png"}`)); err == nil {
		t.Fatal("relative file_path must error")
	}
	if _, err := callable.Call(invCtx, []byte(`{"text":"x","media_type":"invalid"}`)); err == nil {
		t.Fatal("invalid media_type must error")
	}

	// 2. 无出站适配器认领（如纯 TUI 模式）：ToolFilter 隐藏 send_message（保留其他工具），直接调用报错且写入 0 条记录。
	if filter(invCtx, tl) {
		t.Fatal("ToolFilter must hide send_message when no handler claims CanDeliver(key)")
	}
	if !filter(invCtx, otherTool) {
		t.Fatal("ToolFilter must allow non-send_message tools")
	}
	if _, err := callable.Call(invCtx, []byte(`{"text":"progress 50%"}`)); err == nil || !strings.Contains(err.Error(), "no outbound channel available") {
		t.Fatalf("unclaimed send_message error = %v, want no outbound channel available", err)
	}
	if recs := gw.Records(key); len(recs) != 0 {
		t.Fatalf("unclaimed send_message wrote records: %+v, want 0", recs)
	}

	// 3. 适配器认领：ToolFilter 放行，调用返回 channel_id 与 message_id，发射 EventOutbound 且不写 RecOutbound。
	stream, unsub := gw.SubscribeStream("", 16)
	defer unsub()

	absFile := filepath.Join(t.TempDir(), "report.pdf")
	unregClaim := gw.RegisterOutboundHandler(api.OutboundHandlerFunc{
		CanDeliverFunc: func(got api.SessionKey) bool {
			return got == key
		},
		DeliverFunc: func(_ context.Context, ev api.GatewayEvent) (api.OutboundResult, error) {
			if ev.Outbound == nil || ev.Outbound.FilePath != absFile {
				return api.OutboundResult{}, nil
			}
			return api.OutboundResult{Handled: true, ChannelID: "qq:1001", MessageID: "m-88"}, nil
		},
	})
	if !filter(invCtx, tl) {
		t.Fatal("ToolFilter must expose send_message when handler claims CanDeliver(key)")
	}
	resAny, err := callable.Call(invCtx, []byte(`{"text":"report attached","file_path":"`+filepath.ToSlash(absFile)+`"}`))
	if err != nil {
		t.Fatalf("claimed send_message failed: %v", err)
	}
	resMap := resAny.(map[string]string)
	if resMap["status"] != "sent" || resMap["channel_id"] != "qq:1001" || resMap["message_id"] != "m-88" {
		t.Fatalf("claimed result = %+v", resMap)
	}
	select {
	case ev := <-stream:
		if ev.Type != api.EventOutbound {
			t.Fatalf("stream event = %q, want %q", ev.Type, api.EventOutbound)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for EventOutbound")
	}
	if recs := gw.Records(key); len(recs) != 0 {
		t.Fatalf("claimed send_message must write 0 RecOutbound records, got %+v", recs)
	}
	unregClaim()
	if filter(invCtx, tl) {
		t.Fatal("ToolFilter must hide send_message again after handler unregisters")
	}

	// 4. 适配器发送失败：工具直接报错，不得污染房间记录。
	unregFail := gw.RegisterOutboundHandler(api.OutboundHandlerFunc{
		CanDeliverFunc: func(got api.SessionKey) bool { return got == key },
		DeliverFunc: func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
			return api.OutboundResult{}, errors.New("im send failed")
		},
	})
	if _, err := callable.Call(invCtx, []byte(`{"text":"should fail"}`)); err == nil || !strings.Contains(err.Error(), "im send failed") {
		t.Fatalf("expected outbound error, got %v", err)
	}
	unregFail()
	if got := len(gw.Records(key)); got != 0 {
		t.Fatalf("failed send_message polluted records: %d", got)
	}

	// 5. SessionSnapshot 原子反映 Seq、Todo 与最新 Notice（且无伪造 RecOutbound）。
	engines["main"].currentSink().OnTodoSnapshot(engine.EventScope{UserID: key.UserID, SessionID: key.SessionID}, []todo.Item{
		{Content: "step 1", Status: todo.StatusInProgress},
	})
	gw.setGlobalNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: api.NoticeCodeConfigReloaded})

	snap := gw.SessionSnapshot(key)
	if snap.Seq == 0 || len(snap.Records) != 0 || len(snap.Todos) != 1 || snap.Notice.Code != api.NoticeCodeConfigReloaded {
		t.Fatalf("unexpected SessionSnapshot: %+v", snap)
	}
	if desc := tl.Declaration().Description; !strings.Contains(desc, "fallback") || !strings.Contains(desc, "final answer") {
		t.Fatalf("send_message description must warn about disabled fallback and sending final answer: %q", desc)
	}
}
