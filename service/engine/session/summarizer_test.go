package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

	buildSess := func(turns int) *session.Session {
		sess := session.NewSession("HyperBot", "u", "s")
		for i := 0; i < turns; i++ {
			sess.Events = append(sess.Events, makeTurn(i, chunk)...)
		}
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

	// 2 轮对话（约 64% < 70%），不跳过当轮也未达 0.70 阈值，不应触发
	if prodSum.ShouldSummarizeWithContext(invCtx, buildSess(2)) {
		t.Fatal("0.70 threshold should not trigger when total tokens are ~64%")
	}

	// 4 轮半块对话落在 70%~80% 区间（不跳过当轮，直接全量计入），验证 0.70 触发而 0.80 不触发
	halfChunk := strings.Repeat("alpha beta gamma delta ", 450)
	halfToks, _ := counter.CountTokens(context.Background(), model.NewUserMessage(halfChunk))
	sess72 := session.NewSession("HyperBot", "u", "s-72")
	for i := 0; i < 4; i++ {
		sess72.Events = append(sess72.Events, makeTurn(i, halfChunk)...)
	}
	totalEst := 4 * halfToks
	if totalEst <= 7000 || totalEst >= 8000 {
		t.Fatalf("expected total tokens between 7000 and 8000, got %d", totalEst)
	}

	if !prodSum.ShouldSummarizeWithContext(invCtx, sess72) {
		t.Fatalf("0.70 threshold should trigger for ~%d total tokens on 10000 window", totalEst)
	}
	if customSum.ShouldSummarizeWithContext(invCtx, sess72) {
		t.Fatalf("0.80 custom threshold should not trigger for ~%d total tokens on 10000 window", totalEst)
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

func strPtr(s string) *string { return &s }

type captureReasoningModel struct {
	info    model.Info
	budget  int
	mu      sync.Mutex
	efforts []*string
	handler func(ctx context.Context, callIdx int, req *model.Request) (<-chan *model.Response, error)
}

func (m *captureReasoningModel) Info() model.Info { return m.info }

func (m *captureReasoningModel) InputTokenBudget(context.Context, *model.Request) int {
	return m.budget
}

func (m *captureReasoningModel) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	m.mu.Lock()
	idx := len(m.efforts)
	var effortCopy *string
	if req != nil && req.GenerationConfig.ReasoningEffort != nil {
		v := *req.GenerationConfig.ReasoningEffort
		effortCopy = &v
	}
	m.efforts = append(m.efforts, effortCopy)
	m.mu.Unlock()

	if m.handler != nil {
		return m.handler(ctx, idx, req)
	}
	return singleContentChannel("ok"), nil
}

func (m *captureReasoningModel) recordedEfforts() []*string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*string, len(m.efforts))
	copy(out, m.efforts)
	return out
}

func singleContentChannel(text string) <-chan *model.Response {
	ch := make(chan *model.Response, 1)
	ch <- &model.Response{
		Choices: []model.Choice{{Message: model.NewAssistantMessage(text)}},
		Done:    true,
	}
	close(ch)
	return ch
}

func collectAllResponses(t *testing.T, ch <-chan *model.Response) []*model.Response {
	t.Helper()
	var out []*model.Response
	for resp := range ch {
		out = append(out, resp)
	}
	return out
}

func assertEffortsEqual(t *testing.T, got []*string, want ...*string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("call count = %d, want %d (got=%v)", len(got), len(want), formatEffortSlice(got))
	}
	for i := range want {
		switch {
		case got[i] == nil && want[i] == nil:
		case got[i] == nil || want[i] == nil || *got[i] != *want[i]:
			t.Fatalf("call[%d] reasoning_effort = %v, want %v (all=%v)",
				i, formatEffortPtr(got[i]), formatEffortPtr(want[i]), formatEffortSlice(got))
		}
	}
}

