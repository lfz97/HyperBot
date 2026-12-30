package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/tiktoken"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestCompactionTokenThresholds(t *testing.T) {
	tests := []struct {
		contextWindow int
		wantPass1     int
		wantPass2     int
	}{
		{contextWindow: 1000000, wantPass1: 32768, wantPass2: 24576},
		{contextWindow: 500000, wantPass1: 32768, wantPass2: 24576},
		{contextWindow: 499999, wantPass1: 24576, wantPass2: 16384},
		{contextWindow: 200000, wantPass1: 24576, wantPass2: 16384},
		{contextWindow: 128000, wantPass1: 24576, wantPass2: 16384},
		{contextWindow: 127999, wantPass1: 8192, wantPass2: 8192},
		{contextWindow: 64000, wantPass1: 8192, wantPass2: 8192},
		{contextWindow: 8192, wantPass1: 8192, wantPass2: 8192},
		{contextWindow: 0, wantPass1: 8192, wantPass2: 8192},
		{contextWindow: -1, wantPass1: 8192, wantPass2: 8192},
	}
	for _, tc := range tests {
		p1, p2 := compactionTokenThresholds(tc.contextWindow)
		if p1 != tc.wantPass1 || p2 != tc.wantPass2 {
			t.Errorf("compactionTokenThresholds(%d) = (%d, %d), want (%d, %d)",
				tc.contextWindow, p1, p2, tc.wantPass1, tc.wantPass2)
		}
	}
}

func TestBuildAgentDisablesOnDemandSessionTools(t *testing.T) {
	e := newAgentTopologyEngine(t)
	e.runtime.config.Store(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "deepseek-v4.1-flash",
		MaxTokens:     50000,
		ContextWindow: 1000000,
	}})

	counter := newTokenCounter(e.runtime.config.Load().Model.Model)
	main, err := e.runtime.initMainAgentWith(e.runtime.config.Load().Model, counter)
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	worker, err := e.runtime.initWorkerWith(e.runtime.config.Load().Model, counter)
	if err != nil {
		t.Fatalf("initWorker: %v", err)
	}

	inv := &agent.Invocation{
		Session: session.NewSession("HyperBot", "u", "s"),
	}
	for label, ag := range map[string]*llmagent.LLMAgent{"main": main, "worker": worker} {
		staticSet := toolNameSet(ag.Tools())
		invSet := toolNameSet(ag.FilterTools(agent.NewInvocationContext(context.Background(), inv)))
		for _, forbidden := range []string{"session_load", "session_search"} {
			if staticSet[forbidden] {
				t.Errorf("%s static tools unexpectedly expose %q", label, forbidden)
			}
			if invSet[forbidden] {
				t.Errorf("%s invocation tools unexpectedly expose %q", label, forbidden)
			}
		}
	}
}

type scriptedModel struct {
	contextWindow int
	mu            sync.Mutex
	requests      []*model.Request
	step          int
	toolPayloads  map[string]string
}

func (m *scriptedModel) Info() model.Info {
	return model.Info{Name: "deepseek-v4.1-flash", ContextWindow: m.contextWindow}
}

func (m *scriptedModel) GenerateContent(_ context.Context, req *model.Request) (<-chan *model.Response, error) {
	m.mu.Lock()
	m.requests = append(m.requests, req)
	step := m.step
	m.step++
	m.mu.Unlock()

	ch := make(chan *model.Response, 1)
	var resp *model.Response
	switch step {
	case 0:
		resp = &model.Response{
			ID:   "resp-0",
			Done: true,
			Choices: []model.Choice{{
				Index: 0,
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						Type: "function",
						ID:   "call-medium",
						Function: model.FunctionDefinitionParam{
							Name:      "dummy_fetch",
							Arguments: []byte(`{"key":"medium"}`),
						},
					}},
				},
			}},
		}
	case 3:
		resp = &model.Response{
			ID:   "resp-3",
			Done: true,
			Choices: []model.Choice{{
				Index: 0,
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						Type: "function",
						ID:   "call-huge",
						Function: model.FunctionDefinitionParam{
							Name:      "dummy_fetch",
							Arguments: []byte(`{"key":"huge"}`),
						},
					}},
				},
			}},
		}
	default:
		resp = &model.Response{
			ID:   fmt.Sprintf("resp-%d", step),
			Done: true,
			Choices: []model.Choice{{
				Index:   0,
				Message: model.NewAssistantMessage(fmt.Sprintf("ack-%d", step)),
			}},
		}
	}
	ch <- resp
	close(ch)
	return ch, nil
}

