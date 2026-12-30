package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func callViewImage(t *testing.T, path string) any {
	t.Helper()
	args, err := json.Marshal(map[string]any{"Path": path})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	res, err := functions.GetViewImageTools()[0].(tool.CallableTool).Call(context.Background(), args)
	if err != nil {
		t.Fatalf("view_image.Call: %v", err)
	}
	return res
}

// realPNG 生成合法 PNG 字节以通过 view_image 的真实图像解码校验。
func realPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 60), G: uint8(y * 60), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeImage(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func imageParts(msg model.Message) []model.ContentPart {
	var parts []model.ContentPart
	for _, p := range msg.ContentParts {
		if p.Type == model.ContentTypeImage {
			parts = append(parts, p)
		}
	}
	return parts
}

func tempFileOf(t *testing.T, result any) string {
	t.Helper()
	img, ok := functions.ParseViewImageResult(result)
	if !ok {
		t.Fatalf("result is not a view_image result: %#v", result)
	}
	return img.File
}

func TestViewSteerAfterToolEnqueuesImageAndCleansTemp(t *testing.T) {
	path := writeImage(t, filepath.Join(t.TempDir(), "a.png"), realPNG(t))
	result := callViewImage(t, path)
	tmp := tempFileOf(t, result)
	wantData, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatal(err)
	}

	var delivered []model.Message
	callback := viewSteerAfterTool(func(_ context.Context, msg model.Message) error {
		delivered = append(delivered, msg)
		return nil
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: functions.ViewImageToolName, Result: result})
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if out != nil && out.CustomResult != nil {
		t.Fatalf("success must keep the tool result, got replacement %#v", out.CustomResult)
	}
	if len(delivered) != 1 {
		t.Fatalf("enqueued %d messages, want 1", len(delivered))
	}
	msg := delivered[0]
	if msg.Role != model.RoleUser || msg.Content != FormatSystemEvent(EventKindView, "attached 1 image") || !IsViewMarker(msg.Content) {
		t.Fatalf("queued message = role %q content %q", msg.Role, msg.Content)
	}
	parts := imageParts(msg)
	if len(parts) != 1 {
		t.Fatalf("image parts = %d, want 1", len(parts))
	}
	if string(parts[0].Image.Data) != string(wantData) || parts[0].Image.Format != "png" {
		t.Fatalf("part must carry the compressed file bytes, format %q", parts[0].Image.Format)
	}
	if parts[0].Image.Detail != "auto" {
		t.Fatalf("detail = %q, want auto", parts[0].Image.Detail)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp file must be removed after the callback, stat err = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("original file must survive: %v", err)
	}
}

func TestViewSteerAfterToolIgnoresUnrelatedResults(t *testing.T) {
	called := false
	callback := viewSteerAfterTool(func(context.Context, model.Message) error {
		called = true
		return nil
	})
	cases := map[string]*tool.AfterToolArgs{
		"nil args":        nil,
		"another tool":    {ToolName: "read_file", Result: map[string]string{"Content": "x"}},
		"tool error":      {ToolName: functions.ViewImageToolName, Result: nil, Error: errors.New("bad path")},
		"undelivered":     {ToolName: functions.ViewImageToolName, Result: functions.ViewImageUndelivered(errors.New("x"))},
		"non-view result": {ToolName: functions.ViewImageToolName, Result: "plain text"},
	}
	for name, args := range cases {
		out, err := callback(context.Background(), args)
		if err != nil {
			t.Fatalf("%s: callback returned error: %v", name, err)
		}
		if out != nil && out.CustomResult != nil {
			t.Fatalf("%s: must not replace the result, got %#v", name, out.CustomResult)
		}
	}
	if called {
		t.Fatal("nothing should be enqueued for unrelated results")
	}
}

func TestViewSteerAfterToolReportsDeliveryFailure(t *testing.T) {
	result := callViewImage(t, writeImage(t, filepath.Join(t.TempDir(), "a.png"), realPNG(t)))
	tmp := tempFileOf(t, result)
	callback := viewSteerAfterTool(func(context.Context, model.Message) error {
		return errors.New("too many image deliveries in this turn")
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: functions.ViewImageToolName, Result: result})
	if err != nil {
		t.Fatalf("delivery failure must not fail the tool: %v", err)
	}
	replacement, ok := out.CustomResult.(map[string]string)
	if !ok {
		t.Fatalf("replacement type = %T, want map[string]string", out.CustomResult)
	}
	if _, ok := functions.ParseViewImageResult(replacement); ok {
		t.Fatalf("replacement must not be deliverable: %+v", replacement)
	}
	if !strings.Contains(replacement["Failed"], "not delivered") ||
		!strings.Contains(replacement["Failed"], "too many image deliveries") {
		t.Fatalf("replacement must explain the delivery failure: %+v", replacement)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp file must be removed even on delivery failure, stat err = %v", err)
	}
}

