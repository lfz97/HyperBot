package functionTools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/h2non/filetype"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const ViewImageToolName string = "view_image"

const viewImageDescription = `Load a local image file so you can see its contents.
One path per call; to view several images, call this tool once per image.
The image is delivered to you in a follow-up user message after this tool result.
Large images are automatically downscaled and re-encoded to fit; the Note field tells you what changed, so small text may be less legible than in the original.
The original file may be at most 32 MB. Files are identified by their content, not by extension; supported: png, jpeg, webp, gif (first frame).
Use this only for images. For text or code files use read_file instead.`

const (
	viewImagePathKey   = "Path"
	viewImageFormatKey = "Format"
	viewImageFileKey   = "File" // 压缩版临时文件路径，由 AfterTool 回调读入 user 消息后删除
	viewImageNoteKey   = "Note"
	viewImageFailedKey = "Failed"
)

type viewImageRequest struct {
	Path string `json:"Path" jsonschema:"description=Local image file path, absolute or relative to the current working directory."`
}

// ViewImageResult 表示已校验压缩的待投递图片路径与格式。
type ViewImageResult struct {
	Path   string
	File   string
	Format string
}

// ViewImage 校验本地图片并按预算压缩写入临时文件，供 AfterTool 回调读取投递给模型。
func ViewImage(ctx context.Context, req viewImageRequest) (map[string]string, error) {
	return viewImageInDir(ctx, "", req)
}

func viewImageInDir(_ context.Context, workDir string, req viewImageRequest) (map[string]string, error) {
	path := strings.TrimSpace(req.Path)
	if path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	resolved := resolvePath(workDir, path)
	format, err := checkImage(resolved)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, err
	}
	out, outFormat, note, err := compressImage(data, format)
	if err != nil {
		return nil, err
	}
	tmp, err := writeTempImage(out, outFormat)
	if err != nil {
		return nil, err
	}
	result := map[string]string{
		viewImagePathKey:   path,
		viewImageFormatKey: outFormat,
		viewImageFileKey:   tmp,
	}
	if note != "" {
		result[viewImageNoteKey] = note
	}
	return result, nil
}

// viewImageFormats 限制允许的图片 MIME 白名单，并将 jpg 统一映射为 jpeg 以兼容各 provider。
var viewImageFormats = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpeg",
	"image/webp": "webp",
	"image/gif":  "gif",
}

// checkImage 校验图片路径、体积上限并通过文件头魔数探测返回图片格式。
func checkImage(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", errors.New("path is a directory")
	}
	if info.Size() > maxInputBytes {
		return "", fmt.Errorf("image too large: %d bytes (max %d)", info.Size(), maxInputBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	kind, _ := filetype.Match(head[:n]) // 未知类型返回 Unknown 而非靠 err 区分
	mime := kind.MIME.Value
	if mime == "" {
		mime = "unrecognized content"
	}
	format, ok := viewImageFormats[mime]
	if !ok {
		return "", fmt.Errorf("unsupported image type %q (supported: png, jpeg, webp, gif)", mime)
	}
	return format, nil
}

// ParseViewImageResult 从工具结果中提取可投递的压缩图片信息，无效或失败结果返回 false。
func ParseViewImageResult(result any) (ViewImageResult, bool) {
	m, ok := result.(map[string]string)
	if !ok || m[viewImageFileKey] == "" || m[viewImageFormatKey] == "" {
		return ViewImageResult{}, false
	}
	return ViewImageResult{Path: m[viewImagePathKey], File: m[viewImageFileKey], Format: m[viewImageFormatKey]}, true
}

// ViewImageUndelivered 构造图片投递失败时的替代结果（省略 File、填充 Failed），避免模型误判已看图。
func ViewImageUndelivered(err error) map[string]string {
	return map[string]string{
		viewImageFailedKey: "image was not delivered to the model: " + err.Error(),
	}
}

// GetViewImageTools 返回 view_image 工具（仅在开启 model.vision 时注册给主 Agent）。
func GetViewImageTools() []tool.Tool {
	return GetViewImageToolsInDir("")
}

// GetViewImageToolsInDir 返回绑定了相对路径工作目录 workDir 的 view_image 工具。
func GetViewImageToolsInDir(workDir string) []tool.Tool {
	return []tool.Tool{function.NewFunctionTool(
		func(ctx context.Context, req viewImageRequest) (map[string]string, error) {
			return viewImageInDir(ctx, workDir, req)
		},
		function.WithName(ViewImageToolName),
		function.WithDescription(viewImageDescription),
	)}
}
