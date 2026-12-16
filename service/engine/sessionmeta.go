package engine

import (
	"context"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	sqlitesession "trpc.group/trpc-go/trpc-agent-go/session/sqlite"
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

// withWorkspaceState 复制调用方传入的 state（不修改原 map），在未显式指定 hyperbot:workspace 时注入当前工作区路径。
func withWorkspaceState(state session.StateMap, workspace string) session.StateMap {
	merged := make(session.StateMap, len(state)+1)
	for k, v := range state {
		merged[k] = v
	}
	ws := strings.TrimSpace(workspace)
	if ws != "" {
		if cur, exists := merged[sessionStateWorkspace]; !exists || strings.TrimSpace(string(cur)) == "" {
			merged[sessionStateWorkspace] = []byte(ws)
		}
	}
	return merged
}

// workspaceSQLiteSessionService 通过直接嵌入 *sqlitesession.Service 继承其全部导出方法，
// 避免手动枚举可选扩展接口在框架升级时遗漏能力。
type workspaceSQLiteSessionService struct {
	*sqlitesession.Service
	workspace string
}

func (w *workspaceSQLiteSessionService) CreateSession(ctx context.Context, key session.Key, state session.StateMap, options ...session.Option) (*session.Session, error) {
	return w.Service.CreateSession(ctx, key, withWorkspaceState(state, w.workspace), options...)
}

// workspaceMemorySessionService 通过直接嵌入 *inmemory.SessionService 继承其全部导出方法。
type workspaceMemorySessionService struct {
	*inmemory.SessionService
	workspace string
}

func (w *workspaceMemorySessionService) CreateSession(ctx context.Context, key session.Key, state session.StateMap, options ...session.Option) (*session.Session, error) {
	return w.SessionService.CreateSession(ctx, key, withWorkspaceState(state, w.workspace), options...)
}

// workspaceSessionService 为兜底装饰器，仅用于非 SQLite/InMemory 的自定义或桩 session.Service。
type workspaceSessionService struct {
	session.Service
	workspace string
}

func (w *workspaceSessionService) CreateSession(ctx context.Context, key session.Key, state session.StateMap, options ...session.Option) (*session.Session, error) {
	return w.Service.CreateSession(ctx, key, withWorkspaceState(state, w.workspace), options...)
}

// wrapWorkspaceSessionService 在 CreateSession 入口原子注入 hyperbot:workspace：
// 对已知具体后端直接嵌入指针以完整保留全部公开方法，其它实现回落至接口包装。
func wrapWorkspaceSessionService(base session.Service, workspace string) session.Service {
	if base == nil {
		return nil
	}
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		return base
	}
	switch svc := base.(type) {
	case *sqlitesession.Service:
		return &workspaceSQLiteSessionService{Service: svc, workspace: ws}
	case *inmemory.SessionService:
		return &workspaceMemorySessionService{SessionService: svc, workspace: ws}
	default:
		return &workspaceSessionService{Service: base, workspace: ws}
	}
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
