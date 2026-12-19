package qqbot

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"HyperBot/service/gateway"
)

type apiError struct {
	HTTPStatus int    `json:"-"`
	ErrCode    int    `json:"err_code"`
	Code       int    `json:"code"`
	Message    string `json:"message"`
	TraceID    string `json:"trace_id"`
}

func (e *apiError) effectiveCode() int {
	if e.ErrCode != 0 {
		return e.ErrCode
	}
	return e.Code
}

func (e *apiError) Error() string {
	msg := strings.TrimSpace(e.Message)
	if e.TraceID != "" {
		return fmt.Sprintf("qq api error (HTTP %d, code=%d, trace=%s): %s", e.HTTPStatus, e.effectiveCode(), e.TraceID, msg)
	}
	return fmt.Sprintf("qq api error (HTTP %d, code=%d): %s", e.HTTPStatus, e.effectiveCode(), msg)
}

var (
	msgIDNamePattern   = regexp.MustCompile(`(?i)msg[_ -]?id`)
	msgIDReasonPattern = regexp.MustCompile(`(?i)(invalid|unauthori[sz]ed|expired|not found|不存在|不合法|过期)`)
)

func isMsgIDRejected(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.effectiveCode() {
	case 304103, 40034005, 40034024, 40034128:
		return true
	}
	return ae.HTTPStatus == http.StatusBadRequest &&
		msgIDNamePattern.MatchString(ae.Message) &&
		msgIDReasonPattern.MatchString(ae.Message)
}

type gatewayBotResponse struct {
	URL    string `json:"url"`
	Shards int    `json:"shards"`
}

type sendMessageResponse struct {
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
}

type uploadMediaResponse struct {
	FileUUID string `json:"file_uuid"`
	FileInfo string `json:"file_info"`
	TTL      int    `json:"ttl"`
}

func (c *Channel) doAPIJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	var payload []byte
	var err error
	if reqBody != nil {
		payload, err = json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.tokens.get(ctx)
		if err != nil {
			return err
		}
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
		if err != nil {
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Authorization", "QQBot "+tok)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("request %s %s: %w", method, path, err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read response %s %s: %w", method, path, readErr)
		}

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.tokens.invalidate(tok)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			ae := &apiError{
				HTTPStatus: resp.StatusCode,
				TraceID:    resp.Header.Get("X-Tps-trace-ID"),
			}
			_ = json.Unmarshal(raw, ae)
			if ae.Message == "" {
				ae.Message = strings.TrimSpace(string(raw))
				if len(ae.Message) > 256 {
					ae.Message = ae.Message[:256]
				}
			}
			return ae
		}

		if len(raw) > 0 {
			var probe apiError
			if json.Unmarshal(raw, &probe) == nil && probe.effectiveCode() != 0 {
				probe.HTTPStatus = resp.StatusCode
				if probe.TraceID == "" {
					probe.TraceID = resp.Header.Get("X-Tps-trace-ID")
				}
				return &probe
			}
			if out != nil {
				if err := json.Unmarshal(raw, out); err != nil {
					return fmt.Errorf("decode response %s %s: %w", method, path, err)
				}
			}
		}
		return nil
	}
	return fmt.Errorf("request %s %s: unauthorized after token refresh", method, path)
}

func (c *Channel) getGatewayURL(ctx context.Context) (string, error) {
	var resp gatewayBotResponse
	if err := c.doAPIJSON(ctx, http.MethodGet, "/gateway/bot", nil, &resp); err != nil {
		return "", err
	}
	if strings.TrimSpace(resp.URL) == "" {
		return "", fmt.Errorf("empty gateway url returned by /gateway/bot")
	}
	return strings.TrimSpace(resp.URL), nil
}

func (c *Channel) sendC2CMessage(
	ctx context.Context,
	peerID string,
	replyMsgID string,
	buildBody func(msgID string, msgSeq int) map[string]any,
) (string, error) {
	path := "/v2/users/" + url.PathEscape(peerID) + "/messages"
	useMsgID, msgSeq := c.limiter.allocate(replyMsgID)

	var resp sendMessageResponse
	err := c.doAPIJSON(ctx, http.MethodPost, path, buildBody(useMsgID, msgSeq), &resp)
	if err == nil {
		return resp.ID, nil
	}
	if useMsgID != "" && isMsgIDRejected(err) {
		c.limiter.markInvalid(useMsgID)
		c.logf("qqbot[%s]: msg_id rejected, retrying proactively", c.id)
		resp = sendMessageResponse{}
		if retryErr := c.doAPIJSON(ctx, http.MethodPost, path, buildBody("", 0), &resp); retryErr != nil {
			return "", retryErr
		}
		return resp.ID, nil
	}
	return "", err
}

func resolveQQFileType(filePath, mediaType string) int {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image":
		return 1
	case "video":
		return 2
	case "voice":
		return 3
	case "file":
		return 4
	}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return 1
	case ".mp4":
		return 2
	case ".silk":
		return 3
	default:
		return 4
	}
}

