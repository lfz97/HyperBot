package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// viewSteer 按 requestID 独立统计在途 turn 已投递的图片消息次数，支持多会话并发运行。
type viewSteer struct {
	mu        sync.Mutex
	delivered map[string]int
}

// take 扣减指定 requestID 的图片投递名额；limit <= 0 表示不限制。
func (v *viewSteer) take(requestID string, limit int) bool {
	if limit <= 0 {
		return true
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.delivered == nil {
		v.delivered = make(map[string]int)
	}
	if v.delivered[requestID] >= limit {
		return false
	}
	v.delivered[requestID]++
	return true
}

// refund 在投递失败时退回一次图片投递名额。
func (v *viewSteer) refund(requestID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if n := v.delivered[requestID]; n > 1 {
		v.delivered[requestID] = n - 1
	} else {
		delete(v.delivered, requestID)
	}
}

// clear 在 turn 结束时释放该 requestID 的投递计数条目。
func (v *viewSteer) clear(requestID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.delivered, requestID)
}

// viewImageLimit 返回当前配置的图片上限；未配置 config 时回退默认值。
func (r *runtimeState) viewImageLimit() int {
	if cfg := r.config.Load(); cfg != nil {
		return cfg.Model.MaxViewImagesLimit()
	}
	return config.DefaultMaxViewImages
}

// trimViewImages 把请求视图中的图片裁剪到最多 limit 张：保留最新的，丢弃最旧的图片 part
// 并替换为文本占位，保证整个 request（含历史消息）不会超过 provider 的图片上限。
// limit <= 0 表示不限制。返回被丢弃的图片数。
func trimViewImages(messages []model.Message, limit int) int {
	if limit <= 0 {
		return 0
	}
	total := 0
	for i := range messages {
		for _, p := range messages[i].ContentParts {
			if p.Type == model.ContentTypeImage && p.Image != nil {
				total++
			}
		}
	}
	if total <= limit {
		return 0
	}

	drop := total - limit
	dropped := 0
	for i := range messages {
		parts := messages[i].ContentParts
		if len(parts) == 0 {
			continue
		}
		kept := make([]model.ContentPart, 0, len(parts))
		removed := 0
		for _, p := range parts {
			if drop > 0 && p.Type == model.ContentTypeImage && p.Image != nil {
				drop--
				removed++
				continue
			}
			kept = append(kept, p)
		}
		if removed > 0 {
			notice := fmt.Sprintf("[%d earlier image(s) omitted: request image budget max_view_images=%d]", removed, limit)
			kept = append(kept, model.ContentPart{Type: model.ContentTypeText, Text: &notice})
			messages[i].ContentParts = kept
			dropped += removed
		}
	}
	return dropped
}

// enqueueViewImage 将携带图片的 user 消息排入当前活跃 run 的 steer 队列。
// requestID 来自回调 ctx 中的 invocation，不依赖 turnManager 反向持有。
func (r *runtimeState) enqueueViewImage(ctx context.Context, message model.Message) error {
	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil || inv.RunOptions.RequestID == "" {
		return errors.New("no active run to steer")
	}
	requestID := inv.RunOptions.RequestID
	if r.agentRunner == nil {
		return errors.New("runner is not ready")
	}
	limit := r.viewImageLimit()
	if !r.viewSteer.take(requestID, limit) {
		return fmt.Errorf("too many image deliveries in this turn (max %d)", limit)
	}
	if err := runner.EnqueueUserMessage(
		r.agentRunner,
		requestID,
		message,
	); err != nil {
		r.viewSteer.refund(requestID)
		return err
	}
	return nil
}

// ViewMarkerPrefix 标识引擎通过 steer 队列插入的旧版图片用户消息前缀（保留以兼容历史记录）。
const ViewMarkerPrefix = "[view] attached "

func IsViewMarker(content string) bool {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, ViewMarkerPrefix) {
		return true
	}
	kind, _, after, ok := peelLeadingEvent(trimmed)
	return ok && kind == EventKindView && strings.TrimSpace(after) == ""
}

// viewSteerAfterTool 构造将 view_image 压缩图通过 steer 队列注入当前 run 的 AfterTool 回调。
func viewSteerAfterTool(enqueue func(context.Context, model.Message) error) tool.AfterToolCallbackStructured {
	return func(ctx context.Context, args *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
		if args == nil || args.ToolName != functions.ViewImageToolName {
			return nil, nil
		}
		img, ok := functions.ParseViewImageResult(args.Result)
		if !ok {
			return nil, nil
		}
		data, err := os.ReadFile(img.File)
		os.Remove(img.File) // 临时压缩文件读完即删，原图不删
		if err != nil {
			return &tool.AfterToolResult{CustomResult: functions.ViewImageUndelivered(err)}, nil
		}
		msg := model.NewUserMessage(FormatSystemEvent(EventKindView, "attached 1 image"))
		msg.AddImageData(data, "auto", img.Format)
		if err := enqueue(ctx, msg); err != nil {
			return &tool.AfterToolResult{CustomResult: functions.ViewImageUndelivered(err)}, nil
		}
		return nil, nil
	}
}
