package im

import (
	"context"
	"fmt"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/logx"
)

// CanDeliver 纯内存判定当前是否存在指向 key 且渠道仍存活的回邮绑定，供推理前动态过滤 send_message 工具。
func (m *Manager) CanDeliver(key api.SessionKey) bool {
	if m == nil {
		return false
	}
	key = key.Normalize()
	if key.AgentID == "" || key.UserID == "" || key.SessionID == "" {
		return false
	}
	m.mu.Lock()
	binding, ok := m.replyBindings[key]
	hasChan := ok && m.channels[binding.ChannelID] != nil
	m.mu.Unlock()
	return hasChan
}

func (m *Manager) sendText(ctx context.Context, ch Channel, binding replyBinding, text string) {
	if ch == nil || strings.TrimSpace(text) == "" {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if _, err := ch.Send(sendCtx, OutboundMessage{
		ChatType:     binding.ChatType,
		PeerID:       binding.PeerID,
		ReplyToMsgID: binding.ReplyToMsgID,
		Text:         text,
	}); err != nil {
		logx.Adapter().Warnf("im send failed: channel=%s peer=%s err=%v", binding.ChannelID, binding.PeerID, err)
	}
}

func (m *Manager) handleEvent(_ context.Context, ev api.GatewayEvent) {
	switch ev.Type {
	case api.EventRecord:
		if ev.Record != nil {
			m.onRecord(ev.SessionKey, ev.RequestID, *ev.Record)
		}
	case api.EventSteerConsumed:
		m.onSteerConsumed(ev.SessionKey, ev.RequestID)
	case api.EventTurnFinish:
		if ev.TurnFinish != nil {
			m.onTurnFinish(ev.SessionKey, ev.RequestID, ev.TurnFinish.Cancelled, ev.TurnFinish.ErrText)
		}
	}
}

func (m *Manager) Deliver(ctx context.Context, ev api.GatewayEvent) (api.OutboundResult, error) {
	if ev.Type != api.EventOutbound || ev.Outbound == nil {
		return api.OutboundResult{Handled: false}, nil
	}
	key := ev.SessionKey.Normalize()
	reqID := strings.TrimSpace(ev.RequestID)

	m.mu.Lock()
	binding, ok := m.replyBindings[key]
	var bc *boundChannel
	if ok {
		bc = m.channels[binding.ChannelID]
	}
	m.mu.Unlock()
	if !ok || bc == nil {
		return api.OutboundResult{Handled: false}, nil
	}

	text := strings.TrimSpace(ev.Outbound.Text)
	filePath := strings.TrimSpace(ev.Outbound.FilePath)
	mediaType := strings.ToLower(strings.TrimSpace(ev.Outbound.MediaType))

	timeout := sendTimeout
	if filePath != "" {
		timeout = mediaSendTimeout
	}
	sendCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := bc.ch.Send(sendCtx, OutboundMessage{
		ChatType:     binding.ChatType,
		PeerID:       binding.PeerID,
		ReplyToMsgID: binding.ReplyToMsgID,
		Text:         text,
		FilePath:     filePath,
		MediaType:    mediaType,
	})
	if err != nil {
		return api.OutboundResult{}, fmt.Errorf("send to IM channel %q: %w", binding.ChannelID, err)
	}

	if reqID != "" {
		m.mu.Lock()
		tracker := m.turns[reqID]
		if tracker == nil {
			tracker = &turnTracker{Key: key}
			m.turns[reqID] = tracker
		}
		tracker.SentByTool = true
		m.mu.Unlock()
	}

	if filePath != "" {
		mediaRef := strings.TrimSpace(res.MediaRefID)
		if mediaRef == "" {
			mediaRef = strings.TrimSpace(res.RefID)
		}
		if mediaRef != "" {
			if err := recordOutboundFileRef(m.inboxDir, binding.ChannelID, mediaRef, filePath); err != nil {
				logx.Adapter().Warnf("im outbound file ref record failed: channel=%s ref=%s err=%v", binding.ChannelID, mediaRef, err)
			}
		}
	}

	return api.OutboundResult{
		Handled:   true,
		Channel:   binding.ChannelID,
		MessageID: res.MessageID,
	}, nil
}

func (m *Manager) onRecord(key api.SessionKey, reqID string, rec api.Record) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	key = key.Normalize()
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, bound := m.replyBindings[key]; !bound {
		return
	}
	tracker := m.turns[reqID]
	if tracker == nil {
		tracker = &turnTracker{Key: key}
		m.turns[reqID] = tracker
	}
	if rec.Type == api.RecMessage && rec.Msg != nil && rec.Msg.Role == "assistant" && len(rec.Msg.ToolCalls) == 0 {
		if txt := strings.TrimSpace(rec.Msg.Content); txt != "" {
			tracker.LastFinalText = txt
		}
	}
	if rec.Type == api.RecError {
		if txt := strings.TrimSpace(rec.Text); txt != "" {
			tracker.LastErrorText = txt
		}
	}
}

func (m *Manager) onSteerConsumed(key api.SessionKey, reqID string) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	key = key.Normalize()
	m.mu.Lock()
	if tracker := m.turns[reqID]; tracker != nil && tracker.Key == key {
		tracker.SentByTool = false
		tracker.LastFinalText = ""
	}
	m.mu.Unlock()
}

func (m *Manager) onTurnFinish(key api.SessionKey, reqID string, cancelled bool, errText string) {
	reqID = strings.TrimSpace(reqID)
	key = key.Normalize()

	m.mu.Lock()
	tracker := m.turns[reqID]
	delete(m.turns, reqID)
	binding, hasBinding := m.replyBindings[key]
	var bc *boundChannel
	if hasBinding {
		bc = m.channels[binding.ChannelID]
	}
	m.mu.Unlock()

	if !hasBinding || bc == nil || cancelled {
		return
	}

	var fallback string
	switch {
	case strings.TrimSpace(errText) != "":
		fallback = "执行失败: " + strings.TrimSpace(errText)
	case tracker != nil && tracker.LastErrorText != "" && !tracker.SentByTool:
		fallback = "执行失败: " + tracker.LastErrorText
	case tracker != nil && !tracker.SentByTool && tracker.LastFinalText != "":
		fallback = tracker.LastFinalText
	}
	if fallback == "" {
		return
	}

	sendCtx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	if _, err := bc.ch.Send(sendCtx, OutboundMessage{
		ChatType:     binding.ChatType,
		PeerID:       binding.PeerID,
		ReplyToMsgID: binding.ReplyToMsgID,
		Text:         fallback,
	}); err != nil {
		logx.Adapter().Warnf("im fallback send failed: channel=%s peer=%s req=%s err=%v",
			binding.ChannelID, binding.PeerID, reqID, err)
	}
}
