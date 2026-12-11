package engine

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

func (r *runtimeState) newTokenClamp() *TokenClampConfig {
	cfg := r.config.snapshot()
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

// mainCallbacks 构建主 agent 的全量框架回调（WithModelCallbacks/WithToolCallbacks 为整体覆盖语义）。
func (r *runtimeState) mainCallbacks() []llmagent.Option {
	opts := []llmagent.Option{
		llmagent.WithModelCallbacks(r.mainModelCallbacks()),
	}
	if cfg := r.config.snapshot(); cfg != nil && cfg.Model.Vision {
		opts = append(opts, llmagent.WithToolCallbacks(
			tool.NewCallbacks().RegisterAfterTool(viewSteerAfterTool(r.enqueueViewImage)),
		))
	}
	return opts
}

// mainModelCallbacks 构建主 agent 的模型回调。max_tokens 钳制参数是本次装配时的
// 配置快照，直接由闭包捕获：不放进 runtimeState 字段，避免 refresh 覆盖快照时与
// 上一代 agent 的在途 BeforeModel 回调并发读写同一份状态。
func (r *runtimeState) mainModelCallbacks() *model.Callbacks {
	clamp := r.newTokenClamp()
	return model.NewCallbacks().RegisterBeforeModel(
		func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			// 若上一轮终态回复被 AfterModelGuard 拦截，先在此阻塞到至少一个 Worker 结束再重建状态栏
			if err := r.beforeTaskRunWait(ctx); err != nil {
				return nil, err
			}

			var status string
			injectBaseStatus(ctx, &status)
			injectTodoStatus(ctx, &status)
			injectMemoryStatus(ctx, args.Request.Messages, &status)
			r.AppendFlightStatus(ctx, &status)
			injectGoalStatus(ctx, &status)

			// 追加到消息末尾以维持前缀缓存，依赖禁用 system 前置重排
			args.Request.Messages = append(args.Request.Messages, model.NewSystemMessage(status))
			// 唤醒引导放在状态栏之后，保证前文的 injectMemoryStatus 仍基于真实用户输入检索
			r.appendTaskRunNudge(ctx, args.Request)
			trimViewImages(args.Request.Messages, r.viewImageLimit())
			clampMaxTokens(ctx, args.Request, clamp)
			return nil, nil
		},
	// 在仍有在途 Worker 时拦截模型早产终态并保活循环，交由下一轮 BeforeModel 阻塞等待结果
	).RegisterAfterModel(
		func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
			return r.afterTaskRunGuard(ctx, args)
		},
	)
}

// workerCallbacks 构建 Worker 的全量框架回调，仅注入基础状态栏与 max_tokens 钳制。
func (r *runtimeState) workerCallbacks() []llmagent.Option {
	clamp := r.newTokenClamp()
	return []llmagent.Option{
		llmagent.WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
			func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				var status string
				injectBaseStatus(ctx, &status)

				args.Request.Messages = append(args.Request.Messages, model.NewSystemMessage(status))
				trimViewImages(args.Request.Messages, r.viewImageLimit())
				clampMaxTokens(ctx, args.Request, clamp)
				return nil, nil
			},
		)),
	}
}

// ViewMarkerPrefix 标识引擎通过 steer 队列插入的图片用户消息前缀。
const ViewMarkerPrefix = "[view] attached "

func IsViewMarker(content string) bool {
	return strings.HasPrefix(strings.TrimSpace(content), ViewMarkerPrefix)
}

// viewSteerAfterTool 构造将 view_image 压缩图通过 steer 队列注入当前 run 的 AfterTool 回调。
func viewSteerAfterTool(enqueue func(context.Context, model.Message) error) tool.AfterToolCallbackStructured {
	return func(ctx context.Context, args *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
		if args == nil || args.ToolName != functionTools.ViewImageToolName {
			return nil, nil
		}
		img, ok := functionTools.ParseViewImageResult(args.Result)
		if !ok {
			return nil, nil
		}
		data, err := os.ReadFile(img.File)
		os.Remove(img.File) // 临时压缩文件读完即删，原图不删
		if err != nil {
			return &tool.AfterToolResult{CustomResult: functionTools.ViewImageUndelivered(err)}, nil
		}
		msg := model.NewUserMessage(ViewMarkerPrefix + "1 image")
		msg.AddImageData(data, "auto", img.Format)
		if err := enqueue(ctx, msg); err != nil {
			return &tool.AfterToolResult{CustomResult: functionTools.ViewImageUndelivered(err)}, nil
		}
		return nil, nil
	}
}
