package im

import (
	"context"
	"fmt"
	"mime"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"HyperBot/service/api"
	"HyperBot/service/logx"
)

func formatHelpText() string {
	lines := make([]string, 0, len(builtinCommands)+1)
	lines = append(lines, "可用指令:")
	for _, cmd := range builtinCommands {
		lines = append(lines, fmt.Sprintf("%s - %s", cmd.Command, cmd.Description))
	}
	return strings.Join(lines, "\n")
}

func (m *Manager) handleInbound(ctx context.Context, msg InboundMessage) {
	conv := (ConversationKey{
		ChannelID: msg.ChannelID,
		ChatType:  msg.ChatType,
		PeerID:    msg.PeerID,
	}).Normalize()
	msg.ChannelID = conv.ChannelID
	msg.ChatType = conv.ChatType
	msg.PeerID = conv.PeerID
	msg.SenderID = strings.TrimSpace(msg.SenderID)
	msg.SenderName = strings.TrimSpace(msg.SenderName)
	if msg.SenderID == "" {
		msg.SenderID = msg.PeerID
	}
	msg.MessageID = strings.TrimSpace(msg.MessageID)
	msg.RefID = strings.TrimSpace(msg.RefID)
	if msg.Quote != nil {
		q := *msg.Quote
		q.RefID = strings.TrimSpace(q.RefID)
		msg.Quote = &q
	}
	if !conv.Valid() {
		return
	}

	bc := m.channels[conv.ChannelID]
	if bc == nil {
		return
	}
	if !bc.supportsChatType(conv.ChatType) {
		logx.Adapter().Warnf("im inbound dropped: channel=%s platform=%s does not support chat_type=%s",
			conv.ChannelID, bc.ch.Platform(), conv.ChatType)
		return
	}

	if msg.MessageID != "" {
		dedupeKey := conv.ChannelID + ":" + msg.MessageID
		m.mu.Lock()
		fresh := m.markSeenLocked(dedupeKey)
		m.mu.Unlock()
		if !fresh {
			return
		}
	}

	rejectRoute := DeliveryRoute{
		Conversation: conv,
		ReplyToMsgID: msg.MessageID,
		UpdatedAt:    time.Now(),
	}

	if !m.isSenderAllowed(bc, msg.SenderID) {
		label := bc.senderIDLabel
		if label == "" {
			label = SenderIDLabel(msg.Platform)
		}
		logx.Adapter().Warnf("im inbound rejected: channel=%s sender=%s not in allow_users", conv.ChannelID, msg.SenderID)
		m.notifier.Send(ctx, bc, rejectRoute, fmt.Sprintf(
			"当前用户未在 allow_users 白名单中，你的 %s 为：\n%s\n请在 TUI 执行 /im 编辑对应渠道的 Allow Users 加入该 ID（保存后立即生效，无需重启）。",
			label,
			msg.SenderID,
		))
		return
	}

	agentID := bc.agentID
	if !m.port.HasAgent(agentID) {
		logx.Adapter().Warnf("im inbound dropped: channel=%s bound agent %q is unavailable", conv.ChannelID, agentID)
		m.notifier.Send(ctx, bc, rejectRoute, "当前机器人绑定的 Agent 已不可用，请重启 HyperBot serve 后重试。")
		return
	}

	logx.Adapter().Infof("im inbound: channel=%s chat_type=%s peer=%s agent=%s msg_id=%s ref_id=%s has_quote=%t text_runes=%d attachments=%d",
		conv.ChannelID, conv.ChatType, conv.PeerID, agentID, msg.MessageID, msg.RefID, msg.Quote != nil, len([]rune(msg.Text)), len(msg.Attachments))

	key, route, routeChanged := m.replyBindings.ResolveOrCreate(agentID, conv, msg.MessageID, time.Now())
	if routeChanged {
		if err := m.replyBindings.PersistConversation(conv); err != nil {
			logx.Adapter().Warnf("im persist reply session failed: %v", err)
		}
	}

	trimmedText := strings.TrimSpace(msg.Text)
	if strings.HasPrefix(trimmedText, "/") {
		handled, rewritten := m.handleSlashCommand(ctx, bc, key, route, trimmedText, len(msg.Attachments) > 0)
		if handled {
			return
		}
		if rewritten != "" {
			msg.Text = rewritten
		}
	}

	prompt := m.buildPrompt(ctx, msg)
	if prompt == "" {
		return
	}

	_, queued, ok := m.port.Submit(key, prompt)
	if !ok {
		m.notifier.Send(ctx, bc, route, "当前会话忙碌或排队已满，请稍后再试或发送 /stop 中断。")
		return
	}
	if queued {
		m.notifier.Send(ctx, bc, route, QueuedNoticeText)
		return
	}

	if conv.ChatType == ChatTypeC2C {
		if tc, ok := bc.ch.(TypingChannel); ok {
			peerID := msg.PeerID
			replyToMsgID := msg.MessageID
			typingSeconds := int(typingDuration / time.Second)
			go func() {
				typingCtx, cancel := context.WithTimeout(ctx, typingTimeout)
				defer cancel()
				if err := tc.NotifyTyping(typingCtx, peerID, replyToMsgID, typingSeconds); err != nil {
					logx.Adapter().Debugf("im typing notify failed: channel=%s err=%v", msg.ChannelID, err)
				}
			}()
		}
	}
}

