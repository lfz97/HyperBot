package dingtalk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"HyperBot/service/adapter/im"
)

type streamHeaders struct {
	MessageID   string `json:"messageId"`
	Topic       string `json:"topic"`
	ContentType string `json:"contentType"`
	Time        string `json:"time"`
}

type streamFrame struct {
	SpecVersion string        `json:"specVersion"`
	Type        string        `json:"type"`
	Headers     streamHeaders `json:"headers"`
	Data        string        `json:"data"`
}

type streamResponse struct {
	Code    int               `json:"code"`
	Headers map[string]string `json:"headers"`
	Message string            `json:"message"`
	Data    string            `json:"data"`
}

type openStreamResp struct {
	Endpoint string `json:"endpoint"`
	Ticket   string `json:"ticket"`
}

func (c *Channel) openStreamConnection(ctx context.Context) (string, string, error) {
	reqBody := map[string]any{
		"clientId":     c.clientID,
		"clientSecret": c.clientSecret,
		"subscriptions": []map[string]string{
			{"type": "CALLBACK", "topic": streamBotTopic},
		},
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return "", "", fmt.Errorf("marshal stream open request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+"/v1.0/gateway/connections/open", bytes.NewReader(payload))
	if err != nil {
		return "", "", c.redactErr(fmt.Errorf("build stream open request: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", c.redactErr(fmt.Errorf("request stream open: %w", err))
	}
	var out openStreamResp
	if err := c.decodeOpenAPIResponse(resp, &out); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(out.Endpoint) == "" || strings.TrimSpace(out.Ticket) == "" {
		return "", "", fmt.Errorf("stream open returned empty endpoint or ticket")
	}
	return strings.TrimSpace(out.Endpoint), strings.TrimSpace(out.Ticket), nil
}

func buildStreamWSURL(endpoint, ticket string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return "", fmt.Errorf("unexpected stream endpoint %q", endpoint)
	}
	q := u.Query()
	q.Set("ticket", ticket)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type botCallbackPayload struct {
	ConversationType          string          `json:"conversationType"`
	ConversationID            string          `json:"conversationId"`
	ConversationTitle         string          `json:"conversationTitle"`
	MsgID                     string          `json:"msgId"`
	MsgType                   string          `json:"msgtype"`
	CreateAt                  int64           `json:"createAt"`
	SenderID                  string          `json:"senderId"`
	SenderStaffID             string          `json:"senderStaffId"`
	SenderNick                string          `json:"senderNick"`
	SessionWebhook            string          `json:"sessionWebhook"`
	SessionWebhookExpiredTime int64           `json:"sessionWebhookExpiredTime"`
	Text                      struct {
		Content string `json:"content"`
	} `json:"text"`
	Content    json.RawMessage `json:"content"`
	IsReplyMsg bool            `json:"isReplyMsg"`
	RepliedMsg *botRepliedMsg  `json:"repliedMsg"`
}

type botRepliedMsg struct {
	MsgID   string          `json:"msgId"`
	MsgType string          `json:"msgType"`
	Content json.RawMessage `json:"content"`
	Text    struct {
		Content string `json:"content"`
	} `json:"text"`
}

type botContentObj struct {
	Text                string `json:"text"`
	Content             string `json:"content"`
	DownloadCode        string `json:"downloadCode"`
	PictureDownloadCode string `json:"pictureDownloadCode"`
	FileName            string `json:"fileName"`
	Recognition         string `json:"recognition"`
	VideoType           string `json:"videoType"`
	RichText            []struct {
		Text                string `json:"text"`
		DownloadCode        string `json:"downloadCode"`
		PictureDownloadCode string `json:"pictureDownloadCode"`
	} `json:"richText"`
	RepliedMsg *botRepliedMsg `json:"repliedMsg"`
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func contentTypeFromName(filename, fallback string) string {
	if ext := filepath.Ext(strings.TrimSpace(filename)); ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	return fallback
}

func parseMessageBody(msgType, textContent string, rawContent json.RawMessage) (string, []im.InboundAttachment, *botRepliedMsg) {
	msgType = strings.ToLower(strings.TrimSpace(msgType))
	var texts []string
	var atts []im.InboundAttachment
	var nestedReply *botRepliedMsg

	if s := strings.TrimSpace(textContent); s != "" {
		texts = append(texts, s)
	}

	var obj botContentObj
	trimmed := bytes.TrimSpace(rawContent)
	hasObj := false
	if len(trimmed) > 0 {
		if trimmed[0] == '"' {
			var strVal string
			if json.Unmarshal(trimmed, &strVal) == nil {
				if s := strings.TrimSpace(strVal); s != "" && len(texts) == 0 {
					texts = append(texts, s)
				}
			}
		} else if trimmed[0] == '{' {
			if json.Unmarshal(trimmed, &obj) == nil {
				hasObj = true
				nestedReply = obj.RepliedMsg
			}
		}
	}

	switch msgType {
	case "picture", "image":
		if hasObj {
			if code := firstNonEmpty(obj.DownloadCode, obj.PictureDownloadCode); code != "" {
				name := firstNonEmpty(obj.FileName, "image.jpg")
				atts = append(atts, im.InboundAttachment{
					FileID:      code,
					Filename:    name,
					ContentType: contentTypeFromName(name, "image/jpeg"),
				})
			}
		}
	case "file":
		if hasObj {
			if code := strings.TrimSpace(obj.DownloadCode); code != "" {
				name := firstNonEmpty(obj.FileName, "file.bin")
				atts = append(atts, im.InboundAttachment{
					FileID:      code,
					Filename:    name,
					ContentType: contentTypeFromName(name, "application/octet-stream"),
				})
			}
		}
	case "audio":
		if hasObj {
			code := strings.TrimSpace(obj.DownloadCode)
			rec := strings.TrimSpace(obj.Recognition)
			if code != "" || rec != "" {
				atts = append(atts, im.InboundAttachment{
					FileID:       code,
					Filename:     "voice.amr",
					ContentType:  "audio/amr",
					ASRReferText: rec,
				})
			}
		}
	case "video":
		if hasObj {
			if code := strings.TrimSpace(obj.DownloadCode); code != "" {
				ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(obj.VideoType)), ".")
				if ext == "" {
					ext = "mp4"
				}
				name := firstNonEmpty(obj.FileName, "video."+ext)
				atts = append(atts, im.InboundAttachment{
					FileID:      code,
					Filename:    name,
					ContentType: contentTypeFromName(name, "video/mp4"),
				})
			}
		}
	case "richtext":
		if hasObj {
			for _, item := range obj.RichText {
				if t := strings.TrimSpace(item.Text); t != "" {
					texts = append(texts, t)
				}
				if code := firstNonEmpty(item.DownloadCode, item.PictureDownloadCode); code != "" {
					atts = append(atts, im.InboundAttachment{
						FileID:      code,
						Filename:    "image.jpg",
						ContentType: "image/jpeg",
					})
				}
			}
			if len(texts) == 0 {
				if fallback := firstNonEmpty(obj.Text, obj.Content); fallback != "" {
					texts = append(texts, fallback)
				}
			}
		}
	default:
		if hasObj && len(texts) == 0 {
			if fallback := firstNonEmpty(obj.Text, obj.Content); fallback != "" {
				texts = append(texts, fallback)
			}
		}
	}

	return strings.TrimSpace(strings.Join(texts, "\n")), atts, nestedReply
}

func parseCallbackMessage(channelID string, raw []byte, now time.Time) (im.InboundMessage, sessionWebhookEntry, bool) {
	var p botCallbackPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return im.InboundMessage{}, sessionWebhookEntry{}, false
	}

	senderID := firstNonEmpty(p.SenderStaffID, p.SenderID)
	chatType := im.ChatTypeC2C
	peerID := senderID
	if strings.TrimSpace(p.ConversationType) == "2" {
		chatType = im.ChatTypeGroup
		peerID = strings.TrimSpace(p.ConversationID)
	}
	if peerID == "" {
		return im.InboundMessage{}, sessionWebhookEntry{}, false
	}

	text, atts, nestedReply := parseMessageBody(p.MsgType, p.Text.Content, p.Content)
	var quote *im.InboundQuote
	replied := p.RepliedMsg
	if replied == nil {
		replied = nestedReply
	}
	if (p.IsReplyMsg || replied != nil) && replied != nil {
		qText, qAtts, _ := parseMessageBody(replied.MsgType, replied.Text.Content, replied.Content)
		if qText != "" || len(qAtts) > 0 {
			quote = &im.InboundQuote{
				RefID:       strings.TrimSpace(replied.MsgID),
				Text:        qText,
				Attachments: qAtts,
			}
		}
	}

	if text == "" && len(atts) == 0 && quote == nil {
		return im.InboundMessage{}, sessionWebhookEntry{}, false
	}

	ts := now
	if p.CreateAt > 0 {
		ts = time.UnixMilli(p.CreateAt)
	}
	msgID := strings.TrimSpace(p.MsgID)

	var wh sessionWebhookEntry
	if whURL := strings.TrimSpace(p.SessionWebhook); whURL != "" {
		exp := now.Add(defaultWebhookTTL)
		if p.SessionWebhookExpiredTime > 0 {
			exp = time.UnixMilli(p.SessionWebhookExpiredTime)
		}
		wh = sessionWebhookEntry{URL: whURL, ExpiresAt: exp}
	}

	return im.InboundMessage{
		ChannelID:   channelID,
		Platform:    PlatformName,
		ChatType:    chatType,
		PeerID:      peerID,
		SenderID:    senderID,
		SenderName:  strings.TrimSpace(p.SenderNick),
		MessageID:   msgID,
		RefID:       msgID,
		Text:        text,
		Quote:       quote,
		Attachments: atts,
		Timestamp:   ts,
	}, wh, true
}
