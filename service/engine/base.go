package engine

import (
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/models"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
)

func configBaseAgent(agentName string, m config.Model, opts []llmagent.Option) (*llmagent.LLMAgent, error) {
	mdl, err := models.New(m, models.Options{AllowImageContent: m.Vision})
	if err != nil {
		return nil, err
	}
	opts = append(opts, llmagent.WithModel(mdl))
	return llmagent.New(agentName, opts...), nil
}
