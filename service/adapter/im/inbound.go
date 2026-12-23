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

	"github.com/google/uuid"
)

func formatHelpText() string {
	lines := make([]string, 0, len(builtinCommands)+1)
	lines = append(lines, "可用指令:")
	for _, cmd := range builtinCommands {
		lines = append(lines, fmt.Sprintf("%s - %s", cmd.Command, cmd.Description))
	}
	return strings.Join(lines, "\n")
}

func senderIDLabel(platform string) string {
	if strings.EqualFold(strings.TrimSpace(platform), api.IMPlatformQQ) {
		return "user_openid"
	}
	return "user_id"
}

func (m *Manager) handleInbound(ctx context.Context, msg InboundMessage) {
	msg.ChannelID = strings.TrimSpace(msg.ChannelID)
	msg.ChatType = strings.TrimSpace(msg.ChatType)
	if msg.ChatType == "" {
		msg.ChatType = ChatTypeC2C
	}
	msg.PeerID = strings.TrimSpace(msg.PeerID)
	msg.SenderID = strings.TrimSpace(msg.SenderID)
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
	if msg.PeerID == "" {
		return
	}

	bc := m.channels[msg.ChannelID]
	if bc == nil {
		return
	}

	if msg.MessageID != "" {
		dedupeKey := msg.ChannelID + ":" + msg.MessageID
		m.mu.Lock()
		fresh := m.markSeenLocked(dedupeKey)
		m.mu.Unlock()
		if !fresh {
			return
		}
	}

	binding := replyBinding{
		ChannelID:    msg.ChannelID,
		ChatType:     msg.ChatType,
		PeerID:       msg.PeerID,
		ReplyToMsgID: msg.MessageID,
		UpdatedAt:    time.Now(),
	}

	m.refreshAllowUsersIfChanged()
	if !m.isSenderAllowed(bc, msg.SenderID) {
		platform := strings.TrimSpace(bc.ch.Platform())
		if platform == "" {
			platform = strings.TrimSpace(msg.Platform)
		}
		logx.Adapter().Warnf("im inbound rejected: channel=%s sender=%s not in allow_users", msg.ChannelID, msg.SenderID)
		m.sendText(ctx, bc.ch, binding, fmt.Sprintf(
			"当前用户未在 allow_users 白名单中，你的 %s 为：\n%s\n请将其加入 adapters.json 对应渠道的 allow_users（保存后立即生效，无需重启）。",
			senderIDLabel(platform),
			msg.SenderID,
		))
		return
	}

	logx.Adapter().Infof("im inbound: channel=%s peer=%s msg_id=%s ref_id=%s has_quote=%t text_runes=%d attachments=%d",
		msg.ChannelID, msg.PeerID, msg.MessageID, msg.RefID, msg.Quote != nil, len([]rune(msg.Text)), len(msg.Attachments))

	pk := peerKey{
		ChannelID: msg.ChannelID,
		ChatType:  msg.ChatType,
		PeerID:    msg.PeerID,
	}

	m.mu.Lock()
	sessionID := m.activeSessions[pk]
	sessionCreated := false
	if sessionID == "" {
		sessionID = newIMSessionID(msg.ChannelID, msg.PeerID)
		m.activeSessions[pk] = sessionID
		sessionCreated = true
	}
	key := (api.SessionKey{
		AgentID:   bc.agentID,
		UserID:    msg.ChannelID + ":" + msg.SenderID,
		SessionID: sessionID,
	}).Normalize()
	prev, existed := m.replyBindings[key]
	routeChanged := sessionCreated || !existed ||
		prev.ChannelID != binding.ChannelID ||
		prev.ChatType != binding.ChatType ||
		prev.PeerID != binding.PeerID
	m.replyBindings[key] = binding
	m.mu.Unlock()
	if routeChanged {
		if err := m.persistBindings(); err != nil {
			logx.Adapter().Warnf("im persist reply bindings failed: %v", err)
		}
	}

	trimmedText := strings.TrimSpace(msg.Text)
	if strings.HasPrefix(trimmedText, "/") {
		handled, rewritten := m.handleSlashCommand(ctx, bc, key, binding, trimmedText, len(msg.Attachments) > 0)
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
		m.sendText(ctx, bc.ch, binding, "当前会话忙碌或排队已满，请稍后再试或发送 /stop 中断。")
		return
	}
	if queued {
		m.sendText(ctx, bc.ch, binding, QueuedNoticeText)
		return
	}

	if tc, ok := bc.ch.(TypingChannel); ok {
		peerID := msg.PeerID
		replyMsgID := msg.MessageID
		typingSeconds := int(typingDuration / time.Second)
		go func() {
			typingCtx, cancel := context.WithTimeout(ctx, typingTimeout)
			defer cancel()
			if err := tc.NotifyTyping(typingCtx, peerID, replyMsgID, typingSeconds); err != nil {
				logx.Adapter().Debugf("im typing notify failed: channel=%s err=%v", msg.ChannelID, err)
			}
		}()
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
	binding replyBinding,
	trimmed string,
	hasAttachments bool,
) (handled bool, rewrittenText string) {
	if isGoal, objective := parseGoalCommand(trimmed); isGoal {
		if objective == "" {
			m.sendText(ctx, bc.ch, binding, "用法: /goal <目标>")
			return true, ""
		}
		if err := m.port.StartGoal(key, objective); err != nil {
			if err.Error() == "agent is running" {
				m.sendText(ctx, bc.ch, binding, "当前有任务正在运行，请等待完成或先发送 /stop 中断后再启动 /goal。")
			} else {
				m.sendText(ctx, bc.ch, binding, "启动目标失败: "+err.Error())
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
			m.sendText(ctx, bc.ch, binding, "用法: /new（开启新会话，保留长期记忆）")
			return true, ""
		}
		if m.port.RunState(key).Running {
			m.sendText(ctx, bc.ch, binding, "当前有任务正在运行，请先发送 /stop 中断后再开启新会话。")
			return true, ""
		}
		newKey, migrated, err := m.rotateSession(key, binding)
		if err != nil {
			logx.Adapter().Warnf("im session rotate failed: channel=%s peer=%s err=%v", binding.ChannelID, binding.PeerID, err)
			m.sendText(ctx, bc.ch, binding, "开启新会话失败: "+err.Error())
			return true, ""
		}
		logx.Adapter().Infof("im session rotated: channel=%s peer=%s old=%s new=%s migrated_schedules=%d",
			binding.ChannelID, binding.PeerID, key.SessionID, newKey.SessionID, migrated)
		if migrated > 0 {
			m.sendText(ctx, bc.ch, binding, fmt.Sprintf("已开启新会话（已同步迁移 %d 个计划任务）。", migrated))
		} else {
			m.sendText(ctx, bc.ch, binding, "已开启新会话。")
		}
		return true, ""

	case "/help", "/", "/?":
		if len(fields) != 1 {
			return false, ""
		}
		m.sendText(ctx, bc.ch, binding, formatHelpText())
		return true, ""

	case "/stop":
		if len(fields) != 1 {
			return false, ""
		}
		recalled, interrupted := m.port.InterruptAndDrainQueued(key)
		switch {
		case interrupted && len(recalled) > 0:
			m.sendText(ctx, bc.ch, binding, fmt.Sprintf("已中断当前运行，并清空 %d 条排队消息。", len(recalled)))
		case interrupted:
			m.sendText(ctx, bc.ch, binding, "已发送中断信号。")
		case len(recalled) > 0:
			m.sendText(ctx, bc.ch, binding, fmt.Sprintf("当前无在途运行，已清空 %d 条排队消息。", len(recalled)))
		default:
			m.sendText(ctx, bc.ch, binding, "当前没有正在运行的任务。")
		}
		return true, ""

	case "/reload":
		if len(fields) != 1 {
			m.sendText(ctx, bc.ch, binding, "用法: /reload（IM 端仅支持重载当前 Agent 配置）")
			return true, ""
		}
		if err := m.port.Reload(key.AgentID); err != nil {
			m.sendText(ctx, bc.ch, binding, "重载失败: "+err.Error())
			return true, ""
		}
		m.sendText(ctx, bc.ch, binding, fmt.Sprintf("已重载 Agent %s 配置。", key.AgentID))
		return true, ""
	}
	return false, ""
}

func newIMSessionID(channelID, peerID string) string {
	return channelID + ":" + peerID + ":" + shortID(uuid.NewString())
}

func (m *Manager) rotateSession(oldKey api.SessionKey, binding replyBinding) (api.SessionKey, int, error) {
	pk := peerKey{
		ChannelID: binding.ChannelID,
		ChatType:  binding.ChatType,
		PeerID:    binding.PeerID,
	}

	m.mu.Lock()
	var newSessionID string
	for {
		candidate := newIMSessionID(binding.ChannelID, binding.PeerID)
		if candidate != oldKey.SessionID {
			newSessionID = candidate
			break
		}
	}
	newKey := (api.SessionKey{
		AgentID:   oldKey.AgentID,
		UserID:    oldKey.UserID,
		SessionID: newSessionID,
	}).Normalize()
	prevSessionID := m.activeSessions[pk]
	m.activeSessions[pk] = newKey.SessionID
	// 暂留 oldKey 直至 onSessionRotate 成功，确保过渡期 newKey 已可投递且失败可回滚。
	m.replyBindings[newKey] = binding
	m.mu.Unlock()

	var migrated int
	if m.onSessionRotate != nil {
		var err error
		migrated, err = m.onSessionRotate(oldKey, newKey)
		if err != nil {
			m.mu.Lock()
			delete(m.replyBindings, newKey)
			if prevSessionID == "" {
				delete(m.activeSessions, pk)
			} else {
				m.activeSessions[pk] = prevSessionID
			}
			m.mu.Unlock()
			return api.SessionKey{}, 0, err
		}
	}

	removed := make(map[api.SessionKey]replyBinding)
	m.mu.Lock()
	for k, b := range m.replyBindings {
		if k == newKey {
			continue
		}
		if k == oldKey || (b.ChannelID == pk.ChannelID && b.ChatType == pk.ChatType && b.PeerID == pk.PeerID) {
			removed[k] = b
			delete(m.replyBindings, k)
		}
	}
	m.mu.Unlock()

	if err := m.persistBindings(); err != nil {
		m.mu.Lock()
		delete(m.replyBindings, newKey)
		for k, b := range removed {
			m.replyBindings[k] = b
		}
		if prevSessionID == "" {
			delete(m.activeSessions, pk)
		} else {
			m.activeSessions[pk] = prevSessionID
		}
		m.mu.Unlock()
		if migrated > 0 && m.onSessionRotate != nil {
			if _, revErr := m.onSessionRotate(newKey, oldKey); revErr != nil {
				logx.Adapter().Warnf("im session rotate rollback schedules failed: channel=%s peer=%s err=%v",
					binding.ChannelID, binding.PeerID, revErr)
			}
		}
		return api.SessionKey{}, 0, err
	}

	return newKey, migrated, nil
}

func (m *Manager) channelFetcher(channelID string) AttachmentFetcher {
	bc := m.channels[channelID]
	if bc == nil {
		return nil
	}
	fetcher, _ := bc.ch.(AttachmentFetcher)
	return fetcher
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
	return fmt.Sprintf("[IM %s] %s", m.nowTime().Format(promptTimeLayout), body)
}