func TestContextCompactionOptionsBehavioral1M(t *testing.T) {
	counter, err := tiktoken.New("deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("tiktoken: %v", err)
	}
	ctx := context.Background()

	mediumPayload := "MEDIUM_HEAD\n" + strings.Repeat("alpha beta gamma delta ", 3000) + "\nMEDIUM_TAIL"
	medToks, _ := counter.CountTokens(ctx, model.Message{Role: model.RoleTool, ToolName: "dummy_fetch", Content: mediumPayload})
	if medToks <= 8192 || medToks >= 24576 {
		t.Fatalf("expected medium payload between 8192 and 24576 tokens, got %d", medToks)
	}

	hugePayload := "HUGE_HEAD\n" + strings.Repeat("alpha beta gamma delta ", 7000) + "\nHUGE_TAIL"
	hugeToks, _ := counter.CountTokens(ctx, model.Message{Role: model.RoleTool, ToolName: "dummy_fetch", Content: hugePayload})
	if hugeToks <= 24576 {
		t.Fatalf("expected huge payload > 24576 tokens, got %d", hugeToks)
	}

	payloads := map[string]string{"medium": mediumPayload, "huge": hugePayload}
	fetchTool := function.NewFunctionTool(
		func(_ context.Context, in struct {
			Key string `json:"key"`
		}) (string, error) {
			return payloads[in.Key], nil
		},
		function.WithName("dummy_fetch"),
		function.WithDescription("Returns test fixture payload by key"),
	)

	sm := &scriptedModel{contextWindow: 1000000, toolPayloads: payloads}
	opts := []llmagent.Option{
		llmagent.WithModel(sm),
		llmagent.WithTools([]tool.Tool{fetchTool}),
	}
	opts = append(opts, contextCompactionOptions(1000000, counter)...)

	ag := llmagent.New("compact-test", opts...)
	sessSvc := inmemory.NewSessionService()
	defer sessSvc.Close()
	r := runner.NewRunner("compact-app", ag, runner.WithSessionService(sessSvc))
	defer r.Close()

	runTurn := func(msg string) {
		t.Helper()
		runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		ch, runErr := r.Run(runCtx, "u", "s-1m", model.NewUserMessage(msg), agent.WithRequestID("req-"+msg))
		if runErr != nil {
			t.Fatalf("r.Run(%q): %v", msg, runErr)
		}
		for ev := range ch {
			if ev != nil && ev.Error != nil {
				t.Fatalf("turn %q error: %v", msg, ev.Error)
			}
		}
	}

	runTurn("t1")
	runTurn("t2")
	runTurn("t3")

	sm.mu.Lock()
	defer sm.mu.Unlock()
	if len(sm.requests) < 5 {
		t.Fatalf("expected >=5 model requests, got %d", len(sm.requests))
	}

	req4 := sm.requests[4]
	if _, hasLoad := req4.Tools["session_load"]; hasLoad {
		t.Fatal("req4 must not expose session_load tool")
	}
	if _, hasSearch := req4.Tools["session_search"]; hasSearch {
		t.Fatal("req4 must not expose session_search tool")
	}

	var sawMediumIntact, sawHugeTruncated bool
	for _, msg := range req4.Messages {
		if msg.Role != model.RoleTool {
			continue
		}
		if strings.Contains(msg.Content, "MEDIUM_HEAD") && strings.Contains(msg.Content, "MEDIUM_TAIL") {
			if strings.Contains(msg.Content, "[elided]") || strings.Contains(msg.Content, "characters truncated") {
				t.Fatalf("12K medium tool result in 1M window must stay uncompacted, got: %.120q", msg.Content)
			}
			sawMediumIntact = true
		}
		if strings.Contains(msg.Content, "HUGE_HEAD") {
			if !strings.Contains(msg.Content, "characters truncated") || !strings.Contains(msg.Content, "HUGE_TAIL") {
				t.Fatalf("28K huge tool result must be Pass-2 head+tail truncated, got len=%d", len(msg.Content))
			}
			if strings.Contains(msg.Content, "session_load") {
				t.Fatalf("Pass-2 truncation hint must not advertise disabled session_load, got: %.200q", msg.Content[len(msg.Content)-200:])
			}
			sawHugeTruncated = true
		}
	}
	if !sawMediumIntact {
		t.Fatal("expected Turn 1's 12K tool output to remain intact in Turn 3 request")
	}
	if !sawHugeTruncated {
		t.Fatal("expected Turn 3's 28K tool output to be head+tail truncated by Pass 2")
	}
}

