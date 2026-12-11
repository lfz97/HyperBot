package engine

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

// fakeSteerRunner 模拟支持 EnqueueUserMessage 的 Runner。
type fakeSteerRunner struct {
	mu         sync.Mutex
	requestIDs []string
	messages   []model.Message
	err        error
}

func (f *fakeSteerRunner) Run(
	context.Context, string, string, model.Message, ...agent.RunOption,
) (<-chan *event.Event, error) {
	return nil, errors.New("fake runner does not run")
}

func (f *fakeSteerRunner) Close() error       { return nil }
func (f *fakeSteerRunner) Cancel(string) bool { return false }
func (f *fakeSteerRunner) RunStatus(string) (runner.RunStatus, bool) {
	return runner.RunStatus{}, false
}

func (f *fakeSteerRunner) EnqueueUserMessage(requestID string, message model.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.requestIDs = append(f.requestIDs, requestID)
	f.messages = append(f.messages, message)
	return nil
}

func (f *fakeSteerRunner) snapshot() ([]string, []model.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requestIDs...), append([]model.Message(nil), f.messages...)
}

func newViewTestEngine(r *fakeSteerRunner) *Engine {
	if r == nil {
		r = &fakeSteerRunner{}
	}
	e := GetEngineService("test")
	e.runtime.agentRunner = &Agentrunner{Runner: r}
	return e
}

// viewRequestContext 构造带 invocation 的 ctx，模拟框架执行中的当前 run。
func viewRequestContext(requestID string) context.Context {
	return agent.NewInvocationContext(context.Background(), &agent.Invocation{
		RunOptions: agent.RunOptions{RequestID: requestID},
	})
}

func TestEnqueueViewImageTargetsCurrentRequest(t *testing.T) {
	fake := &fakeSteerRunner{}
	e := newViewTestEngine(fake)
	ctx := viewRequestContext("req-1")

	msg := model.NewUserMessage(ViewMarkerPrefix + "1 image")
	msg.AddImageData([]byte("png"), "auto", "png")
	if err := e.runtime.enqueueViewImage(ctx, msg); err != nil {
		t.Fatalf("enqueueViewImage: %v", err)
	}
	ids, messages := fake.snapshot()
	if len(ids) != 1 || ids[0] != "req-1" {
		t.Fatalf("request ids = %v, want [req-1]", ids)
	}
	if len(messages) != 1 || !IsViewMarker(messages[0].Content) {
		t.Fatalf("queued messages = %+v, want one view marker", messages)
	}
}

func TestEnqueueViewImageRequiresActiveRun(t *testing.T) {
	e := newViewTestEngine(nil)
	if err := e.runtime.enqueueViewImage(context.Background(), model.NewUserMessage(ViewMarkerPrefix+"1 image")); err == nil {
		t.Fatal("enqueue without an active requestID must fail")
	}
	e.runtime.agentRunner = nil
	if err := e.runtime.enqueueViewImage(viewRequestContext("req-1"), model.NewUserMessage(ViewMarkerPrefix+"1 image")); err == nil {
		t.Fatal("enqueue without a runner must fail")
	}
}

func setViewLimit(e *Engine, limit int) {
	e.runtime.config.replace(&config.Config{Model: config.Model{MaxViewImages: &limit}})
}

func TestEnqueueViewImageUsesConfiguredLimit(t *testing.T) {
	fake := &fakeSteerRunner{}
	e := newViewTestEngine(fake)
	ctx := viewRequestContext("req-1")
	setViewLimit(e, 3)

	for i := 0; i < 3; i++ {
		msg := model.NewUserMessage(ViewMarkerPrefix + "1 image")
		if err := e.runtime.enqueueViewImage(ctx, msg); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}
	if err := e.runtime.enqueueViewImage(ctx, model.NewUserMessage(ViewMarkerPrefix+"1 image")); err == nil {
		t.Fatal("delivery beyond the configured limit must be refused")
	}

	if err := e.runtime.enqueueViewImage(viewRequestContext("req-2"), model.NewUserMessage(ViewMarkerPrefix+"1 image")); err != nil {
		t.Fatalf("new request must start with a fresh budget: %v", err)
	}
}

func TestEnqueueViewImageDefaultLimit(t *testing.T) {
	fake := &fakeSteerRunner{}
	e := newViewTestEngine(fake) // 未配置 config，回退默认值
	ctx := viewRequestContext("req-1")

	for i := 0; i < config.DefaultMaxViewImages; i++ {
		if err := e.runtime.enqueueViewImage(ctx, model.NewUserMessage(ViewMarkerPrefix+"1 image")); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}
	if err := e.runtime.enqueueViewImage(ctx, model.NewUserMessage(ViewMarkerPrefix+"1 image")); err == nil {
		t.Fatalf("delivery beyond default max %d must be refused", config.DefaultMaxViewImages)
	}
}

func TestEnqueueViewImageZeroLimitIsUnlimited(t *testing.T) {
	fake := &fakeSteerRunner{}
	e := newViewTestEngine(fake)
	ctx := viewRequestContext("req-1")
	setViewLimit(e, 0)

	const deliveries = 64
	for i := 0; i < deliveries; i++ {
		if err := e.runtime.enqueueViewImage(ctx, model.NewUserMessage(ViewMarkerPrefix+"1 image")); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}
}