func (c *Channel) uploadC2CMedia(ctx context.Context, peerID, filePath, mediaType string) (string, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return "", fmt.Errorf("stat media file: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("media path is a directory: %s", filePath)
	}
	if info.Size() > MaxDirectUploadBytes {
		return "", fmt.Errorf("file size %d exceeds QQ direct upload limit (%d bytes)", info.Size(), MaxDirectUploadBytes)
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("read media file: %w", err)
	}
	if len(data) > MaxDirectUploadBytes {
		return "", fmt.Errorf("file size %d exceeds QQ direct upload limit (%d bytes)", len(data), MaxDirectUploadBytes)
	}

	body := map[string]any{
		"file_type":    resolveQQFileType(filePath, mediaType),
		"file_name":    filepath.Base(filePath),
		"file_data":    base64.StdEncoding.EncodeToString(data),
		"srv_send_msg": false,
	}
	var resp uploadMediaResponse
	path := "/v2/users/" + url.PathEscape(peerID) + "/files"
	if err := c.doAPIJSON(ctx, http.MethodPost, path, body, &resp); err != nil {
		return "", err
	}
	if strings.TrimSpace(resp.FileInfo) == "" {
		return "", fmt.Errorf("qq media upload returned empty file_info")
	}
	return resp.FileInfo, nil
}

// Send 向 QQ 单聊目标发送文本和/或本地富媒体文件（必要时自动按长度分片）。
func (c *Channel) Send(ctx context.Context, msg gateway.OutboundMessage) (gateway.SendResult, error) {
	chatType := strings.TrimSpace(msg.ChatType)
	if chatType != "" && chatType != gateway.ChatTypeC2C {
		return gateway.SendResult{}, fmt.Errorf("qqbot currently supports c2c only, got %q", chatType)
	}
	peerID := strings.TrimSpace(msg.PeerID)
	if peerID == "" {
		return gateway.SendResult{}, fmt.Errorf("peer_id is required")
	}
	text := strings.TrimSpace(msg.Text)
	filePath := strings.TrimSpace(msg.FilePath)
	if text == "" && filePath == "" {
		return gateway.SendResult{}, fmt.Errorf("outbound message requires text or file_path")
	}

	var lastID string
	if filePath != "" {
		fileInfo, err := c.uploadC2CMedia(ctx, peerID, filePath, msg.MediaType)
		if err != nil {
			return gateway.SendResult{}, err
		}
		caption := ""
		remainingText := text
		if text != "" && len([]rune(text)) <= MaxTextRunes {
			caption = text
			remainingText = ""
		}
		id, err := c.sendC2CMessage(ctx, peerID, msg.ReplyToMsgID, func(msgID string, msgSeq int) map[string]any {
			body := map[string]any{
				"msg_type": 7,
				"media":    map[string]string{"file_info": fileInfo},
			}
			if caption != "" {
				body["content"] = caption
			}
			if msgID != "" {
				body["msg_id"] = msgID
				body["msg_seq"] = msgSeq
			}
			return body
		})
		if err != nil {
			return gateway.SendResult{}, err
		}
		lastID = id
		text = remainingText
	}

	for _, chunk := range splitTextChunks(text, MaxTextRunes) {
		id, err := c.sendC2CMessage(ctx, peerID, msg.ReplyToMsgID, func(msgID string, msgSeq int) map[string]any {
			body := map[string]any{
				"msg_type": 0,
				"content":  chunk,
			}
			if msgID != "" {
				body["msg_id"] = msgID
				body["msg_seq"] = msgSeq
			}
			return body
		})
		if err != nil {
			return gateway.SendResult{MessageID: lastID}, err
		}
		lastID = id
	}

	return gateway.SendResult{MessageID: lastID}, nil
}

// NotifyTyping 向 QQ 单聊用户发送“正在输入”状态通知（msg_type=6）。
func (c *Channel) NotifyTyping(ctx context.Context, peerID, replyToMsgID string, seconds int) error {
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return nil
	}
	if seconds <= 0 || seconds > 60 {
		seconds = 60
	}
	_, err := c.sendC2CMessage(ctx, peerID, replyToMsgID, func(msgID string, msgSeq int) map[string]any {
		body := map[string]any{
			"msg_type": 6,
			"input_notify": map[string]int{
				"input_type":   1,
				"input_second": seconds,
			},
		}
		if msgID != "" {
			body["msg_id"] = msgID
			body["msg_seq"] = msgSeq
		}
		return body
	})
	return err
}

func splitTextChunks(text string, maxRunes int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if maxRunes <= 0 || len([]rune(text)) <= maxRunes {
		return []string{text}
	}

	var chunks []string
	remaining := []rune(text)
	for len(remaining) > 0 {
		if len(remaining) <= maxRunes {
			if part := strings.TrimSpace(string(remaining)); part != "" {
				chunks = append(chunks, part)
			}
			break
		}
		cut := maxRunes
		for i := maxRunes - 1; i >= maxRunes/2; i-- {
			if remaining[i] == '\n' {
				cut = i + 1
				break
			}
		}
		if part := strings.TrimSpace(string(remaining[:cut])); part != "" {
			chunks = append(chunks, part)
		}
		remaining = remaining[cut:]
	}
	return chunks
}
