// Package viewimage 给多模态模型提供按路径读取本地图片的 view 工具。
//
// 图片不能随 tool 消息返回：Chat Completions 的 tool 结果只能是字符串，图片
// ContentParts 会被适配器直接丢弃（只剩一个空回执）。因此工具只把图片放在
// **不参与序列化**的字段里，由 engine 注册的 AfterTool 回调拆出来，组装成一条
// role=user 消息，经 runner.EnqueueUserMessage 排进当前同一个 run；框架在本轮
// 全部 tool 结果落盘之后、下一次模型请求之前插入它。对话结构因此固定为
// assistant(tool_calls) → tool(...) → user(images)，不会拆开 tool_call 与
// tool_response。
package viewimage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
	"trpc.group/trpc-go/trpc-agent-go/tool/resultformat"
)

const (
	// ToolName 是模型可见的工具名。
	ToolName = "view"

	// MarkerPrefix 标识引擎插入的图片 user 消息。把它当用户输入做查询的消费方
	// （记忆召回的 [USER] 路）必须跳过这类消息，否则会用 "[view] attached ..."
	// 这样的标记文本去检索。
	MarkerPrefix = "[view] attached "

	// maxImagesPerCall 限制单次调用的图片数量，避免一次请求把上下文撑爆。
	maxImagesPerCall = 8
	// maxImageBytes 限制单张图片大小：适配器会把原始字节转成 base64，放大后
	// 更容易触发 provider 的体积上限。
	maxImageBytes = 16 << 20
)

const description = `Load local image files so you can see their contents.
Pass every image you need in one call; they are delivered to you together in a follow-up user message after this tool result.
Supported formats: png, jpg, jpeg, webp, non-animated gif.
Use this only for images. For text or code files use ReadFile instead.`

// request 是 view 的入参；字段说明直接成为给模型看的 schema。
type request struct {
	Paths  []string `json:"paths" jsonschema:"description=Local image file paths, absolute or relative to the current working directory."`
	Detail string   `json:"detail" jsonschema:"description=Image detail level: low, high, or auto. Defaults to auto."`
}

// image 是一次调用读到的图片。unexported：既不会被 JSON 序列化进工具结果，
// 也不会被 formatter 之外的地方看到。
type image struct {
	data   []byte
	format string
	detail string
}

// Result 是 view 的结构化返回值。Text 是工具结果正文（经 ResultFormatter 原样
// 输出，不带 JSON 引号）；images 只供 AfterTool 回调取出，从不进入 JSON。
type Result struct {
	Text   string
	images []image
}

// New 构造 view 工具。只有开启 model.vision 时才注册给主 Agent。
func New() tool.Tool {
	return &viewTool{Tool: function.NewFunctionTool(
		View,
		function.WithName(ToolName),
		function.WithDescription(description),
	)}
}

// viewTool 为模型可见结果注册 formatter：正文按纯文本输出。框架的默认转换会
// 把返回值 JSON 序列化（字符串会带引号与转义），formatter 让它保持可读。
type viewTool struct {
	tool.Tool
}

// ResultFormatter 实现框架按鸭子类型发现的 formatter 接口。
func (viewTool) ResultFormatter() resultformat.Formatter {
	return resultformat.FormatterFunc[Result](
		func(_ context.Context, out Result) (string, error) {
			return out.Text, nil
		},
	)
}

// View 读取一批图片，返回一段文本摘要与按入参顺序排列的图片。
// 单张图片失败不返回 error——模型需要看到"哪张失败、为什么"，而不是把整次调用
// 变成一条没有信息量的工具错误。
func View(_ context.Context, req request) (Result, error) {
	if len(req.Paths) == 0 {
		return Result{}, errors.New("`paths` must not be empty")
	}
	if len(req.Paths) > maxImagesPerCall {
		return Result{}, fmt.Errorf("too many paths: %d (max %d per call)", len(req.Paths), maxImagesPerCall)
	}
	detail := normalizeDetail(req.Detail)

	var loaded, failed []string
	images := make([]image, 0, len(req.Paths))
	for _, raw := range req.Paths {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		data, format, err := readImage(path)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", path, err))
			continue
		}
		loaded = append(loaded, path)
		images = append(images, image{data: data, format: format, detail: detail})
	}
	return Result{Text: viewText(loaded, failed), images: images}, nil
}

