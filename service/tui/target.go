package tui

import (
	"github.com/google/uuid"
)

// sessionTarget 是 TUI 自己持有的视图三元组。Gateway 不再托管焦点，
// 因此切换 Agent / 会话只是本地换键，正在后台跑的其它会话不受影响。
type sessionTarget struct {
	agentID   string
	userID    string
	sessionID string
}

func (s sessionTarget) valid() bool { return s.agentID != "" && s.sessionID != "" }

// currentTarget 原子读取当前目标快照。pull goroutine 每帧只读一次，
// 事件循环通过 setTarget 整体替换指针，二者无需共享互斥锁。
func (t *TUI) currentTarget() sessionTarget {
	if p := t.target.Load(); p != nil {
		return *p
	}
	return sessionTarget{}
}

// setTarget 切换视图目标并记住该 Agent 的会话游标（切走再切回可无缝续上）。
// 仅在事件循环内调用：cursor 是事件循环私有状态。
func (t *TUI) setTarget(tgt sessionTarget) {
	if tgt.agentID != "" && tgt.sessionID != "" {
		if t.cursor == nil {
			t.cursor = make(map[string]string)
		}
		t.cursor[tgt.agentID] = tgt.sessionID
	}
	t.target.Store(&tgt)
}

// sessionForAgent 返回该 Agent 上次的会话游标，没有则生成新会话 ID。
func (t *TUI) sessionForAgent(agentID string) string {
	if id := t.cursor[agentID]; id != "" {
		return id
	}
	return newSessionID()
}

func newSessionID() string { return uuid.NewString() }