func TestViewSteerAfterToolReportsFileReadFailure(t *testing.T) {
	result := callViewImage(t, writeImage(t, filepath.Join(t.TempDir(), "gone.png"), realPNG(t)))
	tmp := tempFileOf(t, result)
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}

	called := false
	callback := viewSteerAfterTool(func(context.Context, model.Message) error {
		called = true
		return nil
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: functions.ViewImageToolName, Result: result})
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if called {
		t.Fatal("a message with a missing image must not be enqueued")
	}
	replacement, ok := out.CustomResult.(map[string]string)
	if !ok || !strings.Contains(replacement["Failed"], "not delivered") {
		t.Fatalf("missing file must replace the result with a failure, got %#v", out.CustomResult)
	}
}

func TestIsViewMarkerIgnoresOrdinaryUserText(t *testing.T) {
	if IsViewMarker("look at this screenshot") {
		t.Fatal("ordinary user text must not be treated as a view marker")
	}
	if !IsViewMarker("  " + ViewMarkerPrefix + "1 image") {
		t.Fatal("marker with leading spaces must be recognized")
	}
}

type stubToolGuard struct {
	blockedPath string
	reason      string
}

func (s stubToolGuard) CheckTool(_ string, args *tool.BeforeToolArgs) (string, bool) {
	if args == nil || args.ToolName != functions.WriteFileToolName {
		return "", false
	}
	var payload map[string]string
	if err := json.Unmarshal(args.Arguments, &payload); err != nil {
		return "", false
	}
	if payload["Path"] == s.blockedPath {
		return s.reason, true
	}
	return "", false
}

type toolGuardScriptedModel struct {
	calls []model.ToolCall
	step  int
}

func (m *toolGuardScriptedModel) Info() model.Info {
	return model.Info{Name: "test-model", ContextWindow: 128000}
}

func (m *toolGuardScriptedModel) GenerateContent(_ context.Context, _ *model.Request) (<-chan *model.Response, error) {
	ch := make(chan *model.Response, 1)
	if m.step == 0 {
		m.step++
		ch <- &model.Response{
			ID:   "resp-0",
			Done: true,
			Choices: []model.Choice{{
				Index: 0,
				Message: model.Message{
					Role:      model.RoleAssistant,
					ToolCalls: m.calls,
				},
			}},
		}
	} else {
		m.step++
		ch <- &model.Response{
			ID:   "resp-1",
			Done: true,
			Choices: []model.Choice{{
				Index:   0,
				Message: model.Message{Role: model.RoleAssistant, Content: "done"},
			}},
		}
	}
	close(ch)
	return ch, nil
}

func TestToolGuardBeforeToolUnit(t *testing.T) {
	eng := New(WithToolGuard(stubToolGuard{blockedPath: "/cfg/gateway.json", reason: "use /model"}))
	res, err := eng.runtime.toolGuardBeforeTool(context.Background(), &tool.BeforeToolArgs{
		ToolName:  functions.WriteFileToolName,
		Arguments: []byte(`{"Path":"/cfg/gateway.json","Content":"bad"}`),
	})
	if err != nil {
		t.Fatalf("unexpected error (must not abort turn): %v", err)
	}
	if res == nil || !res.SkipStateDelta {
		t.Fatalf("expected non-nil BeforeToolResult with SkipStateDelta=true, got %#v", res)
	}
	pr, ok := res.CustomResult.(tool.PermissionResult)
	if !ok || pr.Status != tool.PermissionResultStatusDenied || pr.Tool != functions.WriteFileToolName || pr.Reason != "use /model" {
		t.Fatalf("unexpected CustomResult: %#v", res.CustomResult)
	}

	allowed, err := eng.runtime.toolGuardBeforeTool(context.Background(), &tool.BeforeToolArgs{
		ToolName:  functions.WriteFileToolName,
		Arguments: []byte(`{"Path":"/ws/ok.txt","Content":"good"}`),
	})
	if err != nil || allowed != nil {
		t.Fatalf("allowed call = (%#v, %v), want (nil, nil)", allowed, err)
	}
}

