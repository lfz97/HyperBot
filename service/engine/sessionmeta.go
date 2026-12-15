package engine

import (
	"context"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// sessionStateWorkspace 是会话元数据里的工作目录标签键，供 /resume 按项目过滤。
// 命名空间前缀避开框架保留的 app: / user: / temp:，写入按 key 合并不影响 todo/goal/skill 状态。
const sessionStateWorkspace = "hyperbot:workspace"

// tagSessionWorkspace 把当前 workspace 写进指定会话的元数据（整个会话生命周期只需一次）。
func (r *runtimeState) tagSessionWorkspace(ctx context.Context, key session.Key) {
	ws := strings.TrimSpace(r.workspace)
	if ws == "" || r.sessionService == nil {
		return
	}
	err := r.sessionService.UpdateSessionState(ctx, key, session.StateMap{
		sessionStateWorkspace: []byte(ws),
	})
	if err != nil {
		log.Warnf("tag session workspace failed (app=%s session=%s): %v", key.AppName, key.SessionID, err)
	}
}

// tagInvocationWorkspace 在 BeforeModel 给已落盘的会话打 workspace 标签。
// 放在此处而非会话创建期：runner 已懒创建会话，模型连接失败不会留下只有标签的幽灵会话。
func (r *runtimeState) tagInvocationWorkspace(ctx context.Context, inv *agent.Invocation) {
	if inv == nil || inv.Session == nil {
		return
	}
	ws := strings.TrimSpace(r.workspace)
	if ws == "" {
		return
	}
	if cur, ok := inv.Session.GetState(sessionStateWorkspace); ok && string(cur) == ws {
		return
	}
	key := session.Key{
		AppName:   inv.Session.AppName,
		UserID:    inv.Session.UserID,
		SessionID: inv.Session.ID,
	}
	r.tagSessionWorkspace(ctx, key)
	inv.Session.SetState(sessionStateWorkspace, []byte(ws))
}

// sessionWorkspace 读取会话元数据里的工作目录标签，缺失返回空串。
func sessionWorkspace(s *session.Session) string {
	if s == nil {
		return ""
	}
	raw, ok := s.GetState(sessionStateWorkspace)
	if !ok {
		return ""
	}
	return strings.TrimSpace(string(raw))
}
