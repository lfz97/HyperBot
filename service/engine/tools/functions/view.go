package functionTools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/h2non/filetype"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

// view 工具：让多模态模型按路径读取本地图片。
//
// 图片不能随 tool 消息返回——Chat Completions 的 tool 结果只能是字符串，图片
// ContentParts 会被适配器丢弃。所以工具只做校验并把可用的路径回给模型；真正把
// 图片送进模型的是 AfterTool 回调（agent 包的 viewSteerAfterTool）：它读这里
// 的结果、读文件、组装成一条 user 消息排进当前 run。

const (
	// ViewToolName 是模型可见的工具名。
	ViewToolName string = "view"

	// maxImagesPerCall 限制单次调用的图片数量，避免一次请求把上下文撑爆。
	maxImagesPerCall = 8

	// maxImageBase64Bytes 是单图编码后的体积上限。适配器把原图转成 base64
	// （体积 ×4/3）后随请求发送：Anthropic 单图上限 5MB，取 4.5MB 留余量；
	// 其余供应商更宽，按最严的一家设防，换供应商不会因为图片超限被拒。
	maxImageBase64Bytes = 4_500_000
)

// maxImageRawBytes 是 maxImageBase64Bytes 折算回原始字节数的上限（提示文案用）。
var maxImageRawBytes = base64.StdEncoding.DecodedLen(maxImageBase64Bytes)

const viewDescription = `Load local image files so you can see their contents.
Pass every image you need in one call; the images are delivered to you in a follow-up user message after this tool result.
Each image may be at most about 3.4 MB. Files are identified by their content, not by extension; supported: png, jpeg, webp, gif.
Use this only for images. For text or code files use ReadFile instead.`

// view 工具结果里的键。
const (
	viewLoadedKey = "Loaded" // JSON 数组字符串：[]ViewImage，按入参顺序
	viewFailedKey = "Failed" // 没能加载的路径及原因；全部成功时不存在
	viewDetailKey = "Detail" // 归一后的 detail（low/high/auto）
)

// ViewImage 是 view 校验通过的一张图片：Path 是模型传入的路径，Format 是按
// 文件内容探测出的格式（png/jpeg/webp/gif）。
type ViewImage struct {
	Path   string `json:"Path"`
	Format string `json:"Format"`
}

// viewRequest 是 view 的入参；字段说明直接成为给模型看的 schema。
type viewRequest struct {
	Paths  []string `json:"Paths" jsonschema:"description=Local image file paths, absolute or relative to the current working directory."`
	Detail string   `json:"Detail" jsonschema:"description=Image detail level: low, high, or auto. Defaults to auto."`
}

// View 读取一批图片路径：逐个校验（存在、体积、内容确实是受支持的图片格式），
// 返回可用的路径与逐路径的失败原因。单张失败不返回 error——模型需要看到"哪张
// 失败、为什么"，而不是把整次调用变成一条没有信息量的工具错误。
func View(ctx context.Context, req viewRequest) (map[string]string, error) {
	if len(req.Paths) == 0 {
		return nil, errors.New("`Paths` must not be empty")
	}
	if len(req.Paths) > maxImagesPerCall {
		return nil, fmt.Errorf("too many paths: %d (max %d per call)", len(req.Paths), maxImagesPerCall)
	}
	detail := normalizeDetail(req.Detail)

	loaded := []ViewImage{} // 恒为 JSON 数组（空为 []），回调可以直接反序列化
	var failed []string
	for _, raw := range req.Paths {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		format, err := checkImage(path)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", path, err))
			continue
		}
		loaded = append(loaded, ViewImage{Path: path, Format: format})
	}
	loadedJSON, err := json.Marshal(loaded)
	if err != nil {
		return nil, err
	}
	result := map[string]string{
		viewLoadedKey: string(loadedJSON),
		viewDetailKey: detail,
	}
	if len(failed) > 0 {
		result[viewFailedKey] = strings.Join(failed, "; ")
	}
	return result, nil
}

// viewFormats 把魔数探测出的 MIME 映射为 provider 认识的格式名（白名单与框架
// AddImageFilePath 一致）。jpg 统一成 jpeg：有的 provider 不认 image/jpg。
var viewFormats = map[string]string{
	"image/png":  "png",
	"image/jpeg": "jpeg",
	"image/webp": "webp",
	"image/gif":  "gif",
}

// checkImage 校验一个路径是不是可投递的图片：存在、不是目录、编码后体积在上限内、
// 内容确实是受支持的图片格式。只读文件头做魔数探测，全文由回调去读。
func checkImage(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", errors.New("path is a directory")
	}
	if base64.StdEncoding.EncodedLen(int(info.Size())) > maxImageBase64Bytes {
		return "", fmt.Errorf("image too large: %d bytes (max %d)", info.Size(), maxImageRawBytes)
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
	kind, _ := filetype.Match(head[:n]) // 识别不出时 kind 是 Unknown，不靠 err 区分
	mime := kind.MIME.Value
	if mime == "" {
		mime = "unrecognized content"
	}
	format, ok := viewFormats[mime]
	if !ok {
		return "", fmt.Errorf("unsupported image type %q (supported: png, jpeg, webp, gif)", mime)
	}
	return format, nil
}

// normalizeDetail 把 detail 收敛到 provider 接受的三档；缺省和未知值都落到 auto。
func normalizeDetail(detail string) string {
	switch strings.ToLower(strings.TrimSpace(detail)) {
	case "low":
		return "low"
	case "high":
		return "high"
	default:
		return "auto"
	}
}

// ParseViewResult 从 view 的工具结果里取出校验通过的图片与 detail。不是 view 的
// 结果、或没有可用图片时 ok=false，调用方不应投递。
func ParseViewResult(result any) ([]ViewImage, string, bool) {
	m, ok := result.(map[string]string)
	if !ok {
		return nil, "", false
	}
	var images []ViewImage
	if err := json.Unmarshal([]byte(m[viewLoadedKey]), &images); err != nil || len(images) == 0 {
		return nil, "", false
	}
	return images, m[viewDetailKey], true
}

// ViewUndelivered 是图片没能送进模型时替换上去的工具结果：Loaded 置空，Failed
// 说明原因——让模型知道它没有看到图，而不是基于不存在的视觉信息继续推理。
func ViewUndelivered(detail string, err error) map[string]string {
	return map[string]string{
		viewLoadedKey: "[]",
		viewDetailKey: detail,
		viewFailedKey: "images were not delivered to the model: " + err.Error(),
	}
}

// GetViewTools 返回 view 工具。只有开启 model.vision 时才注册给主 Agent。
func GetViewTools() []tool.Tool {
	return []tool.Tool{function.NewFunctionTool(
		View,
		function.WithName(ViewToolName),
		function.WithDescription(viewDescription),
	)}
}