func parseGoalCommand(trimmed string) (isGoal bool, objective string) {
	if len(trimmed) < 5 || !strings.EqualFold(trimmed[:5], "/goal") {
		return false, ""
	}
	if len(trimmed) == 5 {
		return true, ""
	}
	r, _ := utf8.DecodeRuneInString(trimmed[5:])
	if !unicode.IsSpace(r) {
		return false, ""
	}
	return true, strings.TrimSpace(trimmed[5:])
}

func (m *Manager) handleSlashCommand(
	ctx context.Context,
	bc *boundChannel,
	key api.SessionKey,
	route DeliveryRoute,
	trimmed string,
	hasAttachments bool,
) (handled bool, rewrittenText string) {
	if isGoal, objective := parseGoalCommand(trimmed); isGoal {
		if objective == "" {
			m.notifier.Send(ctx, bc, route, "用法: /goal <目标>")
			return true, ""
		}
		if err := m.port.StartGoal(key, objective); err != nil {
			if err.Error() == "agent is running" {
				m.notifier.Send(ctx, bc, route, "当前有任务正在运行，请等待完成或先发送 /stop 中断后再启动 /goal。")
			} else {
				m.notifier.Send(ctx, bc, route, "启动目标失败: "+err.Error())
			}
			return true, ""
		}
		return false, objective
	}
	if hasAttachments {
		return false, ""
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return false, ""
	}
	switch strings.ToLower(fields[0]) {
	case "/new":
		if len(fields) != 1 {
			m.notifier.Send(ctx, bc, route, "用法: /new（开启新会话，保留长期记忆）")
			return true, ""
		}
		if m.port.RunState(key).Running {
			m.notifier.Send(ctx, bc, route, "当前有任务正在运行，请先发送 /stop 中断后再开启新会话。")
			return true, ""
		}
		newKey, migrated, err := m.replyBindings.Rotate(key, route, m.onSessionRotate)
		if err != nil {
			logx.Adapter().Warnf("im session rotate failed: channel=%s peer=%s err=%v",
				route.Conversation.ChannelID, route.Conversation.PeerID, err)
			m.notifier.Send(ctx, bc, route, "开启新会话失败: "+err.Error())
			return true, ""
		}
		logx.Adapter().Infof("im session rotated: channel=%s chat_type=%s peer=%s old=%s new=%s migrated_schedules=%d",
			route.Conversation.ChannelID, route.Conversation.ChatType, route.Conversation.PeerID, key.SessionID, newKey.SessionID, migrated)
		if migrated > 0 {
			m.notifier.Send(ctx, bc, route, fmt.Sprintf("已开启新会话（已同步迁移 %d 个计划任务）。", migrated))
		} else {
			m.notifier.Send(ctx, bc, route, "已开启新会话。")
		}
		return true, ""

	case "/help", "/", "/?":
		if len(fields) != 1 {
			return false, ""
		}
		m.notifier.Send(ctx, bc, route, formatHelpText())
		return true, ""

	case "/stop":
		if len(fields) != 1 {
			return false, ""
		}
		recalled, interrupted := m.port.InterruptAndDrainQueued(key)
		switch {
		case interrupted && len(recalled) > 0:
			m.notifier.Send(ctx, bc, route, fmt.Sprintf("已中断当前运行，并清空 %d 条排队消息。", len(recalled)))
		case interrupted:
			m.notifier.Send(ctx, bc, route, "已发送中断信号。")
		case len(recalled) > 0:
			m.notifier.Send(ctx, bc, route, fmt.Sprintf("当前无在途运行，已清空 %d 条排队消息。", len(recalled)))
		default:
			m.notifier.Send(ctx, bc, route, "当前没有正在运行的任务。")
		}
		return true, ""

	case "/status":
		if len(fields) != 1 {
			m.notifier.Send(ctx, bc, route, "用法: /status")
			return true, ""
		}
		st := m.port.RoomStatus(key)
		m.notifier.Send(ctx, bc, route, formatIMRoomStatusGraph(st))
		return true, ""

	case "/reload":
		if len(fields) != 1 {
			m.notifier.Send(ctx, bc, route, "用法: /reload（IM 端仅支持重载当前 Agent 配置）")
			return true, ""
		}
		if err := m.port.Reload(key.AgentID); err != nil {
			m.notifier.Send(ctx, bc, route, "重载失败: "+err.Error())
			return true, ""
		}
		m.notifier.Send(ctx, bc, route, fmt.Sprintf("已重载 Agent %s 配置。", key.AgentID))
		return true, ""
	}
	return false, ""
}

