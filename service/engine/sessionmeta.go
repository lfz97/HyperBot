package engine

import (
	"context"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const (
	// sessionStateWorkspace 是会话元数据里的工作目录标签键，供 /resume 按项目过滤。
	// 命名空间前缀避开框架保留的 app: / user: / temp:，写入按 key 合并不影响 todo/goal/skill 状态。
	sessionStateWorkspace = "hyperbot:workspace"
	// sessionStateWorker 标识 taskrun 派生的后台 Worker 子会话，避免污染交互式 /resume 列表。
	sessionStateWorker = "hyperbot:worker"
)

func (r *runtimeState) setSessionStateKey(ctx context.Context, key session.Key, stateKey, val string) {
	if strings.TrimSpace(val) == "" || r.sessionService == nil ||
		strings.TrimSpace(key.AppName) == "" || strings.TrimSpace(key.UserID) == "" || strings.TrimSpace(key.SessionID) == "" {
		return
	}
	if err := r.sessionService.UpdateSessionState(ctx, key, session.StateMap{
		stateKey: []byte(val),
	}); err != nil {
		log.Warnf("update session state %s failed (app=%s session=%s): %v", stateKey, key.AppName, key.SessionID, err)
	}
}

func (r *runtimeState) tagInvocationState(ctx context.Context, inv *agent.Invocation, stateKey, val string) {
	if inv == nil || inv.Session == nil || strings.TrimSpace(val) == "" {
		return
	}
	if cur, ok := inv.Session.GetState(stateKey); ok && string(cur) == val {
		return
	}
	key := session.Key{
		AppName:   inv.Session.AppName,
		UserID:    inv.Session.UserID,
		SessionID: inv.Session.ID,
	}
	r.setSessionStateKey(ctx, key, stateKey, val)
	inv.Session.SetState(stateKey, []byte(val))
}

// tagSessionWorkspace 把当前 workspace 写进指定会话的元数据（整个会话生命周期只需一次）。
func (r *runtimeState) tagSessionWorkspace(ctx context.Context, key session.Key) {
	r.setSessionStateKey(ctx, key, sessionStateWorkspace, strings.TrimSpace(r.workspace))
}

// tagInvocationWorkspace 在主 agent 的 BeforeModel 给已落盘的会话打 workspace 标签。
// 放在此处而非会话创建期：runner 已懒创建会话，模型连接失败不会留下只有标签的幽灵会话。
func (r *runtimeState) tagInvocationWorkspace(ctx context.Context, inv *agent.Invocation) {
	r.tagInvocationState(ctx, inv, sessionStateWorkspace, strings.TrimSpace(r.workspace))
}

// tagInvocationWorker 在 Worker 的 BeforeModel 标记子会话身份，供 ListSessions 过滤。
func (r *runtimeState) tagInvocationWorker(ctx context.Context, inv *agent.Invocation) {
	r.tagInvocationState(ctx, inv, sessionStateWorker, "1")
}

// isWorkerSession 判断会话是否为 taskrun 后台 Worker 创建的子会话。
func isWorkerSession(s *session.Session) bool {
	if s == nil {
		return false
	}
	raw, ok := s.GetState(sessionStateWorker)
	return ok && strings.TrimSpace(string(raw)) == "1"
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
