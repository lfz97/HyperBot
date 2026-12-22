package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	_ "image/gif" // 注册解码器供 image.DecodeConfig 读尺寸
	_ "image/jpeg"
	_ "image/png"

	_ "golang.org/x/image/webp"

	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	// 预留摘要生成所需的输出 token 空间
	clampSummaryReserveTokens = 10000
	// 为跨模型 tokenizer 误差及消息结构开销预留缓冲
	clampBufferTokens = 2000
	// 钳制下限，低于该值交由 provider 截断与后续压缩处理
	clampMinViableTokens = 1024
)

// TokenClampConfig 动态 max_tokens 钳制参数；传 nil 表示不启用钳制。
type TokenClampConfig struct {
	Counter       model.TokenCounter
	ContextWindow int
	CfgMaxTokens  int
}

// clampMaxTokens 按窗口剩余空间动态钳制 req.MaxTokens，计次失败时跳过。
func clampMaxTokens(ctx context.Context, req *model.Request, cfg *TokenClampConfig) {
	if cfg == nil || cfg.Counter == nil || cfg.ContextWindow <= 0 {
		return
	}
	inputTokens := 0
	if len(req.Messages) > 0 {
		n, err := cfg.Counter.CountTokensRange(ctx, req.Messages, 0, len(req.Messages))
		if err != nil {
			log.WarnfContext(ctx, "[MAXTOKENS] message token count failed, skip clamp: %v", err)
			return
		}
		inputTokens = n
	}
	inputTokens += countImageTokens(req.Messages)
	inputTokens += countToolSchemaTokens(ctx, cfg.Counter, req.Tools)

	ceiling := cfg.ContextWindow - inputTokens - clampSummaryReserveTokens - clampBufferTokens
	if ceiling < clampMinViableTokens {
		log.WarnfContext(ctx, "[MAXTOKENS] input %d near window %d, clamp to floor %d",
			inputTokens, cfg.ContextWindow, clampMinViableTokens)
		ceiling = clampMinViableTokens
	} else if cfg.CfgMaxTokens > 0 && ceiling > cfg.CfgMaxTokens {
		ceiling = cfg.CfgMaxTokens
	}
	// 分配新指针赋值，避免修改与全局配置共享的 *int
	mt := ceiling
	req.MaxTokens = &mt
}

// countImageTokens 估算消息列表内图片的 token 占用（tiktoken 不统计图片）。
func countImageTokens(messages []model.Message) int {
	total := 0
	for _, m := range messages {
		for _, p := range m.ContentParts {
			if p.Type == model.ContentTypeImage && p.Image != nil && len(p.Image.Data) > 0 {
				total += estimateImageTokens(p.Image.Data)
			}
		}
	}
	return total
}

// estimateImageTokens 按宽高像素保守估算单张图片的 token 数，解码失败取默认值。
func estimateImageTokens(data []byte) int {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 2000
	}
	t := cfg.Width * cfg.Height / 750
	if t < 85 {
		t = 85
	}
	return t
}

// countToolSchemaTokens 估算工具声明 schema 的 token 占用，单条失败则跳过。
func countToolSchemaTokens(ctx context.Context, counter model.TokenCounter, tools map[string]tool.Tool) int {
	total := 0
	for _, t := range tools {
		if t == nil {
			continue
		}
		decl := t.Declaration()
		if decl == nil {
			continue
		}
		b, err := json.Marshal(decl)
		if err != nil {
			continue
		}
		n, err := counter.CountTokens(ctx, model.Message{Content: string(b)})
		if err != nil {
			continue
		}
		total += n + 4 // 计入工具名及结构分隔固定开销
	}
	return total
}
