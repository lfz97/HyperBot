package engine

// view 工具的引擎侧实现。
//
// 模型调用 view 时，框架的 WithToolExecutionFilter 会把该调用推迟（不执行），
// 并在发出 assistant(tool_calls) 事件后结束本次 invocation。engine 从事件流里
// 收集这些被推迟的调用，读取图片，把 tool 结果和一条只含图片的 user 消息写进
// session，再用 WithUserMessageRewriter 发起续跑。这样无论模型并行发起多少个
// view，模型看到的顺序始终是 assistant(tool_calls) → tool → tool → user(images)。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"HyperBot/service/engine/tools/viewimage"

	"github.com/google/uuid"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// maxViewRounds 限制单轮对话里模型连续查看图片的次数，避免模型无限循环。
const maxViewRounds = 4

type pendingViewCall struct {
	CallID    string
	Arguments []byte
}

type viewArguments struct {
	Paths  []string `json:"paths"`
	Detail string   `json:"detail"`
}

type viewContinuation struct {
	calls    []pendingViewCall
	messages []model.Message
	marker   string
}

// mergeViewCall 收集一条被推迟的 view 调用，按 CallID 去重。
// 只接受最终的非流式分片，避免同一调用在增量事件里重复收集。
func mergeViewCall(calls []pendingViewCall, call model.ToolCall) []pendingViewCall {
	if call.Function.Name != viewimage.ToolName {
		return calls
	}
	for _, existing := range calls {
		if existing.CallID == call.ID {
			return calls
		}
	}
	return append(calls, pendingViewCall{
		CallID:    call.ID,
		Arguments: call.Function.Arguments,
	})
}

// newViewContinuation 把一批 view 调用展开成续跑消息：每个调用一条 tool 结果，
// 最后一条 user 消息携带全部图片。消息顺序必须保持 tool... tool user。
func (e *Engine) newViewContinuation(calls []pendingViewCall) *viewContinuation {
	imageMsg := model.NewUserMessage("")
	messages := make([]model.Message, 0, len(calls)+1)
	loaded := 0
	for _, call := range calls {
		content, n := e.loadViewCall(call, &imageMsg)
		loaded += n
		messages = append(messages, model.NewToolMessage(call.CallID, viewimage.ToolName, content))
	}
	imageMsg.Content = viewMarker(calls, loaded)
	messages = append(messages, imageMsg)
	log.Printf("[VIEW] calls=%d images=%d", len(calls), loaded)
	return &viewContinuation{
		calls:    append([]pendingViewCall(nil), calls...),
		messages: messages,
		marker:   imageMsg.Content,
	}
}

// loadViewCall 读取一次 view 调用里的所有图片，追加到 imageMsg，并返回
// 该调用的 tool 结果文本。tool 结果只含路径与状态，绝不包含图片数据。
func (e *Engine) loadViewCall(call pendingViewCall, imageMsg *model.Message) (string, int) {
	var args viewArguments
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return "view failed: invalid arguments: " + err.Error(), 0
	}
	if len(args.Paths) == 0 {
		return "view failed: paths is empty", 0
	}

	detail := normalizeViewDetail(args.Detail)
	var loadedPaths, failed []string
	for _, rawPath := range args.Paths {
		path := strings.TrimSpace(rawPath)
		if path == "" {
			continue
		}
		data, format, err := readViewImage(path)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", path, err))
			continue
		}
		imageMsg.AddImageData(data, detail, format)
		loadedPaths = append(loadedPaths, path)
	}

	if len(loadedPaths) == 0 {
		if len(failed) == 0 {
			return "view failed: no usable image paths", 0
		}
		return "view failed: " + strings.Join(failed, "; "), 0
	}
	result := fmt.Sprintf("view: loaded %d image(s): %s", len(loadedPaths), strings.Join(loadedPaths, ", "))
	if len(failed) > 0 {
		result += "; failed: " + strings.Join(failed, "; ")
	}
	return result, len(loadedPaths)
}

// readViewImage 读取图片并推断 API 需要的格式名；格式白名单与框架
// AddImageFilePath 保持一致。
func readViewImage(path string) ([]byte, string, error) {
	var format string
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		format = "png"
	case ".jpg":
		format = "jpg"
	case ".jpeg":
		format = "jpeg"
	case ".webp":
		format = "webp"
	case ".gif":
		format = "gif"
	default:
		return nil, "", fmt.Errorf("unsupported image format %q", filepath.Ext(path))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	return data, format, nil
}

func normalizeViewDetail(detail string) string {
	switch strings.ToLower(strings.TrimSpace(detail)) {
	case "low", "high":
		return strings.ToLower(strings.TrimSpace(detail))
	default:
		return "auto"
	}
}

// viewMarker 是续跑 user 消息的文本内容。它同时用于去重（重试时判断该消息
// 是否已经落盘），因此必须包含本次调用的 CallID，不能只写图片数量。
func viewMarker(calls []pendingViewCall, loaded int) string {
	ids := make([]string, 0, len(calls))
	for i, call := range calls {
		id := call.CallID
		if id == "" {
			id = fmt.Sprintf("#%d", i)
		}
		ids = append(ids, id)
	}
	return fmt.Sprintf("%s%d image(s) for tool call(s): %s", viewimage.MarkerPrefix, loaded, strings.Join(ids, ", "))
}