func formatEffortPtr(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func formatEffortSlice(s []*string) []string {
	out := make([]string, len(s))
	for i, p := range s {
		out[i] = formatEffortPtr(p)
	}
	return out
}

func makeTestSummarySession(id string) *session.Session {
	now := time.Now()
	sess := session.NewSession("HyperBot", "u", id)
	sess.Events = []event.Event{
		{
			ID:        "u-1",
			Author:    "user",
			Timestamp: now,
			Response: &model.Response{
				Choices: []model.Choice{{Message: model.NewUserMessage("please summarize this short conversation")}},
			},
		},
		{
			ID:        "a-1",
			Author:    "HyperBot",
			Timestamp: now.Add(time.Second),
			Response: &model.Response{
				Choices: []model.Choice{{Message: model.NewAssistantMessage("sure, done")}},
			},
		},
	}
	return sess
}

func TestSummaryEffortFallbackModel_InjectsNoneAndDelegates(t *testing.T) {
	inner := &captureReasoningModel{
		info:   model.Info{Name: "gpt-test", ContextWindow: 32000},
		budget: 16000,
	}
	wrapped := &summaryEffortFallbackModel{inner: inner}

	if info := wrapped.Info(); info.Name != "gpt-test" || info.ContextWindow != 32000 {
		t.Fatalf("Info() = %+v, want gpt-test/32000", info)
	}
	if b := wrapped.InputTokenBudget(context.Background(), &model.Request{}); b != 16000 {
		t.Fatalf("InputTokenBudget() = %d, want 16000", b)
	}

	// Default nil reasoning_effort gets cloned with "none" without mutating caller req.
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("hi")}}
	ch, err := wrapped.GenerateContent(context.Background(), req)
	if err != nil {
		t.Fatalf("GenerateContent err = %v", err)
	}
	resps := collectAllResponses(t, ch)
	if len(resps) != 1 || resps[0].Choices[0].Message.Content != "ok" {
		t.Fatalf("unexpected responses: %+v", resps)
	}
	if req.GenerationConfig.ReasoningEffort != nil {
		t.Fatalf("original request mutated: ReasoningEffort = %v, want nil", *req.GenerationConfig.ReasoningEffort)
	}

	// Explicit ReasoningEffort on req delegates directly without overwriting to "none".
	explicitReq := &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{ReasoningEffort: strPtr("medium")},
	}
	ch2, err := wrapped.GenerateContent(context.Background(), explicitReq)
	if err != nil {
		t.Fatalf("GenerateContent explicit err = %v", err)
	}
	_ = collectAllResponses(t, ch2)

	// Nil request delegates directly without panic.
	ch3, err := wrapped.GenerateContent(context.Background(), nil)
	if err != nil {
		t.Fatalf("GenerateContent nil req err = %v", err)
	}
	_ = collectAllResponses(t, ch3)

	assertEffortsEqual(t, inner.recordedEfforts(), strPtr("none"), strPtr("medium"), nil)
}

func TestSummaryEffortFallbackModel_SyncErrorFallbackAndRemember(t *testing.T) {
	inner := &captureReasoningModel{
		info: model.Info{Name: "o-compat"},
		handler: func(_ context.Context, callIdx int, req *model.Request) (<-chan *model.Response, error) {
			if callIdx == 0 {
				return nil, errors.New(`400 Bad Request: invalid parameter "reasoning_effort"`)
			}
			return singleContentChannel("summary-" + string(rune('0'+callIdx))), nil
		},
	}
	wrapped := &summaryEffortFallbackModel{inner: inner}

	// Call #1: attempts "none" -> sync error -> transparently retries once with nil.
	ch1, err := wrapped.GenerateContent(context.Background(), &model.Request{})
	if err != nil {
		t.Fatalf("call #1 failed: %v", err)
	}
	resps1 := collectAllResponses(t, ch1)
	if len(resps1) != 1 || resps1[0].Choices[0].Message.Content != "summary-1" {
		t.Fatalf("call #1 responses = %+v, want summary-1", resps1)
	}
	if !wrapped.disableNone.Load() {
		t.Fatal("expected disableNone to be true after unsupported sync error")
	}

	// Call #2: remembers disableNone and skips "none" (no double call).
	ch2, err := wrapped.GenerateContent(context.Background(), &model.Request{})
	if err != nil {
		t.Fatalf("call #2 failed: %v", err)
	}
	resps2 := collectAllResponses(t, ch2)
	if len(resps2) != 1 || resps2[0].Choices[0].Message.Content != "summary-2" {
		t.Fatalf("call #2 responses = %+v, want summary-2", resps2)
	}

	assertEffortsEqual(t, inner.recordedEfforts(), strPtr("none"), nil, nil)
}

