package session

import (
	"context"
	"strings"
	"testing"
	"time"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/tiktoken"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

func TestCheckTokenThresholdPercent(t *testing.T) {
	if CheckTokenThresholdPercent != 0.70 {
		t.Fatalf("CheckTokenThresholdPercent = %v, want 0.70", CheckTokenThresholdPercent)
	}
}

func TestNewSummarizerThresholdDecision(t *testing.T) {
	m := config.Model{
		APIType:       "openai",
		Model:         "deepseek-v4.1-flash",
		ContextWindow: 10000,
	}
	counter, err := tiktoken.New(m.Model)
	if err != nil {
		t.Fatalf("tiktoken: %v", err)
	}

	makeTurn := func(turnID int, text string) []event.Event {
		now := time.Now()
		return []event.Event{
			{
				ID:        "u-" + text[:4],
				Author:    "user",
				Timestamp: now,
				Response: &model.Response{
					Choices: []model.Choice{{Message: model.NewUserMessage(text)}},
				},
			},
			{
				ID:        "a-" + text[:4],
				Author:    "HyperBot",
				Timestamp: now,
				Response: &model.Response{
					Choices: []model.Choice{{Message: model.NewAssistantMessage("ok")}},
				},
			},
		}
	}

	// cl100k_base 下每块约 3200 tokens
	chunk := strings.Repeat("alpha beta gamma delta ", 800)
	chunkToks, err := counter.CountTokens(context.Background(), model.NewUserMessage(chunk))
	if err != nil || chunkToks < 3000 || chunkToks > 3500 {
		t.Fatalf("unexpected chunk token count: %d (err=%v)", chunkToks, err)
	}

	buildSess := func(priorTurns int) *session.Session {
		sess := session.NewSession("HyperBot", "u", "s")
		for i := 0; i < priorTurns; i++ {
			sess.Events = append(sess.Events, makeTurn(i, chunk)...)
		}
		// 当轮对话（约 3200 tokens）应被 WithSkipRecentContext 跳过
		sess.Events = append(sess.Events, makeTurn(priorTurns, chunk)...)
		return sess
	}

	prodSum, ok := NewSummarizer(m, nil).(summary.ContextAwareSummarizer)
	if !ok {
		t.Fatal("NewSummarizer must implement summary.ContextAwareSummarizer")
	}
	customSum, ok := NewSummarizerWithThreshold(m, nil, 0.80).(summary.ContextAwareSummarizer)
	if !ok {
		t.Fatal("NewSummarizerWithThreshold must implement summary.ContextAwareSummarizer")
	}

	invCtx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
		Model: &fixedWindowModel{window: 10000},
	})

	// 2 轮历史（约 64% < 70%）+ 当轮跳过，0.70 阈值不应触发
	if prodSum.ShouldSummarizeWithContext(invCtx, buildSess(2)) {
		t.Fatal("0.70 threshold should not trigger when prior history is ~64% and active turn is skipped")
	}

	// 4 轮半块历史落在 70%~80% 区间（当轮跳过），验证 0.70 触发而 0.80 不触发
	halfChunk := strings.Repeat("alpha beta gamma delta ", 450)
	halfToks, _ := counter.CountTokens(context.Background(), model.NewUserMessage(halfChunk))
	sess72 := session.NewSession("HyperBot", "u", "s-72")
	for i := 0; i < 4; i++ {
		sess72.Events = append(sess72.Events, makeTurn(i, halfChunk)...)
	}
	sess72.Events = append(sess72.Events, makeTurn(99, chunk)...)
	priorEst := 4 * halfToks
	if priorEst <= 7000 || priorEst >= 8000 {
		t.Fatalf("expected prior tokens between 7000 and 8000, got %d", priorEst)
	}

	if !prodSum.ShouldSummarizeWithContext(invCtx, sess72) {
		t.Fatalf("0.70 threshold should trigger for ~%d prior tokens on 10000 window", priorEst)
	}
	if customSum.ShouldSummarizeWithContext(invCtx, sess72) {
		t.Fatalf("0.80 custom threshold should not trigger for ~%d prior tokens on 10000 window", priorEst)
	}
}

type fixedWindowModel struct{ window int }

func (m *fixedWindowModel) Info() model.Info {
	return model.Info{Name: "deepseek-v4.1-flash", ContextWindow: m.window}
}

func (m *fixedWindowModel) GenerateContent(context.Context, *model.Request) (<-chan *model.Response, error) {
	ch := make(chan *model.Response)
	close(ch)
	return ch, nil
}
