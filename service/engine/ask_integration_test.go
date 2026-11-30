package engine

// 与真实框架的集成验证：确认 trpc-agent-go v1.12.0 的 external tool 语义
// 与我们的假设一致——ask_user 被 defer、本轮结束且没有 tool result；
// 下一轮用 role=tool（多个调用经 UserMessageRewriter）续跑，模型能看到答案。
// 模型用脚本桩，不触网络。

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/engine/tools/askuser"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// scriptedModel 第一次调用返回两条 ask_user 调用，之后返回最终回答。
type scriptedModel struct {
	mu    sync.Mutex
	calls int
	reqs  []*model.Request
}

func (m *scriptedModel) Info() model.Info { return model.Info{Name: "scripted"} }

func (m *scriptedModel) GenerateContent(_ context.Context, req *model.Request) (<-chan *model.Response, error) {
	m.mu.Lock()
	m.calls++
	call := m.calls
	m.reqs = append(m.reqs, req)
	m.mu.Unlock()

	ch := make(chan *model.Response, 1)
	switch call {
	case 1:
		ch <- &model.Response{
			ID:     "resp-1",
			Object: model.ObjectTypeChatCompletion,
			Done:   true,
			Choices: []model.Choice{{Index: 0, Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{
						ID:   "call-1",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      askuser.ToolName,
							Arguments: []byte(`{"questions":[{"question":"Which DB?"}]}`),
						},
					},
					{
						ID:   "call-2",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      askuser.ToolName,
							Arguments: []byte(`{"questions":[{"question":"Which port?"}]}`),
						},
					},
				},
			}}},
		}
	default:
		ch <- &model.Response{
			ID:     "resp-2",
			Object: model.ObjectTypeChatCompletion,
			Done:   true,
			Choices: []model.Choice{{Index: 0, Message: model.Message{
				Role:    model.RoleAssistant,
				Content: "Using Postgres on 5432.",
			}}},
		}
	}
	close(ch)
	return ch, nil
}

func (m *scriptedModel) requests() []*model.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*model.Request(nil), m.reqs...)
}

func collectEvents(t *testing.T, ch <-chan *event.Event) []*event.Event {
	t.Helper()
	var out []*event.Event
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timeout:
			t.Fatal("事件流超时未结束")
		}
	}
}

func TestFrameworkExternalToolIntegration(t *testing.T) {
	mdl := &scriptedModel{}
	ag := llmagent.New("mock-agent", llmagent.WithModel(mdl))
	svc := inmemory.NewSessionService()
	r := runner.NewRunner("app", ag, runner.WithSessionService(svc))
	defer r.Close()

	ctx := context.Background()
	ext := []agent.RunOption{agent.WithExternalTools([]tool.Tool{askuser.New()})}

	// 第一轮：模型请求 ask_user，框架不得执行它，也不得产生 tool result。
	ch, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("help me choose"), ext...)
	if err != nil {
		t.Fatalf("第一轮 Run 失败: %v", err)
	}
	events := collectEvents(t, ch)
	var toolResults, toolCalls int
	for _, ev := range events {
		if ev.Response == nil {
			continue
		}
		for _, choice := range ev.Response.Choices {
			if choice.Message.Role == model.RoleTool {
				toolResults++
			}
			if len(choice.Message.ToolCalls) > 0 {
				toolCalls += len(choice.Message.ToolCalls)
			}
		}
	}
	if toolCalls != 2 {
		t.Fatalf("第一轮应暴露 2 条 ask_user 调用, got %d", toolCalls)
	}
	if toolResults != 0 {
		t.Fatalf("external tool 不得被执行（不应有 tool result）, got %d", toolResults)
	}

	// 第二轮：调用方回填两条 role=tool，经 rewriter 一次投递。
	toolMsgs := []model.Message{
		model.NewToolMessage("call-1", askuser.ToolName, `{"answers":[{"question":"Which DB?","answer":"Postgres","answered":true}]}`),
		model.NewToolMessage("call-2", askuser.ToolName, `{"answers":[{"question":"Which port?","answer":"5432","answered":true}]}`),
	}
	ch, err = r.Run(ctx, "u1", "s1", toolMsgs[len(toolMsgs)-1],
		append(ext, agent.WithUserMessageRewriter(
			func(context.Context, *agent.UserMessageRewriteArgs) ([]model.Message, error) {
				return toolMsgs, nil
			},
		))...,
	)
	if err != nil {
		t.Fatalf("第二轮 Run 失败: %v", err)
	}
	events = collectEvents(t, ch)
	var final string
	for _, ev := range events {
		if ev.Response == nil || ev.Response.IsPartial {
			continue
		}
		for _, choice := range ev.Response.Choices {
			if choice.Message.Role == model.RoleAssistant && choice.Message.Content != "" {
				final = choice.Message.Content
			}
		}
	}
	if !strings.Contains(final, "Postgres") {
		t.Fatalf("最终回答未生成, got %q", final)
	}

	// 模型第二次请求里必须同时包含两条 tool 结果（否则 rewriter 没起作用）。
	reqs := mdl.requests()
	if len(reqs) < 2 {
		t.Fatalf("模型调用次数不足: %d", len(reqs))
	}
	var seen int
	for _, m := range reqs[len(reqs)-1].Messages {
		if m.Role == model.RoleTool && (m.ToolID == "call-1" || m.ToolID == "call-2") {
			seen++
		}
	}
	if seen != 2 {
		t.Fatalf("续跑请求应包含两条 tool 结果, got %d", seen)
	}
}
