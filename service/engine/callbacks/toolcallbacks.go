package callbacks

// Package callbacks 装配 llmagent 的模型回调：每次 BeforeModel 在请求尾部注入状态栏
// （[STATUS]/[TODO]/[MEMORY]/[GOAL]/[IN-FLIGHT]），并做动态 max_tokens 钳制。
// 主 agent 与 Worker 各自选用不同组合，装配入口在 engine/members.go。

import (
	"HyperBot/service/engine/tools/functiontools"
	"context"
	"os"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func SetToolResultMessagesCallback() llmagent.Option {
	toolCallbacks := tool.NewCallbacks().RegisterToolResultMessages(
		func(ctx context.Context, in *tool.ToolResultMessagesInput) (any, error) {
			if in.ToolName != functionTools.ViewImageToolName {
				return nil, nil
			}
			if result, ok := in.Result.(map[string]string); ok {
				path := result["path"]
				imagetype := result["type"]
				imagedata, err := os.ReadFile(path)
				if err != nil {
					return nil, nil
				}

				return []model.Message{
					{
						Role:   model.RoleTool,
						ToolID: in.ToolCallID,
						ContentParts: []model.ContentPart{
							model.ContentPart{
								Type: model.ContentTypeText,
								Text: stringPtr(path),
							},
							model.ContentPart{
								Type: model.ContentTypeImage,
								Image: &model.Image{
									Data:   imagedata,
									Format: imagetype,
								},
							},
						},
					},
				}, nil
			}
			return nil, nil
		},
	)
	return llmagent.WithToolCallbacks(toolCallbacks)
}

func stringPtr(s string) *string {
	return &s
}
