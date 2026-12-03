package agent

import (
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/models"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
)

func ConfigBaseAgent(agentName string, m config.Model, opts []llmagent.Option) *llmagent.LLMAgent {

	if m.APIType == "openai" {
		// view 的图片要经 user 消息送给模型。模型名含 deepseek 时框架走 DeepSeek
		// 变体，该变体默认按纯文本发送 user 消息（图片块会被换成一句 Omitted 提示），
		// 多模态开启时必须覆盖回默认行为。只给 agent 主模型开：摘要请求保持纯文本，
		// 长会话里的历史图片不会把压缩请求撑大。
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
