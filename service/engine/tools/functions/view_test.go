package functions

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func makePNG(t *testing.T, w, h int, noise bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(1))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if noise {
				img.Set(x, y, color.RGBA{R: uint8(rng.Intn(256)), G: uint8(rng.Intn(256)), B: uint8(rng.Intn(256)), A: 255})
			} else {
				img.Set(x, y, color.RGBA{R: uint8(x * 255 / w), G: uint8(y * 255 / h), B: 128, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func writeBytes(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func callViewImage(t *testing.T, path string) map[string]string {
	t.Helper()
	res, err := viewImageInDir(context.Background(), "", viewImageRequest{Path: path})
	if err != nil {
		t.Fatalf("ViewImage: %v", err)
	}
	return res
}

func outputBytes(t *testing.T, res map[string]string) []byte {
	t.Helper()
	b, err := os.ReadFile(res[viewImageFileKey])
	if err != nil {
		t.Fatalf("read compressed temp file: %v", err)
	}
	return b
}

func TestViewImageSmallPassesThroughUnchanged(t *testing.T) {
	data := makePNG(t, 64, 64, false)
	path := writeBytes(t, filepath.Join(t.TempDir(), "small.png"), data)

	res := callViewImage(t, path)
	if res[viewImagePathKey] != path || res[viewImageFormatKey] != "png" {
		t.Fatalf("result = %+v", res)
	}
	if _, ok := res[viewImageNoteKey]; ok {
		t.Fatalf("an image within all limits must not be re-encoded, got Note %q", res[viewImageNoteKey])
	}
	if got := outputBytes(t, res); !bytes.Equal(got, data) {
		t.Fatal("compressed output must equal the original when no compression is needed")
	}
	if res[viewImageFileKey] == path {
		t.Fatal("File must be a temp copy, not the original path")
	}
}

func TestViewImageDownscalesLargeDimensions(t *testing.T) {
	path := writeBytes(t, filepath.Join(t.TempDir(), "wide.png"), makePNG(t, 3000, 2000, false))

	res := callViewImage(t, path)
	out := outputBytes(t, res)
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if cfg.Width > maxOutputDim || cfg.Height > maxOutputDim {
		t.Fatalf("output %dx%d exceeds max dim %d", cfg.Width, cfg.Height, maxOutputDim)
	}
	if !strings.Contains(res[viewImageNoteKey], "resized 3000x2000") {
		t.Fatalf("Note must report the resize, got %q", res[viewImageNoteKey])
	}
	if base64.StdEncoding.EncodedLen(len(out)) > maxOutputBase64Bytes {
		t.Fatal("output over base64 budget")
	}
}

func TestViewImageReencodesWhenOverByteBudget(t *testing.T) {
	// 1200x1200 随机像素尺寸未超限但体积超预算，须触发重编码
	path := writeBytes(t, filepath.Join(t.TempDir(), "noise.png"), makePNG(t, 1200, 1200, true))

	res := callViewImage(t, path)
	out := outputBytes(t, res)
	if base64.StdEncoding.EncodedLen(len(out)) > maxOutputBase64Bytes {
		t.Fatalf("output base64 %d over budget %d", base64.StdEncoding.EncodedLen(len(out)), maxOutputBase64Bytes)
	}
	if res[viewImageFormatKey] != "jpeg" {
		t.Fatalf("over-budget image must be re-encoded to jpeg, got %q", res[viewImageFormatKey])
	}
	if !strings.Contains(res[viewImageNoteKey], "re-encoded png -> jpeg") {
		t.Fatalf("Note must report the re-encode, got %q", res[viewImageNoteKey])
	}
	if _, _, err := image.Decode(bytes.NewReader(out)); err != nil {
		t.Fatalf("output is not a decodable image: %v", err)
	}
}

func TestViewImageIdentifiesByContentNotExtension(t *testing.T) {
	dir := t.TempDir()
	mislabeled := writeBytes(t, filepath.Join(dir, "b.jpg"), makePNG(t, 32, 32, false))
	res := callViewImage(t, mislabeled)
	if res[viewImageFormatKey] != "png" {
		t.Fatalf("format = %q, want png (content-based)", res[viewImageFormatKey])
	}
}

func TestViewImageRejectsNonImagesRegardlessOfExtension(t *testing.T) {
	dir := t.TempDir()
	text := writeBytes(t, filepath.Join(dir, "notes.png"), []byte("just text, not an image"))
	binary := writeBytes(t, filepath.Join(dir, "bin.png"), []byte{0x00, 0x01, 0x02, 0xfe, 0xff})

	for _, path := range []string{text, binary} {
		_, err := viewImageInDir(context.Background(), "", viewImageRequest{Path: path})
		if err == nil || !strings.Contains(err.Error(), "unsupported image type") {
			t.Fatalf("%s: want unsupported image type error, got %v", path, err)
		}
	}
}

func TestViewImageEnforcesInputHardLimit(t *testing.T) {
	dir := t.TempDir()
	over := filepath.Join(dir, "over.png")
	f, err := os.Create(over)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxInputBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()

	if _, err := viewImageInDir(context.Background(), "", viewImageRequest{Path: over}); err == nil ||
		!strings.Contains(err.Error(), "image too large") {
		t.Fatalf("over-limit input must be rejected with the size limit, got %v", err)
	}
}

func TestViewImageRejectsBadPaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "dir.png"), 0755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path string
		want string
	}{
		{"", "`Path` cannot be empty"},
		{"   ", "`Path` cannot be empty"},
		{filepath.Join(dir, "missing.png"), "no such file"},
		{filepath.Join(dir, "dir.png"), "path is a directory"},
	}
	for _, c := range cases {
		_, err := viewImageInDir(context.Background(), "", viewImageRequest{Path: c.path})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("path %q: want error containing %q, got %v", c.path, c.want, err)
		}
	}
}