func TestSummaryEffortFallbackModel_StreamErrorFallbackAndRemember(t *testing.T) {
	inner := &captureReasoningModel{
		info: model.Info{Name: "stream-compat"},
		handler: func(_ context.Context, callIdx int, _ *model.Request) (<-chan *model.Response, error) {
			if callIdx == 0 {
				ch := make(chan *model.Response, 2)
				// Empty role-only delta before error should not count as non-empty content or leak.
				ch <- &model.Response{
					IsPartial: true,
					Choices:   []model.Choice{{Delta: model.Message{Role: model.RoleAssistant}}},
				}
				ch <- &model.Response{
					Error: &model.ResponseError{
						Message: "Unsupported value: 'none'",
						Type:    model.ErrorTypeAPIError,
						Param:   strPtr("reasoning_effort"),
					},
					Done: true,
				}
				close(ch)
				return ch, nil
			}
			return singleContentChannel("stream-ok"), nil
		},
	}
	wrapped := &summaryEffortFallbackModel{inner: inner}

	// Call #1: streamed resp.Error before any non-empty content triggers single retry with nil.
	ch1, err := wrapped.GenerateContent(context.Background(), &model.Request{})
	if err != nil {
		t.Fatalf("call #1 failed: %v", err)
	}
	resps1 := collectAllResponses(t, ch1)
	if len(resps1) != 1 || resps1[0].Choices[0].Message.Content != "stream-ok" {
		t.Fatalf("call #1 responses = %+v, want single stream-ok", resps1)
	}
	if !wrapped.disableNone.Load() {
		t.Fatal("expected disableNone to be true after unsupported stream error")
	}

	// Call #2: goes straight to nil without retrying.
	ch2, err := wrapped.GenerateContent(context.Background(), &model.Request{})
	if err != nil {
		t.Fatalf("call #2 failed: %v", err)
	}
	_ = collectAllResponses(t, ch2)

	assertEffortsEqual(t, inner.recordedEfforts(), strPtr("none"), nil, nil)
}

