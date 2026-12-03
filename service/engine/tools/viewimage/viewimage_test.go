package viewimage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// writePNG 在临时目录写一个假图片文件；view 只做字节搬运，不解析内容。
func writePNG(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestViewLoadsImagesInArgumentOrder(t *testing.T) {
	dir := t.TempDir()
	a := writePNG(t, dir, "a.png", []byte("png-a"))
	b := writePNG(t, dir, "b.jpg", []byte("jpg-b"))

	result, err := View(context.Background(), request{Paths: []string{a, b}, Detail: "HIGH"})
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	if len(result.images) != 2 {
		t.Fatalf("images = %d, want 2", len(result.images))
	}
	if got := string(result.images[0].data); got != "png-a" {
		t.Fatalf("first image data = %q, want png-a", got)
	}
	if result.images[0].format != "png" {
		t.Fatalf("first format = %q, want png", result.images[0].format)
	}
	// jpg 统一映射成 jpeg：有的 provider 不认 image/jpg。
	if result.images[1].format != "jpeg" {
		t.Fatalf("second format = %q, want jpeg", result.images[1].format)
	}
	if result.images[0].detail != "high" {
		t.Fatalf("detail = %q, want high (normalized)", result.images[0].detail)
	}
	if !strings.Contains(result.Text, a) || !strings.Contains(result.Text, b) {
		t.Fatalf("text %q must name both loaded paths", result.Text)
	}
}

func TestViewReportsPerPathFailuresWithoutError(t *testing.T) {
	dir := t.TempDir()
	ok := writePNG(t, dir, "ok.png", []byte("png"))
	missing := filepath.Join(dir, "missing.png")
	textFile := writePNG(t, dir, "notes.txt", []byte("text"))

	result, err := View(context.Background(), request{Paths: []string{ok, missing, textFile}})
	if err != nil {
		t.Fatalf("per-path failures must not fail the call: %v", err)
	}
	if len(result.images) != 1 {
		t.Fatalf("images = %d, want 1 (only the readable png)", len(result.images))
	}
	if !strings.Contains(result.Text, "failed:") {
		t.Fatalf("text %q must report the failed paths", result.Text)
	}
	if !strings.Contains(result.Text, "unsupported image format") {
		t.Fatalf("text %q must explain the unsupported format", result.Text)
	}
}

func TestViewRejectsEmptyAndOversizedCalls(t *testing.T) {
	if _, err := View(context.Background(), request{}); err == nil {
		t.Fatal("empty paths must be rejected")
	}
	paths := make([]string, maxImagesPerCall+1)
	for i := range paths {
		paths[i] = "x.png"
	}
	if _, err := View(context.Background(), request{Paths: paths}); err == nil {
		t.Fatalf("more than %d paths must be rejected", maxImagesPerCall)
	}
}

func TestResultJSONNeverContainsImageBytes(t *testing.T) {
	// images 是 unexported 字段：即使 formatter 缺席、框架按默认路径 JSON 序列化，
	// 图片字节也不会出现在工具结果里（图片只走 steer 队列）。
	result := Result{
		Text:   "view: loaded 1 image(s)",
		images: []image{{data: []byte("secret-bytes"), format: "png", detail: "auto"}},
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "secret-bytes") {
		t.Fatalf("serialized result leaked image bytes: %s", raw)
	}
	if !strings.Contains(string(raw), "view: loaded 1 image(s)") {
		t.Fatalf("serialized result lost the text: %s", raw)
	}
}

func TestSteerMessageCarriesMarkerAndImageParts(t *testing.T) {
	result := Result{
		Text: "view: loaded 2 image(s)",
		images: []image{
			{data: []byte("first"), format: "png", detail: "high"},
			{data: []byte("second"), format: "jpeg", detail: "auto"},
		},
	}
	msg, ok := result.SteerMessage()
	if !ok {
		t.Fatal("SteerMessage must report ok for images")
	}
	if msg.Role != model.RoleUser {
		t.Fatalf("role = %q, want user", msg.Role)
	}
	if !IsViewMarker(msg.Content) {
		t.Fatalf("content %q must carry the view marker", msg.Content)
	}
	if len(msg.ContentParts) != 2 {
		t.Fatalf("parts = %d, want 2", len(msg.ContentParts))
	}
	if got := string(msg.ContentParts[0].Image.Data); got != "first" {
		t.Fatalf("first part data = %q, want first", got)
	}
	if msg.ContentParts[0].Image.Detail != "high" {
		t.Fatalf("first detail = %q, want high", msg.ContentParts[0].Image.Detail)
	}

	if _, ok := (Result{}).SteerMessage(); ok {
		t.Fatal("empty result must not produce a steer message")
	}
}

func TestIsViewMarkerIgnoresOrdinaryUserText(t *testing.T) {
	if IsViewMarker("look at this screenshot") {
		t.Fatal("ordinary user text must not be treated as a view marker")
	}
	if !IsViewMarker("  " + MarkerPrefix + "2 image(s)") {
		t.Fatal("marker with leading spaces must be recognized")
	}
}

func TestAfterToolCallbackEnqueuesAndKeepsResult(t *testing.T) {
	result := Result{
		Text:   "view: loaded 1 image(s)",
		images: []image{{data: []byte("png"), format: "png", detail: "auto"}},
	}
	var delivered []model.Message
	enqueue := func(msg model.Message) error {
		delivered = append(delivered, msg)
		return nil
	}

	callback := AfterToolCallback(enqueue)
	out, err := callback(context.Background(), &tool.AfterToolArgs{
		ToolName: ToolName,
		Result:   result,
	})
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if len(delivered) != 1 {
		t.Fatalf("enqueued %d messages, want 1", len(delivered))
	}
	if !IsViewMarker(delivered[0].Content) {
		t.Fatalf("queued message %q must be a view marker", delivered[0].Content)
	}
	// 成功时不替换结果：正文仍由工具自己的 formatter 输出。
	if out != nil && out.CustomResult != nil {
		t.Fatalf("success must keep the tool result, got replacement %#v", out.CustomResult)
	}
}

func TestAfterToolCallbackReportsDeliveryFailure(t *testing.T) {
	result := Result{
		Text:   "view: loaded 1 image(s)",
		images: []image{{data: []byte("png"), format: "png", detail: "auto"}},
	}
	callback := AfterToolCallback(func(model.Message) error {
		return errors.New("runner: request id not running")
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{
		ToolName: ToolName,
		Result:   result,
	})
	if err != nil {
		t.Fatalf("callback must not fail the tool: %v", err)
	}
	if out == nil || out.CustomResult == nil {
		t.Fatal("delivery failure must replace the result with a warning")
	}
	replacement, ok := out.CustomResult.(Result)
	if !ok {
		t.Fatalf("replacement type = %T, want Result", out.CustomResult)
	}
	if !strings.Contains(replacement.Text, "could not deliver") {
		t.Fatalf("replacement %q must explain the delivery failure", replacement.Text)
	}
	// 替换结果不带图片：不能再投递一次。
	if len(replacement.images) != 0 {
		t.Fatalf("replacement carries %d images, want 0", len(replacement.images))
	}
}

func TestAfterToolCallbackIgnoresOtherTools(t *testing.T) {
	called := false
	callback := AfterToolCallback(func(model.Message) error {
		called = true
		return nil
	})
	if _, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: "ReadFile", Result: "text"}); err != nil {
		t.Fatalf("callback: %v", err)
	}
	if called {
		t.Fatal("non-view tools must not enqueue images")
	}
	if _, err := callback(context.Background(), nil); err != nil {
		t.Fatalf("nil args must be tolerated: %v", err)
	}
}

func TestResultFormatterRendersPlainText(t *testing.T) {
	formatter := viewTool{}.ResultFormatter()
	content, err := formatter.Format(context.Background(), Result{Text: "view: loaded 2 image(s)"})
	if err != nil {
		t.Fatalf("format: %v", err)
	}
	if content != "view: loaded 2 image(s)" {
		t.Fatalf("content = %q, want the raw text without JSON quoting", content)
	}
}
