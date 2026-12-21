package engine

import (
	"context"
	"testing"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func hasToolNamed(tools []tool.Tool, name string) bool {
	for _, tl := range tools {
		if d := tl.Declaration(); d != nil && d.Name == name {
			return true
		}
	}
	return false
}

func TestWithToolFilterAppliesOnlyToMainAgentByInvocationSession(t *testing.T) {
	sendMsgTool := function.NewFunctionTool(
		func(_ context.Context, _ struct{}) (string, error) { return "ok", nil },
		function.WithName("send_message"),
		function.WithDescription("send outbound message"),
	)
	otherTool := function.NewFunctionTool(
		func(_ context.Context, _ struct{}) (string, error) { return "ok", nil },
		function.WithName("other_host_tool"),
		function.WithDescription("other host tool"),
	)

	filter := func(ctx context.Context, tl tool.Tool) bool {
		if tl == nil || tl.Declaration() == nil || tl.Declaration().Name != "send_message" {
			return true
		}
		inv, ok := agent.InvocationFromContext(ctx)
		if !ok || inv == nil || inv.Session == nil {
			return false
		}
		return inv.Session.UserID == "im-user"
	}

	eng := New(
		WithHostTools(sendMsgTool, otherTool),
		WithToolFilter(filter),
	)
	modelCfg := config.Model{
		APIType:       config.APITypeOpenAI,
		Model:         "gpt-4o",
		BaseURL:       "https://api.example.com/v1",
		APIKey:        "sk-test",
		MaxTokens:     1024,
		ContextWindow: 128000,
	}

	mainAg, err := eng.runtime.initMainAgentWith(modelCfg, nil)
	if err != nil {
		t.Fatalf("initMainAgentWith: %v", err)
	}
	workerAg, err := eng.runtime.initWorkerWith(modelCfg, nil)
	if err != nil {
		t.Fatalf("initWorkerWith: %v", err)
	}

	imInv := agent.NewInvocation(agent.WithInvocationSession(&session.Session{UserID: "im-user", ID: "im-sess"}))
	imCtx := agent.NewInvocationContext(context.Background(), imInv)
	imTools, _ := mainAg.InvocationToolSurface(imCtx, imInv)
	if !hasToolNamed(imTools, "send_message") || !hasToolNamed(imTools, "other_host_tool") {
		t.Fatalf("IM invocation must expose both send_message and other_host_tool; got send=%v other=%v",
			hasToolNamed(imTools, "send_message"), hasToolNamed(imTools, "other_host_tool"))
	}

	tuiInv := agent.NewInvocation(agent.WithInvocationSession(&session.Session{UserID: "tui-user", ID: "tui-sess"}))
	tuiCtx := agent.NewInvocationContext(context.Background(), tuiInv)
	tuiTools, _ := mainAg.InvocationToolSurface(tuiCtx, tuiInv)
	if hasToolNamed(tuiTools, "send_message") {
		t.Fatal("TUI invocation must exclude send_message")
	}
	if !hasToolNamed(tuiTools, "other_host_tool") {
		t.Fatal("TUI invocation must keep other_host_tool")
	}

	workerTools, _ := workerAg.InvocationToolSurface(imCtx, imInv)
	if hasToolNamed(workerTools, "send_message") || hasToolNamed(workerTools, "other_host_tool") {
		t.Fatalf("Worker must expose neither host tool; got send=%v other=%v",
			hasToolNamed(workerTools, "send_message"), hasToolNamed(workerTools, "other_host_tool"))
	}
}
