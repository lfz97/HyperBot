package agent

// callbacks.go 里 view AfterTool 回调的单元测试：从工具结果里取路径、读文件、
// 组装成一条排队 user 消息；投递失败时替换结果。工具结果用真实工具调出来，
// 保证回调解析的形状与工具实际返回的一致。

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// callView 经框架入口调用真实的 view 工具，返回 AfterTool 回调会看到的结果。
func callView(t *testing.T, paths []string, detail string) any {
	t.Helper()
	args, err := json.Marshal(map[string]any{"Paths": paths, "Detail": detail})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	res, err := functionTools.GetViewTools()[0].(tool.CallableTool).Call(context.Background(), args)
	if err != nil {
		t.Fatalf("view.Call: %v", err)
	}
	return res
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

func TestViewSteerAfterToolEnqueuesImagesInOrder(t *testing.T) {
	dir := t.TempDir()
	a := writeImage(t, filepath.Join(dir, "a.png"), []byte("\x89PNG\r\n\x1a\nfirst"))
	b := writeImage(t, filepath.Join(dir, "b.jpg"), []byte("\xFF\xD8\xFF\xE0second"))
	result := callView(t, []string{a, b}, "high")

	var delivered []model.Message
	callback := viewSteerAfterTool(func(msg model.Message) error {
		delivered = append(delivered, msg)
		return nil
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: functionTools.ViewToolName, Result: result})
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	// 成功不替换结果：工具结果原样保留。
	if out != nil && out.CustomResult != nil {
		t.Fatalf("success must keep the tool result, got replacement %#v", out.CustomResult)
	}
	if len(delivered) != 1 {
		t.Fatalf("enqueued %d messages, want 1", len(delivered))
	}
	msg := delivered[0]
	if msg.Role != model.RoleUser || msg.Content != ViewMarkerPrefix+"2 image(s)" {
		t.Fatalf("queued message = role %q content %q", msg.Role, msg.Content)
	}
	parts := imageParts(msg)
	if len(parts) != 2 {
		t.Fatalf("image parts = %d, want 2", len(parts))
	}
	if string(parts[0].Image.Data) != "\x89PNG\r\n\x1a\nfirst" || parts[0].Image.Format != "png" {
		t.Fatalf("first part = format %q data %q", parts[0].Image.Format, parts[0].Image.Data)
	}
	if parts[1].Image.Format != "jpeg" {
		t.Fatalf("second part format = %q, want jpeg", parts[1].Image.Format)
	}
	if parts[0].Image.Detail != "high" || parts[1].Image.Detail != "high" {
		t.Fatalf("detail must be taken from the tool result: %q / %q", parts[0].Image.Detail, parts[1].Image.Detail)
	}
}

func TestViewSteerAfterToolIgnoresUnrelatedResults(t *testing.T) {
	called := false
	callback := viewSteerAfterTool(func(model.Message) error {
		called = true
		return nil
	})
	dir := t.TempDir()
	cases := map[string]*tool.AfterToolArgs{
		"nil args":         nil,
		"another tool":     {ToolName: "ReadFile", Result: map[string]string{"Content": "x"}},
		"tool error":       {ToolName: functionTools.ViewToolName, Result: nil, Error: errors.New("bad args")},
		"nothing loaded":  {ToolName: functionTools.ViewToolName, Result: callView(t, []string{filepath.Join(dir, "none.png")}, "")},
		"non-view result": {ToolName: functionTools.ViewToolName, Result: "plain text"},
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
	result := callView(t, []string{writeImage(t, filepath.Join(t.TempDir(), "a.png"), []byte("\x89PNG\r\n\x1a\n"))}, "")
	callback := viewSteerAfterTool(func(model.Message) error {
		return errors.New("too many image deliveries in this turn")
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: functionTools.ViewToolName, Result: result})
	if err != nil {
		t.Fatalf("delivery failure must not fail the tool: %v", err)
	}
	replacement, ok := out.CustomResult.(map[string]string)
	if !ok {
		t.Fatalf("replacement type = %T, want map[string]string", out.CustomResult)
	}
	if images, _, ok := functionTools.ParseViewResult(replacement); ok || len(images) != 0 {
		t.Fatalf("replacement must not be deliverable: %+v", images)
	}
	if !strings.Contains(replacement["Failed"], "not delivered") ||
		!strings.Contains(replacement["Failed"], "too many image deliveries") {
		t.Fatalf("replacement must explain the delivery failure: %+v", replacement)
	}
}

func TestViewSteerAfterToolReportsFileReadFailure(t *testing.T) {
	// 工具校验通过之后、回调读文件之前，文件没了：必须替换结果，不能带着残缺的
	// 图片列表投递，更不能 panic。
	path := writeImage(t, filepath.Join(t.TempDir(), "gone.png"), []byte("\x89PNG\r\n\x1a\n"))
	result := callView(t, []string{path}, "")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	called := false
	callback := viewSteerAfterTool(func(model.Message) error {
		called = true
		return nil
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: functionTools.ViewToolName, Result: result})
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
	if !IsViewMarker("  " + ViewMarkerPrefix + "2 image(s)") {
		t.Fatal("marker with leading spaces must be recognized")
	}
}
