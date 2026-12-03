package functionTools

// view 工具的单元测试：按内容识别格式、体积硬上限、逐路径失败不影响整次调用。
// 夹具用真实魔数——view 只认文件头，假字节会被判为非图片。

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

var (
	pngMagic  = []byte("\x89PNG\r\n\x1a\n")
	jpegMagic = []byte("\xFF\xD8\xFF\xE0\x00\x10JFIF")
	gifMagic  = []byte("GIF89a\x01\x00")
	webpMagic = []byte("RIFF\x04\x00\x00\x00WEBPVP8 ")
)

func writeBytes(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func callView(t *testing.T, paths []string, detail string) map[string]string {
	t.Helper()
	res, err := View(context.Background(), viewRequest{Paths: paths, Detail: detail})
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	return res
}

func loadedImages(t *testing.T, res map[string]string) []ViewImage {
	t.Helper()
	var images []ViewImage
	if err := json.Unmarshal([]byte(res[viewLoadedKey]), &images); err != nil {
		t.Fatalf("Loaded %q is not a JSON array of images: %v", res[viewLoadedKey], err)
	}
	return images
}

func TestViewLoadsImagesByContentInArgumentOrder(t *testing.T) {
	dir := t.TempDir()
	a := writeBytes(t, filepath.Join(dir, "a.png"), pngMagic)
	// 后缀与内容不符：.jpg 里是 PNG 字节，格式以内容为准。
	b := writeBytes(t, filepath.Join(dir, "b.jpg"), pngMagic)
	// 没有后缀的图片照样可用。
	c := writeBytes(t, filepath.Join(dir, "noext"), jpegMagic)

	res := callView(t, []string{a, b, c}, " HIGH ")
	images := loadedImages(t, res)
	if len(images) != 3 {
		t.Fatalf("loaded %d images, want 3: %+v", len(images), images)
	}
	want := []struct{ path, format string }{{a, "png"}, {b, "png"}, {c, "jpeg"}}
	for i, w := range want {
		if images[i].Path != w.path || images[i].Format != w.format {
			t.Fatalf("images[%d] = %+v, want path=%s format=%s", i, images[i], w.path, w.format)
		}
	}
	if res[viewDetailKey] != "high" {
		t.Fatalf("Detail = %q, want high (normalized)", res[viewDetailKey])
	}
	if _, ok := res[viewFailedKey]; ok {
		t.Fatalf("all paths succeeded but result carries Failed: %q", res[viewFailedKey])
	}
}

func TestViewRejectsNonImagesRegardlessOfExtension(t *testing.T) {
	dir := t.TempDir()
	text := writeBytes(t, filepath.Join(dir, "notes.png"), []byte("just text, not an image"))
	binary := writeBytes(t, filepath.Join(dir, "bin.png"), []byte{0x00, 0x01, 0x02, 0xfe, 0xff})

	res := callView(t, []string{text, binary}, "")
	if images := loadedImages(t, res); len(images) != 0 {
		t.Fatalf("non-images were loaded: %+v", images)
	}
	failed := res[viewFailedKey]
	if !strings.Contains(failed, text) || !strings.Contains(failed, binary) {
		t.Fatalf("Failed %q must name every rejected path", failed)
	}
	if !strings.Contains(failed, "unsupported image type") {
		t.Fatalf("Failed %q must explain the unsupported type", failed)
	}
}

func TestViewEnforcesHardSizeLimit(t *testing.T) {
	dir := t.TempDir()

	// 稀疏文件：体积到达上限而不必真的写入这么多字节。
	atLimit := filepath.Join(dir, "limit.png")
	f, err := os.Create(atLimit)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(int64(maxImageRawBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(pngMagic, 0); err != nil {
		t.Fatal(err)
	}
	f.Close()

	overLimit := filepath.Join(dir, "over.png")
	f, err = os.Create(overLimit)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(int64(maxImageRawBytes) + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()

	if images := loadedImages(t, callView(t, []string{atLimit}, "")); len(images) != 1 {
		t.Fatalf("an image of exactly %d bytes must be accepted", maxImageRawBytes)
	}
	res := callView(t, []string{overLimit}, "")
	if images := loadedImages(t, res); len(images) != 0 {
		t.Fatalf("an image over the limit was loaded: %+v", images)
	}
	if !strings.Contains(res[viewFailedKey], "image too large") {
		t.Fatalf("Failed %q must state the size limit", res[viewFailedKey])
	}
	// 上限折算成 base64 后不得超过设定值。
	if got := 4 * ((maxImageRawBytes + 2) / 3); got > maxImageBase64Bytes {
		t.Fatalf("base64 of a max-size image is %d bytes, over the %d limit", got, maxImageBase64Bytes)
	}
}

func TestViewReportsPerPathFailuresWithoutError(t *testing.T) {
	dir := t.TempDir()
	ok := writeBytes(t, filepath.Join(dir, "ok.gif"), gifMagic)
	missing := filepath.Join(dir, "missing.png")
	if err := os.Mkdir(filepath.Join(dir, "dir.png"), 0755); err != nil {
		t.Fatal(err)
	}

	res := callView(t, []string{ok, missing, filepath.Join(dir, "dir.png"), "  "}, "")
	if images := loadedImages(t, res); len(images) != 1 || images[0].Format != "gif" {
		t.Fatalf("loaded = %+v, want only the readable gif", images)
	}
	failed := res[viewFailedKey]
	if !strings.Contains(failed, missing) || !strings.Contains(failed, "path is a directory") {
		t.Fatalf("Failed %q must explain each failed path", failed)
	}
}

func TestViewRejectsEmptyAndOversizedCalls(t *testing.T) {
	if _, err := View(context.Background(), viewRequest{}); err == nil {
		t.Fatal("empty paths must be rejected")
	}
	paths := make([]string, maxImagesPerCall+1)
	for i := range paths {
		paths[i] = "x.png"
	}
	if _, err := View(context.Background(), viewRequest{Paths: paths}); err == nil {
		t.Fatalf("more than %d paths must be rejected", maxImagesPerCall)
	}
}

func TestParseViewResult(t *testing.T) {
	webp := writeBytes(t, filepath.Join(t.TempDir(), "w.webp"), webpMagic)
	res := callView(t, []string{webp}, "low")

	images, detail, ok := ParseViewResult(res)
	if !ok || len(images) != 1 || images[0].Format != "webp" || detail != "low" {
		t.Fatalf("ParseViewResult = %+v, %q, %v", images, detail, ok)
	}

	// 没有可用图片、不是 view 的结果、工具报错（nil）：都不得触发投递。
	empty := callView(t, []string{filepath.Join(t.TempDir(), "none.png")}, "")
	if _, _, ok := ParseViewResult(empty); ok {
		t.Fatal("a result with no loaded images must not be delivered")
	}
	if _, _, ok := ParseViewResult(map[string]string{"Content": "text"}); ok {
		t.Fatal("another tool's result must not be parsed as view")
	}
	if _, _, ok := ParseViewResult(nil); ok {
		t.Fatal("nil result must not be delivered")
	}
}

func TestViewUndelivered(t *testing.T) {
	res := ViewUndelivered("high", errors.New("no active run to steer"))
	images, _, ok := ParseViewResult(res)
	if ok || len(images) != 0 {
		t.Fatalf("undelivered result must carry no loadable images: %+v", images)
	}
	if res[viewDetailKey] != "high" || !strings.Contains(res[viewFailedKey], "not delivered") ||
		!strings.Contains(res[viewFailedKey], "no active run to steer") {
		t.Fatalf("undelivered result must keep detail and explain the failure: %+v", res)
	}
}

// view 必须是框架可执行的 CallableTool：GetViewTools 返回的实例直接经框架入口调用。
func TestGetViewToolsCallable(t *testing.T) {
	tools := GetViewTools()
	if len(tools) != 1 {
		t.Fatalf("GetViewTools returned %d tools, want 1", len(tools))
	}
	if name := tools[0].Declaration().Name; name != ViewToolName {
		t.Fatalf("tool name = %q, want %q", name, ViewToolName)
	}
	callable, ok := tools[0].(tool.CallableTool)
	if !ok {
		t.Fatalf("view tool is %T, which the framework cannot execute", tools[0])
	}
	if _, err := callable.Call(context.Background(), []byte(`{"Paths":[]}`)); err == nil {
		t.Fatal("Call must reach View's own validation")
	}
}