func TestSummaryEffortFallbackModel_StreamRetrySyncErrAndConcurrency(t *testing.T) {
	t.Run("retry sync error after streamed error surfaces response error", func(t *testing.T) {
		inner := &captureReasoningModel{
			handler: func(_ context.Context, callIdx int, _ *model.Request) (<-chan *model.Response, error) {
				if callIdx == 0 {
					ch := make(chan *model.Response, 1)
					ch <- &model.Response{
						Error: &model.ResponseError{Message: "400 Bad Request: reasoning_effort invalid"},
						Done:  true,
					}
					close(ch)
					return ch, nil
				}
				return nil, errors.New("retry transport failed")
			},
		}
		wrapped := &summaryEffortFallbackModel{inner: inner}

		ch, err := wrapped.GenerateContent(context.Background(), &model.Request{})
		if err != nil {
			t.Fatalf("GenerateContent err = %v", err)
		}
		resps := collectAllResponses(t, ch)
		if len(resps) != 1 || resps[0].Error == nil || !strings.Contains(resps[0].Error.Message, "retry transport failed") {
			t.Fatalf("expected surfaced retry error response, got %+v", resps)
		}
		assertEffortsEqual(t, inner.recordedEfforts(), strPtr("none"), nil)
	})

	t.Run("concurrent fallback calls are race-free", func(t *testing.T) {
		inner := &captureReasoningModel{
			info: model.Info{Name: "concurrent-compat"},
			handler: func(_ context.Context, _ int, req *model.Request) (<-chan *model.Response, error) {
				if req.GenerationConfig.ReasoningEffort != nil && *req.GenerationConfig.ReasoningEffort == "none" {
					return nil, errors.New("400 Bad Request: reasoning_effort none unsupported")
				}
				return singleContentChannel("ok"), nil
			},
		}
		wrapped := &summaryEffortFallbackModel{inner: inner}

		const workers = 8
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				ch, err := wrapped.GenerateContent(context.Background(), &model.Request{})
				if err != nil {
					t.Errorf("concurrent GenerateContent err = %v", err)
					return
				}
				resps := collectAllResponses(t, ch)
				if len(resps) != 1 || resps[0].Choices[0].Message.Content != "ok" {
					t.Errorf("unexpected concurrent responses: %+v", resps)
				}
			}()
		}
		wg.Wait()

		if !wrapped.disableNone.Load() {
			t.Fatal("expected disableNone to be true after concurrent fallback")
		}
		// Follow-up sequential call must send nil directly without retrying.
		before := len(inner.recordedEfforts())
		ch, err := wrapped.GenerateContent(context.Background(), &model.Request{})
		if err != nil {
			t.Fatalf("follow-up err = %v", err)
		}
		_ = collectAllResponses(t, ch)
		after := inner.recordedEfforts()
		if len(after) != before+1 || after[len(after)-1] != nil {
			t.Fatalf("expected single nil follow-up call, got %v", formatEffortSlice(after[before:]))
		}
	})
}

func TestSummaryEffortFallbackModel_NonReasoningErrorsDoNotDisableNone(t *testing.T) {
	t.Run("sync 500 error", func(t *testing.T) {
		inner := &captureReasoningModel{
			handler: func(_ context.Context, callIdx int, _ *model.Request) (<-chan *model.Response, error) {
				if callIdx == 0 {
					return nil, errors.New("500 Internal Server Error")
				}
				return singleContentChannel("recovered"), nil
			},
		}
		wrapped := &summaryEffortFallbackModel{inner: inner}

		ch, err := wrapped.GenerateContent(context.Background(), &model.Request{})
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("expected 500 error, got ch=%v err=%v", ch, err)
		}
		if wrapped.disableNone.Load() {
			t.Fatal("500 sync error must not disable none")
		}

		// Subsequent call still injects "none".
		ch2, err := wrapped.GenerateContent(context.Background(), &model.Request{})
		if err != nil {
			t.Fatalf("call #2 err = %v", err)
		}
		_ = collectAllResponses(t, ch2)
		assertEffortsEqual(t, inner.recordedEfforts(), strPtr("none"), strPtr("none"))
	})

	t.Run("streamed 500 response error", func(t *testing.T) {
		inner := &captureReasoningModel{
			handler: func(_ context.Context, callIdx int, _ *model.Request) (<-chan *model.Response, error) {
				if callIdx == 0 {
					ch := make(chan *model.Response, 1)
					ch <- &model.Response{
						Error: &model.ResponseError{
							Message: "upstream dial tcp: connection refused",
							Type:    model.ErrorTypeAPIError,
						},
						Done: true,
					}
					close(ch)
					return ch, nil
				}
				return singleContentChannel("recovered"), nil
			},
		}
		wrapped := &summaryEffortFallbackModel{inner: inner}

		ch, err := wrapped.GenerateContent(context.Background(), &model.Request{})
		if err != nil {
			t.Fatalf("GenerateContent err = %v", err)
		}
		resps := collectAllResponses(t, ch)
		if len(resps) != 1 || resps[0].Error == nil || !strings.Contains(resps[0].Error.Message, "connection refused") {
			t.Fatalf("expected forwarded connection refused error, got %+v", resps)
		}
		if wrapped.disableNone.Load() {
			t.Fatal("network error must not disable none")
		}

		ch2, err := wrapped.GenerateContent(context.Background(), &model.Request{})
		if err != nil {
			t.Fatalf("call #2 err = %v", err)
		}
		_ = collectAllResponses(t, ch2)
		assertEffortsEqual(t, inner.recordedEfforts(), strPtr("none"), strPtr("none"))
	})

	t.Run("streamed error after non-empty content does not retry", func(t *testing.T) {
		inner := &captureReasoningModel{
			handler: func(_ context.Context, _ int, _ *model.Request) (<-chan *model.Response, error) {
				ch := make(chan *model.Response, 2)
				ch <- &model.Response{
					IsPartial: true,
					Choices:   []model.Choice{{Delta: model.Message{Content: "partial"}}},
				}
				ch <- &model.Response{
					Error: &model.ResponseError{Message: "reasoning_effort glitch mid-stream"},
					Done:  true,
				}
				close(ch)
				return ch, nil
			},
		}
		wrapped := &summaryEffortFallbackModel{inner: inner}

		ch, err := wrapped.GenerateContent(context.Background(), &model.Request{})
		if err != nil {
			t.Fatalf("GenerateContent err = %v", err)
		}
		resps := collectAllResponses(t, ch)
		if len(resps) != 2 || resps[1].Error == nil {
			t.Fatalf("expected partial chunk + forwarded error, got %+v", resps)
		}
		if wrapped.disableNone.Load() {
			t.Fatal("post-content error must not disable none")
		}
		assertEffortsEqual(t, inner.recordedEfforts(), strPtr("none"))
	})
}