// recordViewContinuation 把引擎自己写入 session 的续跑消息同步到 TUI 记录。
// 图片消息只记录 marker 文本，ContentParts 里的 base64 永不进入 records。
func (e *Engine) recordViewContinuation(cont *viewContinuation) {
	if cont == nil {
		return
	}
	for _, message := range cont.messages {
		if message.Role == model.RoleTool {
			e.AppendRecordJSON(wireMsg(RecMessage, message))
		}
	}
	if cont.marker != "" {
		e.appendTyped(RecUser, cont.marker)
	}
}

// unpersistedViewMessages 返回续跑消息里尚未写入 session 的后缀。
// 重试时只重发后缀，避免已经落盘的 tool 结果重复出现。
// 读取 session 失败时按"全部已落盘"处理：宁可不重发，也不产生重复 tool 结果。
func (e *Engine) unpersistedViewMessages(ctx context.Context, messages []model.Message) []model.Message {
	if len(messages) == 0 {
		return nil
	}
	sess, err := e.currentSession(ctx)
	if err != nil || sess == nil {
		return nil
	}

	persistedTools := make(map[string]bool)
	persistedUsers := make(map[string]bool)
	for i := range sess.Events {
		ev := &sess.Events[i]
		if ev == nil || ev.Response == nil {
			continue
		}
		for _, choice := range ev.Response.Choices {
			message := choice.Message
			switch message.Role {
			case model.RoleTool:
				if message.ToolID != "" {
					persistedTools[message.ToolID] = true
				}
			case model.RoleUser:
				if message.Content != "" {
					persistedUsers[message.Content] = true
				}
			}
		}
	}

	for i, message := range messages {
		persisted := true
		switch message.Role {
		case model.RoleTool:
			persisted = message.ToolID != "" && persistedTools[message.ToolID]
		case model.RoleUser:
			persisted = message.Content != "" && persistedUsers[message.Content]
		}
		if !persisted {
			return append([]model.Message(nil), messages[i:]...)
		}
	}
	return nil
}

// closeViewCalls 在放弃续跑（轮次超限、取消失败等）时补齐 tool 结果，
// 避免 session 停在 assistant(tool_calls) 后面却没有 tool 结果，导致下一轮
// 模型请求因悬空调用而失败。
func (e *Engine) closeViewCalls(ctx context.Context, calls []pendingViewCall) {
	if len(calls) == 0 || e.SessionService_p == nil {
		return
	}
	sess, err := e.currentSession(ctx)
	if err != nil || sess == nil {
		log.Printf("[VIEW] close calls: read session failed: %v", err)
		return
	}
	if !hasPersistedViewCall(sess, calls) {
		// assistant(tool_calls) 没有落盘时补 tool 结果会制造孤儿消息。
		return
	}
	for _, call := range calls {
		if err := e.appendViewToolResult(ctx, sess, call.CallID, "view failed: image loading was interrupted"); err != nil {
			log.Printf("[VIEW] close call %s: append failed: %v", call.CallID, err)
			return
		}
	}
}

// closeViewContinuation 只补发续跑计划里尚未落盘的 tool 结果。
// 用于周期超限/重试耗尽/计划被新 view 调用替换时收尾。
func (e *Engine) closeViewContinuation(ctx context.Context, cont *viewContinuation) {
	if cont == nil || len(cont.calls) == 0 || e.SessionService_p == nil {
		return
	}
	sess, err := e.currentSession(ctx)
	if err != nil || sess == nil {
		return
	}
	if !hasPersistedViewCall(sess, cont.calls) {
		return
	}
	for _, message := range e.unpersistedViewMessages(ctx, cont.messages) {
		if message.Role != model.RoleTool {
			continue
		}
		if err := e.appendViewToolResult(ctx, sess, message.ToolID, "view failed: image loading was interrupted"); err != nil {
			log.Printf("[VIEW] close call %s: append failed: %v", message.ToolID, err)
			return
		}
	}
}

func (e *Engine) appendViewToolResult(ctx context.Context, sess *session.Session, toolID, content string) error {
	message := model.NewToolMessage(toolID, viewimage.ToolName, content)
	evt := event.NewResponseEvent(
		uuid.NewString(),
		e.Agentname,
		&model.Response{Choices: []model.Choice{{Index: 0, Message: message}}},
	)
	if err := e.SessionService_p.AppendEvent(ctx, sess, evt); err != nil {
		return err
	}
	e.AppendRecordJSON(wireMsg(RecMessage, message))
	return nil
}

func hasPersistedViewCall(sess *session.Session, calls []pendingViewCall) bool {
	wanted := make(map[string]bool, len(calls))
	for _, call := range calls {
		wanted[call.CallID] = true
	}
	for i := range sess.Events {
		ev := &sess.Events[i]
		if ev == nil || ev.Response == nil {
			continue
		}
		for _, choice := range ev.Response.Choices {
			for _, call := range choice.Message.ToolCalls {
				if call.Function.Name == viewimage.ToolName && wanted[call.ID] {
					return true
				}
			}
		}
	}
	return false
}

func (e *Engine) currentSession(ctx context.Context) (*session.Session, error) {
	if e.SessionService_p == nil || e.AgentRunner_p == nil {
		return nil, fmt.Errorf("session service or runner is not ready")
	}
	return e.SessionService_p.GetSession(ctx, session.Key{
		AppName:   e.Agentname,
		UserID:    e.config.snapshot().User.UserID,
		SessionID: (*(*e).AgentRunner_p).SessionId,
	})
}
