package im

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"HyperBot/service/api"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type sendRequest struct {
	Text      string `json:"text,omitempty" jsonschema:"description=Text message to send to the current IM chat."`
	FilePath  string `json:"file_path,omitempty" jsonschema:"description=Optional absolute local file path (image, audio, video, or document) to upload and send to the current IM chat."`
	MediaType string `json:"media_type,omitempty" jsonschema:"description=Optional media type for file_path. Defaults to auto.,enum=auto,enum=image,enum=video,enum=voice,enum=file"`
}

// Tools 返回绑定到指定 Agent 的 IM 出站工具；未绑定时返回 nil。
func (m *Manager) Tools(agentID string) []tool.Tool {
	if m == nil || len(m.ChannelsForAgent(agentID)) == 0 {
		return nil
	}
	return []tool.Tool{
		function.NewFunctionTool(
			func(ctx context.Context, req sendRequest) (map[string]string, error) {
				return m.handleSendTool(ctx, agentID, req)
			},
			function.WithName(SendToolName),
			function.WithDescription("Send a text message and/or local file/image attachment to the current IM conversation. Target chat and user are inferred from the active invocation context. Use this tool for sending replies, images, documents, or interim progress updates. Once im_send succeeds in a turn, the turn's final assistant text will not be re-sent as a fallback."),
			function.WithConcurrencySafe(false),
		),
	}
}

func (m *Manager) handleSendTool(ctx context.Context, agentID string, req sendRequest) (map[string]string, error) {
	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil || inv.Session == nil {
		return nil, fmt.Errorf("no active session invocation context")
	}
	key := (api.SessionKey{
		AgentID:   agentID,
		UserID:    inv.Session.UserID,
		SessionID: inv.Session.ID,
	}).Normalize()
	return m.sendFromTool(ctx, key, inv.RunOptions.RequestID, req)
}

func (m *Manager) sendFromTool(
	ctx context.Context,
	key api.SessionKey,
	reqID string,
	req sendRequest,
) (map[string]string, error) {
	text := strings.TrimSpace(req.Text)
	filePath := strings.TrimSpace(req.FilePath)
	if text == "" && filePath == "" {
		return nil, fmt.Errorf("at least one of text or file_path is required")
	}
	if filePath != "" && !filepath.IsAbs(filePath) {
		return nil, fmt.Errorf("file_path must be an absolute local path")
	}

	mediaType := strings.ToLower(strings.TrimSpace(req.MediaType))
	switch mediaType {
	case "", "auto", "image", "video", "voice", "file":
	default:
		return nil, fmt.Errorf("unsupported media_type %q (want auto, image, video, voice, or file)", req.MediaType)
	}

	reqID = strings.TrimSpace(reqID)
	m.mu.Lock()
	binding, ok := m.replyBindings[key]
	var bc *boundChannel
	if ok {
		bc = m.channels[binding.ChannelID]
	}
	m.mu.Unlock()
	if !ok || bc == nil {
		return nil, fmt.Errorf("current session is not bound to an active IM conversation; output plain text directly instead")
	}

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
		return nil, fmt.Errorf("send to IM channel %q: %w", binding.ChannelID, err)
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
				log.Default.Warnf("im outbound file ref record failed: channel=%s ref=%s err=%v", binding.ChannelID, mediaRef, err)
			}
		}
	}

	return map[string]string{
		"status":     "sent",
		"channel":    binding.ChannelID,
		"message_id": res.MessageID,
	}, nil
}

// ChannelContext 生成注入给已绑定 IM 渠道的主 Agent 系统提示词段落。
func ChannelContext(channels []string) string {
	var sb strings.Builder
	sb.WriteString("# IM Channel Context\n\n")
	sb.WriteString("This agent is bound to active IM channel(s): `" + strings.Join(channels, "`, `") + "`.\n\n")
	sb.WriteString("- Use `" + SendToolName + "` to reply to the current IM chat with text, local images, or file attachments (including multi-message progress updates).\n")
	sb.WriteString("- Once `" + SendToolName + "` succeeds during a turn, the turn's final assistant text will not be re-sent as a fallback, so do not repeat the same message outside the tool.\n")
	sb.WriteString("- If you do not call `" + SendToolName + "` during a turn, your final assistant message will be delivered as a fallback.\n")
	sb.WriteString("- Each inbound IM message is prefixed with its local arrival time `[IM YYYY-MM-DD HH:MM:SS]`. Compare it with `TIMENOW` in the tail `[STATUS]` block: if a task is still running after ~60 seconds with no reply sent yet, call `" + SendToolName + "` once to briefly update the user so they are not left waiting (and remember to also send the final answer via `" + SendToolName + "` when done, since the fallback is disabled after `" + SendToolName + "` succeeds in a turn).\n")
	sb.WriteString("- Keep messages concise and friendly for mobile chat screens.\n")
	return sb.String()
}
