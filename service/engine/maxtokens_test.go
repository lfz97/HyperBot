package engine

// clampMaxTokens 的图片 token 估算测试：框架计数器只数文本，图片必须按尺寸补估，
// 否则钳制偏松（输入+max_tokens 超窗被 provider 拒）。

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

// fixedCounter 每条消息固定 token 数的桩计数器，隔离文本计数、只观察图片增量。
type fixedCounter struct{ perMessage int }

func (c fixedCounter) CountTokens(_ context.Context, _ model.Message) (int, error) {
	return c.perMessage, nil
}

func (c fixedCounter) CountTokensRange(_ context.Context, _ []model.Message, start, end int) (int, error) {
	return c.perMessage * (end - start), nil
}

func pngOfSize(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestEstimateImageTokens(t *testing.T) {
	if got := estimateImageTokens(pngOfSize(t, 1000, 1000)); got != 1000*1000/750 {
		t.Fatalf("1000x1000 estimate = %d, want %d", got, 1000*1000/750)
	}
	if got := estimateImageTokens(pngOfSize(t, 1, 1)); got != 85 {
		t.Fatalf("tiny image estimate = %d, want floor 85", got)
	}
	if got := estimateImageTokens([]byte("not an image")); got != 2000 {
		t.Fatalf("undecodable data estimate = %d, want conservative 2000", got)
	}
}

func TestClampIncludesImageTokens(t *testing.T) {
	cfg := &TokenClampConfig{Counter: fixedCounter{100}, ContextWindow: 100000, CfgMaxTokens: 90000}

	clampWith := func(msgs []model.Message) int {
		mt := cfg.CfgMaxTokens
		req := &model.Request{Messages: msgs}
		req.MaxTokens = &mt
		clampMaxTokens(context.Background(), req, cfg)
		return *req.MaxTokens
	}

	textOnly := clampWith([]model.Message{model.NewUserMessage("hello")})
	withImage := model.NewUserMessage("[view] attached 1 image")
	withImage.AddImageData(pngOfSize(t, 1000, 1000), "auto", "png")
	imageTurn := clampWith([]model.Message{withImage})

	wantDelta := 1000 * 1000 / 750
	if textOnly-imageTurn != wantDelta {
		t.Fatalf("clamp must subtract the image estimate: textOnly=%d withImage=%d, want delta %d",
			textOnly, imageTurn, wantDelta)
	}
}
