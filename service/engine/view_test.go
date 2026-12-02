package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/viewimage"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestMergeViewCallDeduplicatesByCallID(t *testing.T) {
	view := model.ToolCall{
		ID:       "call_1",
		Function: model.FunctionDefinitionParam{Name: viewimage.ToolName, Arguments: []byte(`{"paths":["a.png"]}`)},
	}
	calls := mergeViewCall(nil, view)
	calls = mergeViewCall(calls, view)
	if len(calls) != 1 {
		t.Fatalf("calls=%d, want 1 after dedupe", len(calls))
	}
	if got := mergeViewCall(calls, model.ToolCall{
		ID:       "call_2",
		Function: model.FunctionDefinitionParam{Name: "read_file"},
	}); len(got) != 1 {
		t.Fatalf("non-view call must be ignored, got %d calls", len(got))
	}
}

func TestNewViewContinuationOrdersToolResultsBeforeImages(t *testing.T) {
	dir := t.TempDir()
	alpha := strings.Repeat("alpha-image-bytes-", 8)
	beta := strings.Repeat("beta-image-bytes-", 8)
	alphaPath := writeTempImage(t, dir, "alpha.png", []byte(alpha))
	betaPath := writeTempImage(t, dir, "beta.jpg", []byte(beta))
	missingPath := filepath.Join(dir, "missing.png")

	e := &Engine{}
	cont := e.newViewContinuation([]pendingViewCall{
		{CallID: "call_1", Arguments: viewCallArgs(t, []string{alphaPath}, "low")},
		{CallID: "call_2", Arguments: viewCallArgs(t, []string{betaPath, missingPath}, "high")},
	})

	if len(cont.messages) != 3 {
		t.Fatalf("messages=%d, want tool, tool, user", len(cont.messages))
	}
	if cont.messages[0].Role != model.RoleTool || cont.messages[0].ToolID != "call_1" {
		t.Fatalf("message[0]=%+v, want tool call_1", cont.messages[0])
	}
	if cont.messages[1].Role != model.RoleTool || cont.messages[1].ToolID != "call_2" {
		t.Fatalf("message[1]=%+v, want tool call_2", cont.messages[1])
	}
	imageMessage := cont.messages[2]
	if imageMessage.Role != model.RoleUser {
		t.Fatalf("last message role=%q, want user", imageMessage.Role)
	}
	if len(imageMessage.ContentParts) != 2 {
		t.Fatalf("image parts=%d, want 2", len(imageMessage.ContentParts))
	}
	for i, want := range []struct {
		data   []byte
		detail string
	}{
		{[]byte(alpha), "low"},
		{[]byte(beta), "high"},
	} {
		part := imageMessage.ContentParts[i]
		if part.Type != model.ContentTypeImage || part.Image == nil {
			t.Fatalf("part[%d]=%+v, want image", i, part)
		}
		if string(part.Image.Data) != string(want.data) {
			t.Fatalf("part[%d] data mismatch", i)
		}
		if part.Image.Detail != want.detail {
			t.Fatalf("part[%d] detail=%q, want %q", i, part.Image.Detail, want.detail)
		}
	}
	for _, callID := range []string{"call_1", "call_2"} {
		if !strings.Contains(cont.marker, callID) {
			t.Fatalf("marker=%q must contain %q for retry dedupe", cont.marker, callID)
		}
	}
	if !strings.Contains(cont.messages[1].Content, "failed") {
		t.Fatalf("tool result=%q must mention the missing image", cont.messages[1].Content)
	}

	for _, message := range cont.messages[:2] {
		for _, data := range [][]byte{[]byte(alpha), []byte(beta)} {
			if strings.Contains(message.Content, base64.StdEncoding.EncodeToString(data)) {
				t.Fatal("tool result must not contain image base64")
			}
		}
	}
}