// viewText 生成工具结果正文：成功路径列出已加载图片，全部失败时说明原因。
func viewText(loaded, failed []string) string {
	if len(loaded) == 0 {
		if len(failed) == 0 {
			return "view failed: no usable image paths"
		}
		return "view failed: " + strings.Join(failed, "; ")
	}
	text := fmt.Sprintf("view: loaded %d image(s): %s", len(loaded), strings.Join(loaded, ", "))
	if len(failed) > 0 {
		text += "; failed: " + strings.Join(failed, "; ")
	}
	return text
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

// formats 是扩展名到 provider 认识的多媒体格式名的映射。jpg 统一成 jpeg：
// 有的 provider 不认 image/jpg。
var formats = map[string]string{
	".png":  "png",
	".jpg":  "jpeg",
	".jpeg": "jpeg",
	".webp": "webp",
	".gif":  "gif",
}

// readImage 读取一张图片并返回原始字节与格式名；格式白名单与框架的
// AddImageFilePath 保持一致。
func readImage(path string) ([]byte, string, error) {
	format, ok := formats[strings.ToLower(filepath.Ext(path))]
	if !ok {
		return nil, "", fmt.Errorf("unsupported image format %q", filepath.Ext(path))
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", err
	}
	if info.IsDir() {
		return nil, "", errors.New("path is a directory")
	}
	if info.Size() > maxImageBytes {
		return nil, "", fmt.Errorf("image too large: %d bytes (max %d)", info.Size(), maxImageBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	return data, format, nil
}

// SteerMessage 把一次成功调用的图片组装成一条排队 user 消息：正文是本包定义的
// 标记文本（非空，保证事件可持久化），ContentParts 按读取顺序排列。没有图片时
// ok=false，调用方不应投递。
func (r Result) SteerMessage() (model.Message, bool) {
	if len(r.images) == 0 {
		return model.Message{}, false
	}
	msg := model.NewUserMessage(fmt.Sprintf("%s%d image(s)", MarkerPrefix, len(r.images)))
	for _, img := range r.images {
		msg.AddImageData(img.data, img.detail, img.format)
	}
	return msg, true
}

// IsViewMarker 判断一条 user 消息是否为本包生成的图片标记。
func IsViewMarker(content string) bool {
	return strings.HasPrefix(strings.TrimSpace(content), MarkerPrefix)
}

// AfterToolCallback 构造 view 专用的 AfterTool 回调：把图片排进当前 run 的
// steer 队列。投递失败时替换工具结果，明确告诉模型图片没送到——否则模型会
// 以为已经看过图，继续基于不存在的视觉信息推理。
// enqueue 由 engine 注入（需要 runner 与当前 requestID），保持本包可独立测试。
func AfterToolCallback(enqueue func(model.Message) error) tool.AfterToolCallbackStructured {
	return func(_ context.Context, args *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
		if args == nil || args.ToolName != ToolName {
			return nil, nil
		}
		result, ok := args.Result.(Result)
		if !ok {
			return nil, nil
		}
		msg, ok := result.SteerMessage()
		if !ok {
			return nil, nil
		}
		if err := enqueue(msg); err != nil {
			return &tool.AfterToolResult{
				CustomResult: Result{
					Text: "view failed: could not deliver image content to the model: " + err.Error(),
				},
			}, nil
		}
		// 成功不替换结果：正文仍由 formatter 输出，图片字节留在 Result 里。
		return nil, nil
	}
}