func TestTrimViewImagesKeepsNewest(t *testing.T) {
	var messages []model.Message
	for i := 0; i < 5; i++ {
		msg := model.NewUserMessage(ViewMarkerPrefix + "1 image")
		msg.AddImageData([]byte{byte(i)}, "auto", "png")
		messages = append(messages, msg)
	}

	if dropped := trimViewImages(messages, 3); dropped != 2 {
		t.Fatalf("dropped = %d, want 2", dropped)
	}
	for i, msg := range messages {
		images, notices := 0, 0
		for _, p := range msg.ContentParts {
			switch {
			case p.Type == model.ContentTypeImage && p.Image != nil:
				images++
			case p.Type == model.ContentTypeText && p.Text != nil:
				notices++
			}
		}
		wantImages, wantNotices := 0, 0
		if i >= 2 {
			wantImages = 1
		} else {
			wantNotices = 1
		}
		if images != wantImages || notices != wantNotices {
			t.Fatalf("message %d: images=%d notices=%d, want images=%d notices=%d",
				i, images, notices, wantImages, wantNotices)
		}
	}
}

func TestTrimViewImagesUnlimited(t *testing.T) {
	msg := model.NewUserMessage(ViewMarkerPrefix + "1 image")
	msg.AddImageData([]byte("png"), "auto", "png")
	messages := []model.Message{msg}

	if dropped := trimViewImages(messages, 0); dropped != 0 {
		t.Fatalf("dropped = %d, want 0 for unlimited", dropped)
	}
	if len(messages[0].ContentParts) != 1 || messages[0].ContentParts[0].Type != model.ContentTypeImage {
		t.Fatalf("unlimited must not trim: %+v", messages[0].ContentParts)
	}
}

func TestEnqueueViewImageRefundsBudgetOnFailure(t *testing.T) {
	fake := &fakeSteerRunner{err: errors.New("runner: request id not running")}
	e := newViewTestEngine(fake)
	ctx := viewRequestContext("req-1")
	setViewLimit(e, 2)

	for i := 0; i < 2; i++ {
		if err := e.runtime.enqueueViewImage(ctx, model.NewUserMessage(ViewMarkerPrefix+"1 image")); err == nil {
			t.Fatalf("attempt %d must surface the runner error", i)
		}
	}
	fake.err = nil
	for i := 0; i < 2; i++ {
		if err := e.runtime.enqueueViewImage(ctx, model.NewUserMessage(ViewMarkerPrefix+"1 image")); err != nil {
			t.Fatalf("budget must be intact after failed attempts (delivery %d): %v", i, err)
		}
	}
	if err := e.runtime.enqueueViewImage(ctx, model.NewUserMessage(ViewMarkerPrefix+"1 image")); err == nil {
		t.Fatal("delivery beyond the configured limit must be refused")
	}
}

func TestEnqueueViewImageSurfacesRunnerError(t *testing.T) {
	fake := &fakeSteerRunner{err: errors.New("runner: request id not running")}
	e := newViewTestEngine(fake)
	ctx := viewRequestContext("req-1")

	if err := e.runtime.enqueueViewImage(ctx, model.NewUserMessage(ViewMarkerPrefix+"1 image")); err == nil {
		t.Fatal("enqueue must surface the runner error")
	}
	fake.err = nil
	if err := e.runtime.enqueueViewImage(ctx, model.NewUserMessage(ViewMarkerPrefix+"1 image")); err != nil {
		t.Fatalf("a failed delivery must not block later ones: %v", err)
	}
}

func viewMarkerMessage() model.Message {
	msg := model.NewUserMessage(ViewMarkerPrefix + "1 image")
	msg.AddImageData([]byte("secret-png-bytes"), "auto", "png")
	return msg
}

func TestEmitChoiceDropsViewMarkerMessage(t *testing.T) {
	e := newViewTestEngine(nil)
	e.runtime.config.replace(&config.Config{})

	e.emitChoice(model.Choice{Index: 0, Message: viewMarkerMessage()}, false)

	if records := e.Records(); len(records) != 0 {
		t.Fatalf("records = %v, want the view marker to be dropped", records)
	}
}

func TestReplayEventDropsViewMarkerMessage(t *testing.T) {
	e := newViewTestEngine(nil)

	e.replayEvent(&event.Event{
		Author: "user",
		Response: &model.Response{Choices: []model.Choice{{
			Index:   0,
			Message: viewMarkerMessage(),
		}}},
	})
	if records := e.Records(); len(records) != 0 {
		t.Fatalf("replay records = %v, want the view marker to be dropped", records)
	}

	e.replayEvent(&event.Event{
		Author: "user",
		Response: &model.Response{Choices: []model.Choice{{
			Index:   0,
			Message: model.NewUserMessage("看一下这张图"),
		}}},
	})
	records := e.Records()
	if len(records) != 1 {
		t.Fatalf("records = %d, want the ordinary user message replayed", len(records))
	}
	var rec struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(records[0]), &rec); err != nil {
		t.Fatalf("record json: %v", err)
	}
	if rec.Type != RecUser || rec.Text != "看一下这张图" {
		t.Fatalf("record = %+v, want the user text replayed verbatim", rec)
	}
}

func TestIsHiddenUserRecordOnlyMatchesInjectedUserMessages(t *testing.T) {
	if !isHiddenUserRecord(viewMarkerMessage()) {
		t.Fatal("view marker user message must be hidden")
	}
	marker := model.NewUserMessage(ViewMarkerPrefix + "2 image")
	if !isHiddenUserRecord(marker) {
		t.Fatal("marker without image parts must still be hidden")
	}
	for _, msg := range []model.Message{
		model.NewUserMessage("普通用户输入"),
		model.NewUserMessage("look at " + ViewMarkerPrefix + "1 image"),
		{Role: model.RoleAssistant, Content: ViewMarkerPrefix + "1 image"},
		{Role: model.RoleTool, ToolID: "call-1", Content: ViewMarkerPrefix + "1 image"},
	} {
		if isHiddenUserRecord(msg) {
			t.Fatalf("message must not be hidden: role=%q content=%q", msg.Role, msg.Content)
		}
	}
}