func (m *Manager) channelFetcher(channelID string) AttachmentFetcher {
	bc := m.channels[channelID]
	if bc == nil {
		return nil
	}
	fetcher, _ := bc.ch.(AttachmentFetcher)
	return fetcher
}

func formatGroupSender(senderName, senderID string) string {
	senderName = strings.TrimSpace(senderName)
	senderID = strings.TrimSpace(senderID)
	switch {
	case senderName != "" && senderID != "" && senderName != senderID:
		return senderName + "(" + senderID + ")"
	case senderName != "":
		return senderName
	default:
		return senderID
	}
}

func (m *Manager) buildPrompt(ctx context.Context, msg InboundMessage) string {
	var parts []string
	fetcher := m.channelFetcher(msg.ChannelID)
	canFetch := func(att InboundAttachment) bool {
		return strings.TrimSpace(att.URL) != "" || (fetcher != nil && strings.TrimSpace(att.FileID) != "")
	}

	if msg.Quote != nil {
		if qText := strings.TrimSpace(msg.Quote.Text); qText != "" {
			parts = append(parts, "[Quoted: "+qText+"]")
		}
		localFiles := lookupLocalRefFiles(m.inboxDir, msg.ChannelID, msg.Quote.RefID)
		if len(localFiles) > 0 && (len(msg.Quote.Attachments) == 0 || len(localFiles) >= len(msg.Quote.Attachments)) {
			for i, lf := range localFiles {
				ct := ""
				if i < len(msg.Quote.Attachments) {
					ct = strings.TrimSpace(msg.Quote.Attachments[i].ContentType)
				}
				if ct == "" {
					ct = mime.TypeByExtension(filepath.Ext(lf.Path))
				}
				if ct == "" {
					ct = "application/octet-stream"
				}
				parts = append(parts, fmt.Sprintf("[Quoted attachment (local): %s (%s, %d bytes) — use view_image (for images) or read_file to inspect]", lf.Path, ct, lf.Size))
			}
			for _, qatt := range msg.Quote.Attachments {
				if asr := strings.TrimSpace(qatt.ASRReferText); asr != "" {
					parts = append(parts, fmt.Sprintf("[Quoted voice transcript: %s]", asr))
				}
			}
		} else {
			qDir := RefDirPath(m.inboxDir, msg.ChannelID, msg.Quote.RefID)
			useFixed := qDir != ""
			if !useFixed {
				qDir = m.inboxDir
			}
			for i, qatt := range msg.Quote.Attachments {
				if canFetch(qatt) {
					fixedName := ""
					if useFixed {
						fixedName = fmt.Sprintf("%02d-%s", i+1, sanitizeAttachmentName(qatt.Filename, i))
					}
					savedPath, size, err := downloadAttachmentStreaming(ctx, m.httpClient, fetcher, qatt, i, qDir, fixedName, m.retryBase)
					if err != nil {
						logx.Adapter().Warnf("im quoted attachment download failed: channel=%s idx=%d err=%v", msg.ChannelID, i, err)
						parts = append(parts, fmt.Sprintf("[Quoted attachment download failed (%s): %v]", sanitizeAttachmentName(qatt.Filename, i), err))
					} else {
						ct := strings.TrimSpace(qatt.ContentType)
						if ct == "" {
							ct = "application/octet-stream"
						}
						parts = append(parts, fmt.Sprintf("[Quoted attachment saved locally: %s (%s, %d bytes) — use view_image (for images) or read_file to inspect]", savedPath, ct, size))
					}
				}
				if asr := strings.TrimSpace(qatt.ASRReferText); asr != "" {
					parts = append(parts, fmt.Sprintf("[Quoted voice transcript: %s]", asr))
				}
			}
		}
	}
	if text := strings.TrimSpace(msg.Text); text != "" {
		parts = append(parts, text)
	}
	directDir := RefDirPath(m.inboxDir, msg.ChannelID, msg.RefID)
	useDirectFixed := directDir != ""
	if !useDirectFixed {
		directDir = m.inboxDir
	}
	for i, att := range msg.Attachments {
		if canFetch(att) {
			fixedName := ""
			if useDirectFixed {
				fixedName = fmt.Sprintf("%02d-%s", i+1, sanitizeAttachmentName(att.Filename, i))
			}
			savedPath, size, err := downloadAttachmentStreaming(ctx, m.httpClient, fetcher, att, i, directDir, fixedName, m.retryBase)
			if err != nil {
				logx.Adapter().Warnf("im attachment download failed: channel=%s idx=%d err=%v", msg.ChannelID, i, err)
				parts = append(parts, fmt.Sprintf("[Attachment download failed (%s): %v]", sanitizeAttachmentName(att.Filename, i), err))
			} else {
				ct := strings.TrimSpace(att.ContentType)
				if ct == "" {
					ct = "application/octet-stream"
				}
				parts = append(parts, fmt.Sprintf("[Attachment saved locally: %s (%s, %d bytes) — use view_image (for images) or read_file to inspect]", savedPath, ct, size))
			}
		}
		if asr := strings.TrimSpace(att.ASRReferText); asr != "" {
			parts = append(parts, fmt.Sprintf("[Voice transcript: %s]", asr))
		}
	}
	body := strings.TrimSpace(strings.Join(parts, "\n"))
	if body == "" {
		return ""
	}
	ts := m.nowTime().Format(promptTimeLayout)
	if msg.ChatType == ChatTypeGroup {
		if sender := formatGroupSender(msg.SenderName, msg.SenderID); sender != "" {
			return fmt.Sprintf("[IM %s | from: %s] %s", ts, sender, body)
		}
	}
	return fmt.Sprintf("[IM %s] %s", ts, body)
}
