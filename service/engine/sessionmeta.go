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

// workspaceSessionService 为 session.Service 的轻量装饰器，在 CreateSession 时原子注入
// hyperbot:workspace 标签，避免依赖各个调用方手动补写。
type workspaceSessionService struct {
	session.Service
	workspace string
}

// wrapWorkspaceSessionService 用 workspaceSessionService 包装 base，并在外层精确保留 base 已实现的
// 可选扩展接口（TrackService / WindowService / StateInitializationService），避免类型断言失真或虚报未实现能力。
func wrapWorkspaceSessionService(base session.Service, workspace string) session.Service {
	if base == nil {
		return nil
	}
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		return base
	}
	w := &workspaceSessionService{
		Service:   base,
		workspace: ws,
	}
	ts, hasTrack := base.(session.TrackService)
	wsSvc, hasWindow := base.(session.WindowService)
	sis, hasStateInit := base.(session.StateInitializationService)
	switch {
	case hasTrack && hasWindow && hasStateInit:
		return struct {
			*workspaceSessionService
			session.TrackService
			session.WindowService
			session.StateInitializationService
		}{w, ts, wsSvc, sis}
	case hasTrack && hasWindow:
		return struct {
			*workspaceSessionService
			session.TrackService
			session.WindowService
		}{w, ts, wsSvc}
	case hasTrack && hasStateInit:
		return struct {
			*workspaceSessionService
			session.TrackService
			session.StateInitializationService
		}{w, ts, sis}
	case hasWindow && hasStateInit:
		return struct {
			*workspaceSessionService
			session.WindowService
			session.StateInitializationService
		}{w, wsSvc, sis}
	case hasTrack:
		return struct {
			*workspaceSessionService
			session.TrackService
		}{w, ts}
	case hasWindow:
		return struct {
			*workspaceSessionService
			session.WindowService
		}{w, wsSvc}
	case hasStateInit:
		return struct {
			*workspaceSessionService
			session.StateInitializationService
		}{w, sis}
	default:
		return w
	}
}

// CreateSession 复制调用方传入的 state（不修改原 map），在未显式指定 hyperbot:workspace 时注入当前工作区路径。
func (w *workspaceSessionService) CreateSession(ctx context.Context, key session.Key, state session.StateMap, options ...session.Option) (*session.Session, error) {
	merged := make(session.StateMap, len(state)+1)
	for k, v := range state {
		merged[k] = v
	}
	if cur, exists := merged[sessionStateWorkspace]; !exists || strings.TrimSpace(string(cur)) == "" {
		if strings.TrimSpace(w.workspace) != "" {
			merged[sessionStateWorkspace] = []byte(w.workspace)
		}
	}
	return w.Service.CreateSession(ctx, key, merged, options...)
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
