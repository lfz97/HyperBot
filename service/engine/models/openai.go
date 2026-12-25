package models

import (
	"HyperBot/service/engine/config"
	"strings"
	"time"

	openaiopt "github.com/openai/openai-go/option"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// OpenAI 构造 OpenAI 协议模型实例；调用方独有开关通过 extra 传入，避免与摘要器耦合。
func OpenAI(modelCfg config.Model, extra ...openai.Option) *openai.Model {
	clientOpts := []openaiopt.RequestOption{
		openaiopt.WithRequestTimeout(time.Duration(modelCfg.HTTPTimeout) * time.Second),
	}
	opts := []openai.Option{
		openai.WithBaseURL(modelCfg.BaseURL),
		// 禁用 system 前置重排，避免动态状态栏破坏前缀缓存
		openai.WithOptimizeForCache(false),
		openai.WithContextWindow(modelCfg.ContextWindow),
	}

	if hdr := strings.TrimSpace(modelCfg.AuthHeader); hdr != "" {
		hdrName, hdrVal := formatAuthHeader(hdr, modelCfg.APIKey)
		// 删除环境变量 OPENAI_API_KEY 可能注入的默认 Authorization 头
		clientOpts = append(clientOpts,
			openaiopt.WithHeaderDel("Authorization"),
			openaiopt.WithHeader(hdrName, hdrVal),
		)
	} else {
		opts = append(opts, openai.WithAPIKey(modelCfg.APIKey))
	}
	opts = append(opts, openai.WithOpenAIOptions(clientOpts...))

	if strings.Contains(modelCfg.Model, "deepseek") {
		opts = append(opts,
			openai.WithVariant(openai.VariantDeepSeek),
			// DeepSeek 要求 reasoning 字段存在，空值时必须回填否则 API 报错
			openai.WithReasoningContentBackfill(true),
		)
	}

	opts = append(opts, extra...)
	return openai.New(modelCfg.Model, opts...)
}
