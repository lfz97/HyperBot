package engine

// callbacks.go 一个 agent 的全部框架回调注册点（model 与 tool 两组）。
//
// WithModelCallbacks 与 WithToolCallbacks 都是整体覆盖语义：同一个 agent 上分散
// 注册会互相顶掉，所以两类回调必须在这里一次装齐；装配点（members.go）
// 只负责把返回的 Option 追加进 opts，不自己拼回调。

import (
	"context"
	"os"
	"strings"

	"HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/tiktoken"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func (e *Engine) newTokenClamp() *TokenClampConfig {
	cfg := e.config.snapshot()
	if cfg == nil {
		return nil
	}
	modelConfig := cfg.Model
	counter, _ := tiktoken.New(modelConfig.Model)
	return &TokenClampConfig{
		Counter:       counter,
		ContextWindow: modelConfig.ContextWindow,
		CfgMaxTokens:  modelConfig.MaxTokens,
	}
}

// mainCallbacks 装配主 agent 的全部回调：状态栏 + max_tokens 钳制（BeforeModel），
// 以及开启 model.vision 时注册 view 的图片投递（AfterTool）。
func (e *Engine) mainCallbacks() []llmagent.Option {
	clamp := e.newTokenClamp()
	opts := []llmagent.Option{
		llmagent.WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
			func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				var status string
				injectBaseStatus(ctx, &status)
				injectTodoStatus(ctx, &status)
				injectMemoryStatus(ctx, args.Request.Messages, &status)
				e.AppendFlightStatus(ctx, &status)
				injectGoalStatus(ctx, &status)

				args.Request.Messages = append(args.Request.Messages, model.NewSystemMessage(status))
				clampMaxTokens(ctx, args.Request, clamp)
				return nil, nil
			},
		)),
	}
	if cfg := e.config.snapshot(); cfg != nil && cfg.Model.Vision {
		opts = append(opts, llmagent.WithToolCallbacks(
			tool.NewCallbacks().RegisterAfterTool(viewSteerAfterTool(e.enqueueViewImage)),
		))
	}
	return opts
}

// workerCallbacks 装配 Worker 的全部回调：只注入基础状态栏（时间/工作目录/内存）+
// max_tokens 钳制。Worker 是无记忆的一次性执行者：不读主对话的 todo 清单、不做
// 记忆检索、不关心在途的兄弟任务；它也没有 view，图片消息对它没有归宿。
func (e *Engine) workerCallbacks() []llmagent.Option {
	clamp := e.newTokenClamp()
	return []llmagent.Option{
		llmagent.WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
			func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				var status string
				injectBaseStatus(ctx, &status)

				args.Request.Messages = append(args.Request.Messages, model.NewSystemMessage(status))
				clampMaxTokens(ctx, args.Request, clamp)
				return nil, nil
			},
		)),
	}
}

// ViewMarkerPrefix 标识引擎经 steer 队列插入的图片 user 消息。把它当用户输入消费的
// 地方（记忆召回的查询、UI 的消息记录）必须跳过这类消息，否则会拿
// "[view] attached ..." 这样的标记文本去用。
const ViewMarkerPrefix = "[view] attached "

// IsViewMarker 判断一条 user 消息是否为引擎插入的图片标记消息。
func IsViewMarker(content string) bool {
	return strings.HasPrefix(strings.TrimSpace(content), ViewMarkerPrefix)
}

// viewSteerAfterTool 构造 view 的 AfterTool 回调：读出工具校验通过的图片，包成一条
// role=user 消息（正文是标记文本，保证事件可持久化），经 enqueue 排进当前 run。
// 投递失败时替换工具结果并明说图片没送到——否则模型会以为已经看过图，继续基于
// 不存在的视觉信息推理。enqueue 由 engine 注入（需要 runner 与当前 requestID）。
func viewSteerAfterTool(enqueue func(model.Message) error) tool.AfterToolCallbackStructured {
	return func(_ context.Context, args *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
		if args == nil || args.ToolName != functionTools.ViewImageToolName {
			return nil, nil
		}
		img, ok := functionTools.ParseViewImageResult(args.Result)
		if !ok {
			return nil, nil
		}
		data, err := os.ReadFile(img.File)
		os.Remove(img.File) // 压缩版临时文件，读完即删（原文件不动）
		if err != nil {
			return &tool.AfterToolResult{CustomResult: functionTools.ViewImageUndelivered(err)}, nil
		}
		msg := model.NewUserMessage(ViewMarkerPrefix + "1 image")
		msg.AddImageData(data, "auto", img.Format)
		if err := enqueue(msg); err != nil {
			return &tool.AfterToolResult{CustomResult: functionTools.ViewImageUndelivered(err)}, nil
		}
		// 成功不替换结果：工具结果原样保留。
		return nil, nil
	}
}