func TestSummaryEffortFallbackModel_CtxCancelClosesWithoutLeak(t *testing.T) {
	innerExited := make(chan struct{})
	innerStarted := make(chan struct{})
	inner := &captureReasoningModel{
		handler: func(ctx context.Context, _ int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response)
			go func() {
				defer close(innerExited)
				defer close(ch)
				close(innerStarted)
				select {
				case ch <- &model.Response{
					IsPartial: true,
					Choices:   []model.Choice{{Delta: model.Message{Role: model.RoleAssistant}}},
				}:
				case <-ctx.Done():
					return
				}
				<-ctx.Done()
			}()
			return ch, nil
		},
	}
	wrapped := &summaryEffortFallbackModel{inner: inner}

	ctx, cancel := context.WithCancel(context.Background())
	ch, err := wrapped.GenerateContent(ctx, &model.Request{})
	if err != nil {
		t.Fatalf("GenerateContent err = %v", err)
	}
	<-innerStarted
	cancel()

	// Forwarded channel must close cleanly once ctx is canceled.
	select {
	case _, ok := <-ch:
		if ok {
			for range ch {
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("forwarded channel did not close after ctx cancel")
	}

	select {
	case <-innerExited:
	case <-time.After(2 * time.Second):
		t.Fatal("inner producer goroutine did not exit after ctx cancel")
	}
}

func TestIsReasoningEffortUnsupportedErr(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{msg: "invalid parameter reasoning_effort", want: true},
		{msg: "Unsupported PARAMETER: REASONING_EFFORT", want: true},
		{msg: "Invalid value: 'none'", want: true},
		{msg: "400 Bad Request: value 'NONE' is rejected", want: true},
		{msg: "unsupported value 'none'", want: true},
		{msg: "none is not supported for this model", want: true},
		{msg: "none", want: false},
		{msg: "500 Internal Server Error", want: false},
		{msg: "400 Bad Request: invalid model", want: false},
		{msg: "", want: false},
	}
	for _, tc := range cases {
		if got := isReasoningEffortUnsupportedErr(tc.msg); got != tc.want {
			t.Errorf("isReasoningEffortUnsupportedErr(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}
}

func TestNewSummarizer_ReasoningEffortPolicy(t *testing.T) {
	t.Run("OpenAI default injects none and falls back on 400", func(t *testing.T) {
		var mu sync.Mutex
		var seen []any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("unmarshal request: %v", err)
			}
			effort, hasEffort := payload["reasoning_effort"]
			mu.Lock()
			if hasEffort {
				seen = append(seen, effort)
			} else {
				seen = append(seen, nil)
			}
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			if hasEffort && effort == "none" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"Unsupported value: 'none' is not supported.","type":"invalid_request_error","param":"reasoning_effort","code":"unsupported_value"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"summary-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`))
		}))
		defer srv.Close()

		sum := NewSummarizer(config.Model{
			APIType:       config.APITypeOpenAI,
			Model:         "gpt-test",
			BaseURL:       srv.URL,
			APIKey:        "test-key",
			ContextWindow: 16000,
			HTTPTimeout:   5,
		}, nil)

		// Call #1: sends reasoning_effort="none", hits 400, retries once without reasoning_effort.
		got1, err := sum.Summarize(context.Background(), makeTestSummarySession("s-openai-1"))
		if err != nil {
			t.Fatalf("Summarize #1 failed: %v", err)
		}
		if got1 != "summary-ok" {
			t.Fatalf("Summarize #1 = %q, want summary-ok", got1)
		}

		// Call #2: remembers disableNone and sends only 1 request without reasoning_effort.
		got2, err := sum.Summarize(context.Background(), makeTestSummarySession("s-openai-2"))
		if err != nil {
			t.Fatalf("Summarize #2 failed: %v", err)
		}
		if got2 != "summary-ok" {
			t.Fatalf("Summarize #2 = %q, want summary-ok", got2)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 3 || seen[0] != "none" || seen[1] != nil || seen[2] != nil {
			t.Fatalf("seen reasoning_effort sequence = %#v, want [\"none\", nil, nil]", seen)
		}
	})

	t.Run("Anthropic default leaves reasoning_effort nil", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("unmarshal anthropic request: %v", err)
			}
			mu.Lock()
			bodies = append(bodies, payload)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"msg-1","type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"anthropic-summary"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":4}}`))
		}))
		defer srv.Close()

		antCfg := config.Model{
			APIType:       config.APITypeAnthropic,
			Model:         "claude-test",
			BaseURL:       srv.URL,
			APIKey:        "test-key",
			ContextWindow: 16000,
			HTTPTimeout:   5,
		}
		if shouldWrapSummaryEffortFallback(antCfg, &fixedWindowModel{}) {
			t.Fatal("shouldWrapSummaryEffortFallback must return false for Anthropic")
		}

		sum := NewSummarizer(antCfg, nil)
		got, err := sum.Summarize(context.Background(), makeTestSummarySession("s-ant-1"))
		if err != nil {
			t.Fatalf("Anthropic Summarize failed: %v", err)
		}
		if got != "anthropic-summary" {
			t.Fatalf("Anthropic Summarize = %q, want anthropic-summary", got)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 1 {
			t.Fatalf("anthropic request count = %d, want 1", len(bodies))
		}
		if _, ok := bodies[0]["reasoning_effort"]; ok {
			t.Fatalf("anthropic request unexpectedly contained reasoning_effort: %#v", bodies[0])
		}
		if _, ok := bodies[0]["output_config"]; ok {
			t.Fatalf("anthropic request unexpectedly contained output_config: %#v", bodies[0])
		}
		if _, ok := bodies[0]["thinking"]; ok {
			t.Fatalf("anthropic request unexpectedly contained thinking: %#v", bodies[0])
		}
	})

	t.Run("nil model does not wrap and OpenAI check is case-insensitive", func(t *testing.T) {
		openAICfg := config.Model{APIType: config.APITypeOpenAI, Model: "gpt-test"}
		if shouldWrapSummaryEffortFallback(openAICfg, nil) {
			t.Fatal("nil model must never be wrapped")
		}
		if !shouldWrapSummaryEffortFallback(config.Model{APIType: " OpenAI "}, &fixedWindowModel{}) {
			t.Fatal("OpenAI with non-nil model must wrap")
		}
	})
}