type countingSummaryModel struct {
	mu    sync.Mutex
	calls int
}

func (m *countingSummaryModel) Info() model.Info {
	return model.Info{Name: "deepseek-v4.1-flash", ContextWindow: 32000}
}

func (m *countingSummaryModel) GenerateContent(_ context.Context, _ *model.Request) (<-chan *model.Response, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	m.mu.Unlock()

	ch := make(chan *model.Response, 1)
	ch <- &model.Response{
		ID:   fmt.Sprintf("sum-%d", n),
		Done: true,
		Choices: []model.Choice{{
			Index:   0,
			Message: model.NewAssistantMessage(fmt.Sprintf("compact summary #%d", n)),
		}},
	}
	close(ch)
	return ch, nil
}

type singleTurnLoopModel struct {
	contextWindow int
	mu            sync.Mutex
	step          int
	totalToolStep int
}

func (m *singleTurnLoopModel) Info() model.Info {
	return model.Info{Name: "deepseek-v4.1-flash", ContextWindow: m.contextWindow}
}

func (m *singleTurnLoopModel) GenerateContent(_ context.Context, _ *model.Request) (<-chan *model.Response, error) {
	m.mu.Lock()
	step := m.step
	m.step++
	m.mu.Unlock()

	ch := make(chan *model.Response, 1)
	if step < m.totalToolStep {
		ch <- &model.Response{
			ID:   fmt.Sprintf("loop-%d", step),
			Done: true,
			Choices: []model.Choice{{
				Index: 0,
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						Type: "function",
						ID:   fmt.Sprintf("call-%d", step),
						Function: model.FunctionDefinitionParam{
							Name:      "big_step",
							Arguments: []byte(`{}`),
						},
					}},
				},
			}},
		}
	} else {
		ch <- &model.Response{
			ID:   "loop-final",
			Done: true,
			Choices: []model.Choice{{
				Index:   0,
				Message: model.NewAssistantMessage("finished"),
			}},
		}
	}
	close(ch)
	return ch, nil
}

type boundarySpySessionService struct {
	*inmemory.SessionService
	mu         sync.Mutex
	boundaries []string
}

func (s *boundarySpySessionService) CreateSessionSummary(ctx context.Context, sess *session.Session, filterKey string, force bool) error {
	err := s.SessionService.CreateSessionSummary(ctx, sess, filterKey, force)
	if err == nil && sess != nil && sess.Summaries != nil {
		if sum := sess.Summaries[filterKey]; sum != nil && sum.Boundary != nil && sum.Boundary.LastEventID != "" {
			s.mu.Lock()
			s.boundaries = append(s.boundaries, sum.Boundary.LastEventID)
			s.mu.Unlock()
		}
	}
	return err
}