func TestParseViewImageResult(t *testing.T) {
	path := writeBytes(t, filepath.Join(t.TempDir(), "w.png"), makePNG(t, 16, 16, false))
	res := callViewImage(t, path)

	img, ok := ParseViewImageResult(res)
	if !ok || img.File != res[viewImageFileKey] || img.Format != "png" || img.Path != path {
		t.Fatalf("ParseViewImageResult = %+v, %v", img, ok)
	}

	if _, ok := ParseViewImageResult(ViewImageUndelivered(errors.New("x"))); ok {
		t.Fatal("an undelivered result must not be parsed as a loadable image")
	}
	if _, ok := ParseViewImageResult(map[string]string{"Content": "text"}); ok {
		t.Fatal("another tool's result must not be parsed as view_image")
	}
	if _, ok := ParseViewImageResult(nil); ok {
		t.Fatal("nil result must not be delivered")
	}
}

func TestViewImageUndelivered(t *testing.T) {
	res := ViewImageUndelivered(errors.New("no active run to steer"))
	if _, ok := ParseViewImageResult(res); ok {
		t.Fatalf("undelivered result must not be deliverable: %+v", res)
	}
	if !strings.Contains(res[viewImageFailedKey], "not delivered") ||
		!strings.Contains(res[viewImageFailedKey], "no active run to steer") {
		t.Fatalf("undelivered result must explain the failure: %+v", res)
	}
}

func TestGetViewImageToolsCallable(t *testing.T) {
	tools := GetViewImageTools()
	if len(tools) != 1 {
		t.Fatalf("GetViewImageTools returned %d tools, want 1", len(tools))
	}
	if name := tools[0].Declaration().Name; name != ViewImageToolName {
		t.Fatalf("tool name = %q, want %q", name, ViewImageToolName)
	}
	callable, ok := tools[0].(tool.CallableTool)
	if !ok {
		t.Fatalf("view_image tool is %T, which the framework cannot execute", tools[0])
	}
	if _, err := callable.Call(context.Background(), []byte(`{"Path":""}`)); err == nil {
		t.Fatal("Call must reach ViewImage's own validation")
	}
}