func TestToolGuardWiredForMainAndWorker(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	protected := filepath.Join(root, "gateway.json")
	if err := os.WriteFile(protected, []byte(`{"orig":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	allowed := filepath.Join(ws, "ok.txt")

	eng := New(WithToolGuard(stubToolGuard{blockedPath: protected, reason: "protected by guard"}))
	eng.runtime.workDir = ws
	modelCfg := config.Model{MaxTokens: 512, ContextWindow: 128000}

	for _, tc := range []struct {
		name string
		opts []llmagent.Option
	}{
		{name: "main", opts: eng.runtime.mainCallbacksWith(modelCfg, nil)},
		{name: "worker", opts: eng.runtime.workerCallbacksWith(modelCfg, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Remove(allowed); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			blockedArgs, _ := json.Marshal(map[string]any{"Path": protected, "Content": `{"corrupted":true}`})
			allowedArgs, _ := json.Marshal(map[string]any{"Path": allowed, "Content": "ok-" + tc.name})
			mdl := &toolGuardScriptedModel{
				calls: []model.ToolCall{
					{Type: "function", ID: "call-blocked", Function: model.FunctionDefinitionParam{Name: functions.WriteFileToolName, Arguments: blockedArgs}},
					{Type: "function", ID: "call-allowed", Function: model.FunctionDefinitionParam{Name: functions.WriteFileToolName, Arguments: allowedArgs}},
				},
			}
			opts := append([]llmagent.Option{
				llmagent.WithModel(mdl),
				llmagent.WithTools(functions.GetFileOperationsToolsInDir(ws)),
			}, tc.opts...)
			ag := llmagent.New(tc.name, opts...)

			inv := agent.NewInvocation(
				agent.WithInvocationSession(&session.Session{UserID: "u", ID: "s-" + tc.name}),
			)
			inv.Message = model.NewUserMessage("test")
			evCh, err := ag.Run(context.Background(), inv)
			if err != nil {
				t.Fatalf("ag.Run: %v", err)
			}
			var sawDenied bool
			for ev := range evCh {
				if ev == nil || ev.Response == nil {
					continue
				}
				for _, ch := range ev.Response.Choices {
					if ch.Message.Role == model.RoleTool && ch.Message.ToolID == "call-blocked" {
						if strings.Contains(ch.Message.Content, `"status":"denied"`) && strings.Contains(ch.Message.Content, "protected by guard") {
							sawDenied = true
						}
					}
				}
			}
			if !sawDenied {
				t.Fatalf("%s agent did not emit denied tool result for blocked write", tc.name)
			}
			gotProtected, err := os.ReadFile(protected)
			if err != nil || string(gotProtected) != `{"orig":true}` {
				t.Fatalf("protected file modified by %s: content=%q err=%v", tc.name, string(gotProtected), err)
			}
			gotAllowed, err := os.ReadFile(allowed)
			if err != nil || string(gotAllowed) != "ok-"+tc.name {
				t.Fatalf("allowed file not written by %s: content=%q err=%v", tc.name, string(gotAllowed), err)
			}
		})
	}
}

func TestRejectTruncatedEmptyAfterModel(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	rejectCases := map[string]*model.AfterModelArgs{
		"length empty": {
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					FinishReason: strPtr("length"),
					Message:      model.Message{Role: model.RoleAssistant, ReasoningContent: "still thinking..."},
				}},
				Usage: &model.Usage{PromptTokens: 999000, CompletionTokens: 1024},
			},
		},
		"max_tokens empty": {
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					FinishReason: strPtr("max_tokens"),
					Message:      model.Message{Role: model.RoleAssistant, Content: "   "},
				}},
			},
		},
	}
	for name, args := range rejectCases {
		t.Run("reject_"+name, func(t *testing.T) {
			_, err := rejectTruncatedEmptyAfterModel(context.Background(), args)
			if err == nil {
				t.Fatalf("%s: expected error for truncated empty response", name)
			}
			if !strings.Contains(err.Error(), "truncated by max_tokens") {
				t.Fatalf("%s: unexpected error message: %v", name, err)
			}
		})
	}

	allowCases := map[string]*model.AfterModelArgs{
		"nil args":  nil,
		"stop":      {Response: &model.Response{Done: true, Choices: []model.Choice{{FinishReason: strPtr("stop"), Message: model.Message{Role: model.RoleAssistant}}}}},
		"with text": {Response: &model.Response{Done: true, Choices: []model.Choice{{FinishReason: strPtr("length"), Message: model.Message{Role: model.RoleAssistant, Content: "partial answer"}}}}},
		"with tool call": {Response: &model.Response{Done: true, Choices: []model.Choice{{FinishReason: strPtr("length"), Message: model.Message{
			Role:      model.RoleAssistant,
			ToolCalls: []model.ToolCall{{ID: "c1", Type: "function", Function: model.FunctionDefinitionParam{Name: "f"}}},
		}}}}},
		"partial chunk": {Response: &model.Response{IsPartial: true, Done: false, Choices: []model.Choice{{FinishReason: strPtr("length"), Message: model.Message{Role: model.RoleAssistant}}}}},
		"already error": {Response: &model.Response{Done: true, Error: &model.ResponseError{Message: "boom"}, Choices: []model.Choice{{FinishReason: strPtr("length"), Message: model.Message{Role: model.RoleAssistant}}}}},
	}
	for name, args := range allowCases {
		t.Run("allow_"+name, func(t *testing.T) {
			res, err := rejectTruncatedEmptyAfterModel(context.Background(), args)
			if err != nil || res != nil {
				t.Fatalf("%s: got (%#v, %v), want (nil, nil)", name, res, err)
			}
		})
	}
}

type truncatedStreamModel struct {
	mu    sync.Mutex
	calls int
}

func (m *truncatedStreamModel) Info() model.Info {
	return model.Info{Name: "test-model", ContextWindow: 128000}
}

func (m *truncatedStreamModel) GenerateContent(_ context.Context, _ *model.Request) (<-chan *model.Response, error) {
	m.mu.Lock()
	m.calls++
	m.mu.Unlock()

	reason := "length"
	ch := make(chan *model.Response, 2)
	// 先发一个流式 reasoning chunk（IsPartial=true），验证 RunTurn 不会因此清零 retry streak
	ch <- &model.Response{
		ID:        "trunc-part",
		IsPartial: true,
		Done:      false,
		Choices: []model.Choice{{
			Index: 0,
			Delta: model.Message{Role: model.RoleAssistant, ReasoningContent: "thinking"},
		}},
	}
	ch <- &model.Response{
		ID:        "trunc-final",
		IsPartial: false,
		Done:      true,
		Choices: []model.Choice{{
			Index:        0,
			FinishReason: &reason,
			Message:      model.Message{Role: model.RoleAssistant, ReasoningContent: "thinking"},
		}},
		Usage: &model.Usage{PromptTokens: 100000, CompletionTokens: 1024},
	}
	close(ch)
	return ch, nil
}

type testManagedRunner struct{ runner.Runner }

func (m testManagedRunner) Cancel(string) bool                         { return false }
func (m testManagedRunner) RunStatus(string) (runner.RunStatus, bool) { return runner.RunStatus{}, false }

func TestRunTurnFailsLoudOnRepeatedTruncatedEmptyStream(t *testing.T) {
	mdl := &truncatedStreamModel{}
	sink := &recordingSink{}
	eng := New()
	eng.SetSink(sink)
	eng.retryGap = time.Millisecond
	eng.runtime.config.Store(&config.Config{Model: config.Model{MaxTokens: 512, ContextWindow: 128000, Stream: true}})

	opts := append([]llmagent.Option{llmagent.WithModel(mdl)}, eng.runtime.mainCallbacksWith(eng.runtime.config.Load().Model, nil)...)
	ag := llmagent.New("main", opts...)
	sessSvc := inmemory.NewSessionService()
	defer sessSvc.Close()
	r := runner.NewRunner("main-app", ag, runner.WithSessionService(sessSvc))
	defer r.Close()
	eng.runtime.agentRunner = testManagedRunner{Runner: r}

	out := eng.RunTurn(context.Background(), TurnRequest{
		UserID:    "u1",
		SessionID: "s-trunc",
		RequestID: "req-trunc",
		Prompt:    "run forever",
	})
	if out != TurnOutcomeFailed {
		t.Fatalf("outcome = %q, want %q", out, TurnOutcomeFailed)
	}
	mdl.mu.Lock()
	calls := mdl.calls
	mdl.mu.Unlock()
	if calls != defaultErrorMaxTimes {
		t.Fatalf("model calls = %d, want %d (partial chunks must not reset retry streak)", calls, defaultErrorMaxTimes)
	}
	var sawTruncErr bool
	for _, entry := range sink.snapshotRecords() {
		if entry.rec.Type == RecError && strings.Contains(entry.rec.Text, "truncated by max_tokens") {
			sawTruncErr = true
			break
		}
	}
	if !sawTruncErr {
		t.Fatalf("expected error record mentioning truncated by max_tokens, got %+v", sink.snapshotRecords())
	}
}