func TestUnpersistedViewMessagesReturnsSuffix(t *testing.T) {
	e, sess := newViewSessionEngine(t)
	cont := e.newViewContinuation([]pendingViewCall{
		{CallID: "call_1", Arguments: viewCallArgs(t, []string{writeTempImage(t, t.TempDir(), "a.png", []byte("a"))}, "")},
		{CallID: "call_2", Arguments: viewCallArgs(t, []string{writeTempImage(t, t.TempDir(), "b.png", []byte("b"))}, "")},
	})
	appendTestMessage(t, e, sess, "user", model.NewUserMessage("open the images"))
	appendTestMessage(t, e, sess, e.Agentname, cont.messages[0])

	suffix := e.unpersistedViewMessages(context.Background(), cont.messages)
	if len(suffix) != 2 {
		t.Fatalf("suffix=%d, want 2", len(suffix))
	}
	if suffix[0].Role != model.RoleTool || suffix[0].ToolID != "call_2" {
		t.Fatalf("suffix[0]=%+v, want tool call_2", suffix[0])
	}
	if suffix[1].Role != model.RoleUser || suffix[1].Content != cont.marker {
		t.Fatalf("suffix[1]=%+v, want the image user message", suffix[1])
	}

	appendTestMessage(t, e, sess, e.Agentname, cont.messages[1])
	appendTestMessage(t, e, sess, "user", cont.messages[2])
	if suffix := e.unpersistedViewMessages(context.Background(), cont.messages); len(suffix) != 0 {
		t.Fatalf("fully persisted suffix=%d, want 0", len(suffix))
	}
}

func TestTurnContinuesAfterViewCall(t *testing.T) {
	fake, e := newVisionTurnEngine(t)
	dir := t.TempDir()
	data := []byte(strings.Repeat("view-image-payload-", 8))
	imagePath := writeTempImage(t, dir, "shot.png", data)

	if !e.SubmitInput("look at the screenshot") {
		t.Fatal("idle engine must accept input")
	}
	<-fake.runCalled
	first := fake.lastRunOptions()
	if first.ToolExecutionFilter == nil {
		t.Fatal("vision run must install the tool execution filter")
	}
	if first.ToolExecutionFilter(context.Background(), viewimage.New()) {
		t.Fatal("view must be deferred to the engine")
	}

	fake.sendCurrent(&event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.Message{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID:       "call_view_1",
				Function: model.FunctionDefinitionParam{Name: viewimage.ToolName, Arguments: viewCallArgs(t, []string{imagePath}, "auto")},
			}},
		}}},
	}})

	<-fake.runCalled
	second := fake.lastRunOptions()
	if second.UserMessageRewriter == nil {
		t.Fatal("continuation run must install the user message rewriter")
	}
	rewritten, err := second.UserMessageRewriter(context.Background(), &agent.UserMessageRewriteArgs{})
	if err != nil {
		t.Fatalf("rewriter: %v", err)
	}
	if len(rewritten) != 2 || rewritten[0].Role != model.RoleTool || rewritten[1].Role != model.RoleUser {
		t.Fatalf("rewritten=%+v, want tool then image user message", rewritten)
	}
	if messages := fake.sentMessages(); len(messages) != 2 || messages[0] != "look at the screenshot" || messages[1] != "" {
		t.Fatalf("sent messages=%q, want original prompt then clean continuation", messages)
	}

	fake.closeCurrent()
	waitIdle(t, e)

	encoded := base64.StdEncoding.EncodeToString(data)
	for _, record := range e.Records() {
		if strings.Contains(record, encoded) {
			t.Fatal("TUI records must never contain image base64")
		}
	}
	if !strings.Contains(strings.Join(e.Records(), "\n"), "view: loaded 1 image(s)") {
		t.Fatal("TUI records should show the view tool result")
	}
}