// TestSingleTurnRollingCompactionAdvancesBoundaryTwice 验证无 WithSkipRecentContext 时，
// 单轮超长工具调用循环可以连续多次触发摘要并推进 boundary，不再卡死在 boundary_unmapped。
func TestSingleTurnRollingCompactionAdvancesBoundaryTwice(t *testing.T) {
	const window = 32000
	counter, err := tiktoken.New("deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("tiktoken: %v", err)
	}
	summary.SetTokenCounter(counter)

	sumModel := &countingSummaryModel{}
	summarizer := summary.NewSummarizer(
		sumModel,
		summary.WithContextThreshold(summary.WithContextThresholdRatio(0.70)),
		summary.WithMaxSummaryWords(500),
		summary.WithToolResultFormatter(func(msg model.Message) string {
			content := strings.TrimSpace(msg.Content)
			runes := []rune(content)
			if len(runes) > 1000 {
				content = string(runes[:500]) + "\n...[output truncated]...\n" + string(runes[len(runes)-500:])
			}
			return fmt.Sprintf("[%s returned: %s]", msg.ToolName, content)
		}),
	)

	// 每次工具返回约 7k tokens，连续 8 步共 ~56k tokens，在 32k 窗口 (0.70=22.4k) 上应触发至少 2 次滚动压缩
	stepPayload := strings.Repeat("alpha beta gamma delta epsilon ", 1400)
	stepTool := function.NewFunctionTool(
		func(_ context.Context, _ struct{}) (string, error) {
			return stepPayload, nil
		},
		function.WithName("big_step"),
		function.WithDescription("Returns a large payload to push context over threshold"),
	)

	loopModel := &singleTurnLoopModel{contextWindow: window, totalToolStep: 8}
	opts := []llmagent.Option{
		llmagent.WithModel(loopModel),
		llmagent.WithTools([]tool.Tool{stepTool}),
		llmagent.WithAddSessionSummary(true),
		llmagent.WithSessionSummaryInjectionMode(llmagent.SessionSummaryInjectionUser),
		llmagent.WithSyncSummaryIntraRun(true),
	}
	opts = append(opts, contextCompactionOptions(window, counter)...)

	ag := llmagent.New("compact-single", opts...)
	sessSvc := &boundarySpySessionService{
		SessionService: inmemory.NewSessionService(inmemory.WithSummarizer(summarizer)),
	}
	defer sessSvc.Close()
	r := runner.NewRunner("compact-single-app", ag, runner.WithSessionService(sessSvc))
	defer r.Close()

	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	evCh, err := r.Run(runCtx, "u", "s-single", model.NewUserMessage("run long task"), agent.WithRequestID("req-single"))
	if err != nil {
		t.Fatalf("r.Run: %v", err)
	}
	var finalText string
	for ev := range evCh {
		if ev != nil && ev.Error != nil {
			t.Fatalf("unexpected error event: %v", ev.Error)
		}
		if ev != nil && ev.Response != nil && !ev.Response.IsPartial && len(ev.Response.Choices) > 0 {
			if ev.Response.Choices[0].Message.Role == model.RoleAssistant && ev.Response.Choices[0].Message.Content != "" {
				finalText = ev.Response.Choices[0].Message.Content
			}
		}
	}
	if finalText != "finished" {
		t.Fatalf("finalText = %q, want finished", finalText)
	}

	sumModel.mu.Lock()
	gotCalls := sumModel.calls
	sumModel.mu.Unlock()
	if gotCalls < 2 {
		t.Fatalf("summary model calls = %d, want >= 2 (rolling compaction in single turn)", gotCalls)
	}

	sessSvc.mu.Lock()
	boundaries := append([]string(nil), sessSvc.boundaries...)
	sessSvc.mu.Unlock()
	seen := make(map[string]struct{}, len(boundaries))
	for _, id := range boundaries {
		if id != "" {
			seen[id] = struct{}{}
		}
	}
	if len(seen) < 2 {
		t.Fatalf("expected summary boundary to advance to >= 2 distinct events, got boundaries=%v", boundaries)
	}
	sess, err := sessSvc.GetSession(context.Background(), session.Key{
		AppName:   "compact-single-app",
		UserID:    "u",
		SessionID: "s-single",
	})
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess == nil || sess.Summaries == nil || sess.Summaries["compact-single-app"] == nil || sess.Summaries["compact-single-app"].Boundary == nil {
		t.Fatalf("expected persisted summary with boundary under compact-single-app, got %+v", sess)
	}
}
