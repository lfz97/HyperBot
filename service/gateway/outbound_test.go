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
		if strings.Contains(engines[id].startedCfgs[0].AgentPrompt, "# IM Channel Context") {
			t.Fatalf("gateway must not inject IM Channel Context into agent %q prompt", id)
		}
	}

	tl, _ := findTool(seenOpts["main"].HostTools, api.SendMessageToolName)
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

	// 2. 无出站适配器认领（如纯 TUI 模式）：成功返回 status=sent、写入 RecOutbound 并广播 EventOutbound + EventRecord。
	stream, unsub := gw.SubscribeStream(16)
	defer unsub()

	resAny, err := callable.Call(invCtx, []byte(`{"text":"progress 50%"}`))
	if err != nil {
		t.Fatalf("unclaimed send_message failed: %v", err)
	}
	resMap := resAny.(map[string]string)
	if resMap["status"] != "sent" {
		t.Fatalf("unclaimed result = %+v", resMap)
	}
	if _, hasChan := resMap["channel"]; hasChan {
		t.Fatalf("unclaimed result must not fabricate channel: %+v", resMap)
	}

	recs := gw.Records(key)
	if len(recs) != 1 || recs[0].Type != api.RecOutbound || recs[0].Text != "progress 50%" {
		t.Fatalf("room records = %+v, want 1 RecOutbound", recs)
	}

	var gotTypes []string
	for len(gotTypes) < 2 {
		select {
		case ev := <-stream:
			gotTypes = append(gotTypes, ev.Type)
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for events, got %v", gotTypes)
		}
	}
	if gotTypes[0] != api.EventOutbound || gotTypes[1] != api.EventRecord {
		t.Fatalf("event sequence = %v, want [outbound record]", gotTypes)
	}

	// 3. 适配器认领：返回 channel 与 message_id 并附带附件记录。
	absFile := filepath.Join(t.TempDir(), "report.pdf")
	unregClaim := gw.RegisterOutboundHandler(func(_ context.Context, ev api.GatewayEvent) (api.OutboundResult, error) {
		if ev.Outbound == nil || ev.Outbound.FilePath != absFile {
			return api.OutboundResult{}, nil
		}
		return api.OutboundResult{Handled: true, Channel: "qq:1001", MessageID: "m-88"}, nil
	})
	resAny, err = callable.Call(invCtx, []byte(`{"text":"report attached","file_path":"`+filepath.ToSlash(absFile)+`"}`))
	if err != nil {
		t.Fatalf("claimed send_message failed: %v", err)
	}
	resMap = resAny.(map[string]string)
	if resMap["status"] != "sent" || resMap["channel"] != "qq:1001" || resMap["message_id"] != "m-88" {
		t.Fatalf("claimed result = %+v", resMap)
	}
	unregClaim()

	// 4. 适配器发送失败：工具直接报错，不得污染房间记录。
	beforeCount := len(gw.Records(key))
	unregFail := gw.RegisterOutboundHandler(func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
		return api.OutboundResult{}, errors.New("im send failed")
	})
	if _, err := callable.Call(invCtx, []byte(`{"text":"should fail"}`)); err == nil || !strings.Contains(err.Error(), "im send failed") {
		t.Fatalf("expected outbound error, got %v", err)
	}
	unregFail()
	if got := len(gw.Records(key)); got != beforeCount {
		t.Fatalf("failed send_message polluted records: %d -> %d", beforeCount, got)
	}

	// 5. SessionSnapshot 原子反映记录、Todo、排队与最新 Notice。
	engines["main"].currentSink().OnTodoSnapshot(engine.EventScope{UserID: key.UserID, SessionID: key.SessionID}, []todo.Item{
		{Content: "step 1", Status: todo.StatusInProgress},
	})
	gw.setGlobalNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: api.NoticeCodeConfigReloaded})

	snap := gw.SessionSnapshot(key)
	if snap.Version == 0 || len(snap.Records) != 2 || len(snap.Todos) != 1 || snap.Notice.Code != api.NoticeCodeConfigReloaded {
		t.Fatalf("unexpected SessionSnapshot: %+v", snap)
	}
}
