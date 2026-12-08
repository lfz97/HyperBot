package engine

// callbacks.go 里 view AfterTool 回调的单元测试：从工具结果里取压缩版临时文件、
// 读文件、组装成一条排队 user 消息、读完即删；投递失败时替换结果。工具结果用
// 真实工具调出来，保证回调解析的形状与工具实际返回的一致。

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
	"testing"

	"HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// callViewImage 经框架入口调用真实的 view_image 工具，返回 AfterTool 回调会看到的结果。
func callViewImage(t *testing.T, path string) any {
	t.Helper()
	args, err := json.Marshal(map[string]any{"Path": path})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	res, err := functionTools.GetViewImageTools()[0].(tool.CallableTool).Call(context.Background(), args)
	if err != nil {
		t.Fatalf("view_image.Call: %v", err)
	}
	return res
}

// realPNG 生成一张真实编码的小 PNG：view_image 现在会真解码，假魔数字节过不了。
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
	img, ok := functionTools.ParseViewImageResult(result)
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
	callback := viewSteerAfterTool(func(msg model.Message) error {
		delivered = append(delivered, msg)
		return nil
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: functionTools.ViewImageToolName, Result: result})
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
	if msg.Role != model.RoleUser || msg.Content != ViewMarkerPrefix+"1 image" {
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
	// 临时文件读完即删；原文件不动。
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp file must be removed after the callback, stat err = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("original file must survive: %v", err)
	}
}

func TestViewSteerAfterToolIgnoresUnrelatedResults(t *testing.T) {
	called := false
	callback := viewSteerAfterTool(func(model.Message) error {
		called = true
		return nil
	})
	cases := map[string]*tool.AfterToolArgs{
		"nil args":        nil,
		"another tool":    {ToolName: "read_file", Result: map[string]string{"Content": "x"}},
		"tool error":      {ToolName: functionTools.ViewImageToolName, Result: nil, Error: errors.New("bad path")},
		"undelivered":     {ToolName: functionTools.ViewImageToolName, Result: functionTools.ViewImageUndelivered(errors.New("x"))},
		"non-view result": {ToolName: functionTools.ViewImageToolName, Result: "plain text"},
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
	callback := viewSteerAfterTool(func(model.Message) error {
		return errors.New("too many image deliveries in this turn")
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: functionTools.ViewImageToolName, Result: result})
	if err != nil {
		t.Fatalf("delivery failure must not fail the tool: %v", err)
	}
	replacement, ok := out.CustomResult.(map[string]string)
	if !ok {
		t.Fatalf("replacement type = %T, want map[string]string", out.CustomResult)
	}
	if _, ok := functionTools.ParseViewImageResult(replacement); ok {
		t.Fatalf("replacement must not be deliverable: %+v", replacement)
	}
	if !strings.Contains(replacement["Failed"], "not delivered") ||
		!strings.Contains(replacement["Failed"], "too many image deliveries") {
		t.Fatalf("replacement must explain the delivery failure: %+v", replacement)
	}
	// 投递失败也要清掉临时文件。
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp file must be removed even on delivery failure, stat err = %v", err)
	}
}

func TestViewSteerAfterToolReportsFileReadFailure(t *testing.T) {
	// 工具产出之后、回调读文件之前，临时文件没了：必须替换结果，不能 panic。
	result := callViewImage(t, writeImage(t, filepath.Join(t.TempDir(), "gone.png"), realPNG(t)))
	tmp := tempFileOf(t, result)
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}

	called := false
	callback := viewSteerAfterTool(func(model.Message) error {
		called = true
		return nil
	})
	out, err := callback(context.Background(), &tool.AfterToolArgs{ToolName: functionTools.ViewImageToolName, Result: result})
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
