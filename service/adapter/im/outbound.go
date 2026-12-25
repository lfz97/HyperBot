package im

import (
	"context"
	"fmt"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/logx"
)

// CanDeliver 纯内存判定当前是否存在指向 key 且渠道仍存活并支持对应会话类型的回邮绑定，供推理前动态过滤 send_message 工具。
func (m *Manager) CanDeliver(key api.SessionKey) bool {
	if m == nil {
		return false
	}
	return m.replyBindings.HasDelivery(key, func(conv ConversationKey) bool {
		bc := m.channels[conv.ChannelID]
		return bc != nil && bc.supportsChatType(conv.ChatType)
	})
}

func (m *Manager) sendText(ctx context.Context, bc *boundChannel, route DeliveryRoute, text string) {
	if bc == nil || strings.TrimSpace(text) == "" {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if _, err := bc.send(sendCtx, route.Conversation.ChatType, OutboundMessage{
		PeerID:       route.Conversation.PeerID,
		ReplyToMsgID: route.ReplyToMsgID,
		Text:         text,
	}); err != nil {
		logx.Adapter().Warnf("im send failed: channel=%s chat_type=%s peer=%s err=%v",
			route.Conversation.ChannelID, route.Conversation.ChatType, route.Conversation.PeerID, err)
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

	route, ok := m.replyBindings.LookupDelivery(key)
	var bc *boundChannel
	if ok {
		bc = m.channels[route.Conversation.ChannelID]
	}
	if !ok || bc == nil || !bc.supportsChatType(route.Conversation.ChatType) {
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
	res, err := bc.send(sendCtx, route.Conversation.ChatType, OutboundMessage{
		PeerID:       route.Conversation.PeerID,
		ReplyToMsgID: route.ReplyToMsgID,
		Text:         text,
		FilePath:     filePath,
		MediaType:    mediaType,
	})
	if err != nil {
		return api.OutboundResult{}, fmt.Errorf("send to IM channel %q: %w", route.Conversation.ChannelID, err)
	}

	if reqID != "" {
		m.mu.Lock()
		tracker := m.turns[reqID]
		if tracker == nil {
			tracker = &turnTracker{Key: key}
			m.turns[reqID] = tracker
		}
		tracker.SentByTool = true
		tracker.Events = nil
		m.mu.Unlock()
	}

	if filePath != "" {
		mediaRef := strings.TrimSpace(res.MediaRefID)
		if mediaRef == "" {
			mediaRef = strings.TrimSpace(res.RefID)
		}
		if mediaRef != "" {
			if err := recordOutboundFileRef(m.inboxDir, route.Conversation.ChannelID, mediaRef, filePath); err != nil {
				logx.Adapter().Warnf("im outbound file ref record failed: channel=%s ref=%s err=%v",
					route.Conversation.ChannelID, mediaRef, err)
			}
		}
	}

	return api.OutboundResult{
		Handled:   true,
		ChannelID: route.Conversation.ChannelID,
		MessageID: res.MessageID,
	}, nil
}

func (m *Manager) onRecord(key api.SessionKey, reqID string, rec api.Record) {
	reqID = strings.TrimSpace(reqID)
	if reqID == "" {
		return
	}
	key = key.Normalize()
	if _, bound := m.replyBindings.LookupDelivery(key); !bound {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tracker := m.turns[reqID]
	if tracker == nil {
		tracker = &turnTracker{Key: key}
		m.turns[reqID] = tracker
	}
	if rec.Type == api.RecMessage && rec.Msg != nil && rec.Msg.Role == "assistant" && len(rec.Msg.ToolCalls) == 0 {
		if txt := strings.TrimSpace(rec.Msg.Content); txt != "" {
			tracker.Events = append(tracker.Events, turnEvent{Kind: turnEventText, Text: txt})
		}
	}
	if rec.Type == api.RecError {
		if txt := strings.TrimSpace(rec.Text); txt != "" {
			tracker.Events = append(tracker.Events, turnEvent{Kind: turnEventError, Text: txt})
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
		tracker.Events = nil
	}
	m.mu.Unlock()
}

func (m *Manager) onTurnFinish(key api.SessionKey, reqID string, cancelled bool, errText string) {
	reqID = strings.TrimSpace(reqID)
	key = key.Normalize()

	m.mu.Lock()
	tracker := m.turns[reqID]
	delete(m.turns, reqID)
	m.mu.Unlock()

	route, hasRoute := m.replyBindings.LookupDelivery(key)
	var bc *boundChannel
	if hasRoute {
		bc = m.channels[route.Conversation.ChannelID]
	}

	if !hasRoute || bc == nil || cancelled {
		return
	}

	var fallback string
	if errText = strings.TrimSpace(errText); errText != "" {
		fallback = "执行失败: " + errText
	} else if tracker != nil && len(tracker.Events) > 0 {
		last := tracker.Events[len(tracker.Events)-1]
		switch last.Kind {
		case turnEventText:
			if !tracker.SentByTool {
				fallback = last.Text
			}
		case turnEventError:
			fallback = "执行失败: " + last.Text
		}
	}
	if fallback == "" {
		return
	}

	sendCtx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	if _, err := bc.send(sendCtx, route.Conversation.ChatType, OutboundMessage{
		PeerID:       route.Conversation.PeerID,
		ReplyToMsgID: route.ReplyToMsgID,
		Text:         fallback,
	}); err != nil {
		logx.Adapter().Warnf("im fallback send failed: channel=%s chat_type=%s peer=%s req=%s err=%v",
			route.Conversation.ChannelID, route.Conversation.ChatType, route.Conversation.PeerID, reqID, err)
	}
}
