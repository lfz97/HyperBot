package engine

import (
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/models"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
)

func configBaseAgent(agentName string, m config.Model, opts []llmagent.Option) *llmagent.LLMAgent {

	if m.APIType == "openai" {
		// 覆盖 DeepSeek 变体默认纯文本模式，仅在启用多模态时向主模型传递图片内容
		var extra []openai.Option
		if m.Vision {
			extra = append(extra, openai.WithTextOnlyMessageContent(false))
		}
		OpenaiModel_p := models.Openai(m, extra...)
		opts = append(opts, llmagent.WithModel(OpenaiModel_p))
	} else if m.APIType == "anthropic" {
		AnthropicModel_p := models.Anthropic(m)
		opts = append(opts, llmagent.WithModel(AnthropicModel_p))
	}

	agent_p := llmagent.New(agentName,
		opts...,
	)
	return agent_p

}
