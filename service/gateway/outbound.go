package gateway

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/engine"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type sendMessageRequest struct {
	Text      string `json:"text,omitempty" jsonschema:"description=Text message to send to the current conversation."`
	FilePath  string `json:"file_path,omitempty" jsonschema:"description=Optional absolute local file path (image, audio, video, or document) to send."`
	MediaType string `json:"media_type,omitempty" jsonschema:"description=Optional media type for file_path. Defaults to auto.,enum=auto,enum=image,enum=video,enum=voice,enum=file"`
}

func (g *Gateway) outboundTools(agentID string) []tool.Tool {
	return []tool.Tool{
		function.NewFunctionTool(
			func(ctx context.Context, req sendMessageRequest) (map[string]string, error) {
				return g.handleSendMessage(ctx, agentID, req)
			},
			function.WithName(api.SendMessageToolName),
			function.WithDescription("Send a text message and/or local file attachment to the current conversation. Target user and session are inferred from the active invocation context. Use this tool for sending interim progress updates, images, files, or multi-part replies. Once send_message succeeds for a message during a turn, do not repeat the same content verbatim in your final assistant message."),
			function.WithConcurrencySafe(false),
		),
	}
}

func (g *Gateway) handleSendMessage(ctx context.Context, agentID string, req sendMessageRequest) (map[string]string, error) {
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

	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil || inv.Session == nil {
		return nil, fmt.Errorf("no active session invocation context")
	}
	key := (api.SessionKey{
		AgentID:   agentID,
		UserID:    inv.Session.UserID,
		SessionID: inv.Session.ID,
	}).Normalize()
	reqID := strings.TrimSpace(inv.RunOptions.RequestID)

	res, err := g.bus.PublishOutbound(ctx, api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: key,
		RequestID:  reqID,
		Outbound: &api.OutboundMessage{
			Text:      text,
			FilePath:  filePath,
			MediaType: mediaType,
		},
	})
	if err != nil {
		return nil, err
	}

	displayText := formatOutboundRecordText(text, filePath)
	if key.SessionID != "" {
		rec := engine.Record{Type: api.RecOutbound, Text: displayText}
		ver := g.nextVersion()
		g.getOrCreateRoom(key).appendRecord(rec, ver)
		apiRec := toAPIRecord(rec)
		g.publishEvent(api.GatewayEvent{
			Type:       api.EventRecord,
			SessionKey: key,
			RequestID:  reqID,
			Version:    ver,
			Record:     &apiRec,
		})
	}

	out := map[string]string{
		"status": "sent",
	}
	if ch := strings.TrimSpace(res.Channel); ch != "" {
		out["channel"] = ch
	}
	if msgID := strings.TrimSpace(res.MessageID); msgID != "" {
		out["message_id"] = msgID
	}
	return out, nil
}

func formatOutboundRecordText(text, filePath string) string {
	switch {
	case text != "" && filePath != "":
		return text + "\n[Attachment: " + filePath + "]"
	case text != "":
		return text
	default:
		return "[Attachment: " + filePath + "]"
	}
}
