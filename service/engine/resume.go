package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

// ListSessions 查询指定用户会话元数据列表并按更新时间降序排列（原始文本与时间戳）。
func (e *Engine) ListSessions(ctx context.Context, userID string) ([]SessionMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("user id is required")
	}
	cfg := e.runtime.config.snapshot()
	if cfg == nil || e.runtime.sessionService == nil {
		return nil, ErrEngineNotReady
	}
	sessions, err := e.runtime.sessionService.ListSessions(
		ctx,
		session.UserKey{AppName: e.runtime.agentID, UserID: userID},
	)
	if err != nil {
		return nil, err
	}
	type entry struct {
		meta      SessionMeta
		updatedAt time.Time
	}
	entries := make([]entry, 0, len(sessions))
	for _, s := range sessions {
		if s == nil || isWorkerSession(s) {
			continue
		}
		entries = append(entries, entry{
			meta: SessionMeta{
				ID:        s.ID,
				FirstText: firstUserTextRaw(s),
				UpdatedAt: s.UpdatedAt,
				Workspace: sessionWorkspace(s),
			},
			updatedAt: s.UpdatedAt,
		})
	}
	// 按完整时间戳排序，避免跨年时格式化字符串字典序错乱
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].updatedAt.After(entries[j].updatedAt)
	})
	out := make([]SessionMeta, len(entries))
	for i, en := range entries {
		out[i] = en.meta
	}
	return out, nil
}

// LoadSession 加载指定用户会话的历史记录与待办清单快照，不持有任何 UI 展示状态。
func (e *Engine) LoadSession(ctx context.Context, userID, id string) (*SessionSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("user id is required")
	}
	cfg := e.runtime.config.snapshot()
	if cfg == nil || e.runtime.sessionService == nil {
		return nil, ErrEngineNotReady
	}
	sess, err := e.runtime.sessionService.GetSession(
		ctx,
		session.Key{AppName: e.runtime.agentID, UserID: userID, SessionID: id},
	)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	// 根 invocation 的 Branch 默认为 agent 主键，todo_write 按该 branch 写入。
	items, _ := todo.GetTodos(sess, e.runtime.agentID)
	var records []Record
	for i := range sess.Events {
		records = append(records, replayEventToRecords(&sess.Events[i])...)
	}
	return &SessionSnapshot{
		ID:      id,
		Records: records,
		Todos:   items,
	}, nil
}

// firstUserTextRaw 提取会话中首条非空用户输入原始文本（仅做空白与换行归一，不截断）。
func firstUserTextRaw(s *session.Session) string {
	for i := range s.Events {
		ev := &s.Events[i]
		if ev.Author != "user" || ev.Response == nil {
			continue
		}
		for _, ch := range ev.Response.Choices {
			text := ch.Message.Content
			if text == "" {
				text = ch.Delta.Content
			}
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			return strings.ReplaceAll(text, "\n", " ")
		}
	}
	return ""
}

// replayEventToRecords 将持久化会话事件转换为只读领域记录切片。
func replayEventToRecords(ev *event.Event) []Record {
	if ev == nil || ev.Response == nil {
		return nil
	}
	if ev.Author == "user" {
		for _, ch := range ev.Response.Choices {
			msg := ch.Message
			if msg.Content == "" {
				msg.Content = ch.Delta.Content
			}
			// 过滤引擎注入的内部标记消息，避免重放时多出虚假用户记录
			if isHiddenUserRecord(msg) {
				return nil
			}
			if strings.TrimSpace(msg.Content) != "" {
				return []Record{{Type: RecUser, Text: msg.Content}}
			}
		}
		return nil
	}
	var out []Record
	for _, ch := range ev.Response.Choices {
		m := ch.Message
		if strings.TrimSpace(m.Content) == "" && len(m.ToolCalls) == 0 && m.Role != "tool" {
			continue
		}
		cloned := cloneMessage(m)
		out = append(out, Record{Type: RecMessage, Msg: &cloned})
	}
	return out
}
