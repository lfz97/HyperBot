package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

// ListResumeItems 返回当前目录可恢复会话列表的 JSON 字符串。
func (e *Engine) ListResumeItems() string {
	items, err := e.listResumeItems()
	if err != nil {
		e.view.appendTyped(RecError, "failed to read session list: "+err.Error())
		return "[]"
	}
	if len(items) == 0 {
		e.view.setNotice(NoticeWarning, "resume_empty", nil)
		return "[]"
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// CheckoutSession 在空闲时切换到指定会话并重放历史记录。
// 切换全程持有会话变更槽位，与 SubmitInput/NewConversation/ClearRecords/
// StartGoal 互斥，避免切换期间有 turn 使用旧 SessionId 并发改写记录。
func (e *Engine) CheckoutSession(id string) error {
	if !e.turns.beginSessionOp() {
		e.view.setNotice(NoticeWarning, "busy_resume", nil)
		return fmt.Errorf("conversation in progress")
	}
	defer e.turns.endSessionOp()
	if err := e.switchSession(id); err != nil {
		e.view.appendTyped(RecError, "failed to restore session: "+err.Error())
		return err
	}
	e.view.setNotice(NoticeSuccess, "resumed", map[string]string{"id": shortID(id)})
	return nil
}

// listResumeItems 查询当前用户会话列表并按更新时间降序排列。
func (e *Engine) listResumeItems() ([]ResumeItem, error) {
	sessions, err := e.runtime.sessionService.ListSessions(
		context.Background(),
		session.UserKey{AppName: e.runtime.agentName, UserID: e.runtime.config.snapshot().User.UserID},
	)
	if err != nil {
		return nil, err
	}
	cur := e.runtime.agentRunner.SessionID()
	type entry struct {
		item      ResumeItem
		updatedAt time.Time
	}
	entries := make([]entry, 0, len(sessions))
	for _, s := range sessions {
		entries = append(entries, entry{
			item: ResumeItem{
				ID:        s.ID,
				Title:     firstUserText(s),
				UpdatedAt: s.UpdatedAt.Local().Format("01-02 15:04"),
				Current:   s.ID == cur,
			},
			updatedAt: s.UpdatedAt,
		})
	}
	// 按完整时间戳排序，避免跨年时格式化字符串字典序错乱
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].updatedAt.After(entries[j].updatedAt)
	})
	items := make([]ResumeItem, len(entries))
	for i, en := range entries {
		items[i] = en.item
	}
	return items, nil
}

// firstUserText 提取会话中首条非空用户输入文本并截断作为标题。
func firstUserText(s *session.Session) string {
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
			text = strings.ReplaceAll(text, "\n", " ")
			if runes := []rune(text); len(runes) > 40 {
				text = string(runes[:40]) + "…"
			}
			return text
		}
	}
	return "(no text message)"
}

// switchSession 加载目标会话并重放其历史事件到消息日志。
func (e *Engine) switchSession(id string) error {
	sess, err := e.runtime.sessionService.GetSession(
		context.Background(),
		session.Key{AppName: e.runtime.agentName, UserID: e.runtime.config.snapshot().User.UserID, SessionID: id},
	)
	if err != nil {
		return err
	}
	if sess == nil {
		return fmt.Errorf("session %s does not exist", id)
	}
	e.runtime.agentRunner.SetSessionID(id)
	// 根 invocation 的 Branch 默认为 agent 名，todo_write 按该 branch 写入。
	// 恢复会话时直接从已加载的 session state 取快照，避免 TUI 读会话库。
	items, _ := todo.GetTodos(sess, e.runtime.agentName)
	e.view.resetTodoSnapshot(items)
	e.view.clearRecords()
	for i := range sess.Events {
		e.replayEvent(&sess.Events[i])
	}
	return nil
}

// replayEvent 将持久化会话事件转换为内部类型化消息记录。
func (e *Engine) replayEvent(ev *event.Event) {
	if ev.Response == nil {
		return
	}
	if ev.Author == "user" {
		for _, ch := range ev.Response.Choices {
			msg := ch.Message
			if msg.Content == "" {
				msg.Content = ch.Delta.Content
			}
			// 过滤引擎注入的内部标记消息，避免重放时多出虚假用户记录
			if isHiddenUserRecord(msg) {
				return
			}
			if strings.TrimSpace(msg.Content) != "" {
				e.view.appendTyped(RecUser, msg.Content)
				return
			}
		}
		return
	}
	for _, ch := range ev.Response.Choices {
		m := ch.Message
		if strings.TrimSpace(m.Content) == "" && len(m.ToolCalls) == 0 && m.Role != "tool" {
			continue
		}
		e.view.appendMessage(RecMessage, m)
	}
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