// TestTerminalErrorStillContinuesDeferredViewCalls 锁住 runResult 的契约：
// err 非 nil 时 viewCalls 仍要生效——失败 run 可能已落盘 assistant(tool_calls)，
// 丢下它们会让重试因悬空调用失败。
func TestTerminalErrorStillContinuesDeferredViewCalls(t *testing.T) {
	fake, e := newVisionTurnEngine(t)
	imagePath := writeTempImage(t, t.TempDir(), "shot.png", []byte("payload"))

	if !e.SubmitInput("look at the screenshot") {
		t.Fatal("idle engine must accept input")
	}
	<-fake.runCalled
	// 重试控制器由 SubmitInput 重铸，必须在起跑后再压缩退避间隔。
	e.mu.Lock()
	e.retry.gap = 5 * time.Millisecond
	e.mu.Unlock()

	// 先发定稿 assistant(tool_calls)，再以 terminal error 收场。
	fake.mu.Lock()
	ch := fake.cur
	fake.mu.Unlock()
	ch <- &event.Event{Response: &model.Response{Choices: []model.Choice{{Message: model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{{
			ID:       "call_view_1",
			Function: model.FunctionDefinitionParam{Name: viewimage.ToolName, Arguments: viewCallArgs(t, []string{imagePath}, "auto")},
		}},
	}}}}}
	ch <- &event.Event{Response: &model.Response{
		Done:  true,
		Error: &model.ResponseError{Type: "api_error", Message: "boom"},
	}}
	close(ch)

	<-fake.runCalled // 重试：失败前收集到的 view 调用应转为续跑
	second := fake.lastRunOptions()
	if second.UserMessageRewriter == nil {
		t.Fatal("terminal error must not drop deferred view calls")
	}
	rewritten, err := second.UserMessageRewriter(context.Background(), &agent.UserMessageRewriteArgs{})
	if err != nil {
		t.Fatalf("rewriter: %v", err)
	}
	if len(rewritten) != 2 || rewritten[0].Role != model.RoleTool || rewritten[1].Role != model.RoleUser {
		t.Fatalf("rewritten=%+v, want tool then image user message", rewritten)
	}

	fake.closeCurrent()
	waitIdle(t, e)
}

func newVisionTurnEngine(t *testing.T) (*fakeManagedRunner, *Engine) {
	t.Helper()
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)
	e.Agentname = "HyperBot"
	e.config.replace(&config.Config{
		Model: config.Model{Vision: true},
		User:  config.User{UserID: "user-1"},
	})
	svc := inmemory.NewSessionService()
	key := session.Key{AppName: e.Agentname, UserID: "user-1", SessionID: "s-direct-submit"}
	if _, err := svc.CreateSession(context.Background(), key, nil); err != nil {
		t.Fatalf("create session: %v", err)
	}
	e.SessionService_p = svc
	return fake, e
}

func newViewSessionEngine(t *testing.T) (*Engine, *session.Session) {
	t.Helper()
	e := &Engine{Agentname: "HyperBot"}
	e.config.replace(&config.Config{User: config.User{UserID: "user-1"}})
	e.AgentRunner_p = &Agentrunner{SessionId: "session-1"}
	svc := inmemory.NewSessionService()
	sess, err := svc.CreateSession(context.Background(), session.Key{
		AppName:   e.Agentname,
		UserID:    "user-1",
		SessionID: "session-1",
	}, nil)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	e.SessionService_p = svc
	return e, sess
}

func appendTestMessage(t *testing.T, e *Engine, sess *session.Session, author string, message model.Message) {
	t.Helper()
	evt := event.NewResponseEvent("inv-1", author, &model.Response{
		Choices: []model.Choice{{Index: 0, Message: message}},
	})
	if err := e.SessionService_p.AppendEvent(context.Background(), sess, evt); err != nil {
		t.Fatalf("append event: %v", err)
	}
}

func writeTempImage(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write image: %v", err)
	}
	return path
}

func viewCallArgs(t *testing.T, paths []string, detail string) []byte {
	t.Helper()
	args := map[string]any{"paths": paths}
	if detail != "" {
		args["detail"] = detail
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal view args: %v", err)
	}
	return raw
}
