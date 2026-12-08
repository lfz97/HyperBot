package models

import (
	"HyperBot/service/engine/config"
	"strings"
	"time"

	openaiopt "github.com/openai/openai-go/option"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// Openai 构造 OpenAI 协议模型实例；调用方独有开关通过 extra 传入，避免与摘要器耦合。
func Openai(config config.Model, extra ...openai.Option) *openai.Model {
	opts := []openai.Option{
		openai.WithBaseURL(config.BaseURL),
		openai.WithAPIKey(config.APIKey),
		// 禁用 system 前置重排，避免动态状态栏破坏前缀缓存
		openai.WithOptimizeForCache(false),
		openai.WithOpenAIOptions(openaiopt.WithRequestTimeout(time.Duration(config.HttpTimeout) * time.Second)),
		openai.WithContextWindow(config.ContextWindow),
	}

	if strings.Contains(config.Model, "deepseek") {
		opts = append(opts,
			openai.WithVariant(openai.VariantDeepSeek),
			// DeepSeek 要求 reasoning 字段存在，空值时必须回填否则 API 报错
			openai.WithReasoningContentBackfill(true),
		)
	}

	opts = append(opts, extra...)
	modelInstance := openai.New(
		config.Model,
		opts...,
	)
	return modelInstance
}
