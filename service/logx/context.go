package logx

import (
	"context"
	"strings"
)

type agentIDContextKey struct{}

// WithAgentID 将稳定的 agentID 绑定到 ctx，供框架与引擎上下文日志自动分流至 logs/agents/<agent-id>.log。
func WithAgentID(ctx context.Context, agentID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return ctx
	}
	return context.WithValue(ctx, agentIDContextKey{}, agentID)
}

// AgentIDFromContext 读取绑定在 ctx 中的 agentID；缺失时返回空串。
func AgentIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(agentIDContextKey{}).(string)
	return strings.TrimSpace(v)
}

// SanitizeAgentLogName 将 agentID 规范化为安全的单段日志文件名（防路径穿越与非法字符）。
func SanitizeAgentLogName(agentID string) string {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return "unknown"
	}
	var b strings.Builder
	b.Grow(len(agentID))
	for _, r := range agentID {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 64 {
			break
		}
	}
	name := strings.TrimLeft(b.String(), ".-")
	if name == "" || name == "." || name == ".." {
		return "unknown"
	}
	return name
}
