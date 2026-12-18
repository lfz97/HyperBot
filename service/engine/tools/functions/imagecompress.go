package functionTools

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	_ "image/gif" // 注册 gif 解码（仅取首帧）
	"image/jpeg"
	_ "image/png"
	"os"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	maxInputBytes        = 32 << 20   // 原始文件大小上限（防解码 OOM）
	maxInputPixels       = 40_000_000 // 解码前头校验像素上限
	maxOutputBase64Bytes = 2_000_000  // base64 后体积预算，兼容各家上限并控制会话落盘体量
	maxOutputDim         = 2000       // 输出长边上限
	jpegQuality          = 80         // 兼顾截屏文字可读性与体积
)

// compressImage 将图片缩放并重编码为 JPEG 以满足尺寸与 base64 预算（未超限则原样返回；每次重试均从原图缩放防累积失真）。
func compressImage(data []byte, srcFormat string) ([]byte, string, string, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", "", fmt.Errorf("decode image header: %w", err)
	}
	if cfg.Width*cfg.Height > maxInputPixels {
		return nil, "", "", fmt.Errorf("image dimensions too large: %dx%d (max %d pixels)", cfg.Width, cfg.Height, maxInputPixels)
	}
	if cfg.Width <= maxOutputDim && cfg.Height <= maxOutputDim &&
		base64.StdEncoding.EncodedLen(len(data)) <= maxOutputBase64Bytes {
		return data, srcFormat, "", nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", "", fmt.Errorf("decode image: %w", err)
	}
	origW, origH := img.Bounds().Dx(), img.Bounds().Dy()

	w, h := origW, origH
	if w > maxOutputDim || h > maxOutputDim {
		if w >= h {
			h = h * maxOutputDim / w
			w = maxOutputDim
		} else {
			w = w * maxOutputDim / h
			h = maxOutputDim
		}
	}
	for {
		src := img
		if w != origW || h != origH {
			dst := image.NewRGBA(image.Rect(0, 0, w, h))
			draw.CatmullRom.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Over, nil)
			src = dst
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: jpegQuality}); err != nil {
			return nil, "", "", fmt.Errorf("encode jpeg: %w", err)
		}
		out := buf.Bytes()
		if base64.StdEncoding.EncodedLen(len(out)) <= maxOutputBase64Bytes {
			return out, "jpeg", compressionNote(origW, origH, w, h, srcFormat, len(data), len(out)), nil
		}
		if w <= 256 && h <= 256 {
			return nil, "", "", fmt.Errorf("cannot compress image under %d bytes (base64)", maxOutputBase64Bytes)
		}
		w, h = w*3/4, h*3/4
		if w < 1 {
			w = 1
		}
		if h < 1 {
			h = 1
		}
	}
}

// compressionNote 生成压缩变化说明，未改动时返回空串。
func compressionNote(origW, origH, w, h int, srcFormat string, origBytes, outBytes int) string {
	var note string
	if w != origW || h != origH {
		note = fmt.Sprintf("resized %dx%d -> %dx%d", origW, origH, w, h)
	}
	if srcFormat != "jpeg" {
		if note != "" {
			note += ", "
		}
		note += fmt.Sprintf("re-encoded %s -> jpeg", srcFormat)
	}
	if note != "" {
		note += fmt.Sprintf(" (%d KB -> %d KB)", origBytes/1024, outBytes/1024)
	}
	return note
}

// writeTempImage 将压缩图片写入临时文件供回调读取后删除。
func writeTempImage(data []byte, format string) (string, error) {
	f, err := os.CreateTemp("", "hyperbot-view-*."+format)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
