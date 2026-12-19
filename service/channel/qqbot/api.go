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

func isMarkdownRejected(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.effectiveCode() {
	case 22006, 40034008, 40034009, 40034010, 40034011, 40034124, 40034127, 50055, 50056, 50057:
		return true
	}
	return (ae.HTTPStatus == http.StatusBadRequest || ae.HTTPStatus == http.StatusForbidden) &&
		strings.Contains(strings.ToLower(ae.Message), "markdown")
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

func (c *Channel) sendC2CTextChunk(ctx context.Context, peerID, replyMsgID, chunk string) (string, error) {
	id, err := c.sendC2CMessage(ctx, peerID, replyMsgID, func(msgID string, msgSeq int) map[string]any {
		body := map[string]any{
			"msg_type": 2,
			"markdown": map[string]string{"content": chunk},
		}
		if msgID != "" {
			body["msg_id"] = msgID
			body["msg_seq"] = msgSeq
		}
		return body
	})
	if err == nil {
		return id, nil
	}
	if isMarkdownRejected(err) {
		c.logf("qqbot[%s]: markdown message rejected (%v), falling back to plain text", c.id, err)
		return c.sendC2CMessage(ctx, peerID, replyMsgID, func(msgID string, msgSeq int) map[string]any {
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
	}
	return "", err
}

// Send 向 QQ 单聊目标发送文本（默认 Markdown，被拒时降级纯文本）和/或本地富媒体文件（必要时自动按长度分片）。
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
		id, err := c.sendC2CTextChunk(ctx, peerID, msg.ReplyToMsgID, chunk)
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

const (
	qqCommandPanelScope  = "c2c"
	qqCommandPanelTarget = "all"
	qqCommandPanelRemark = "hyperbot:c2c"
	maxQQPanelItems      = 20
	maxQQPanelNameWidth  = 14
	maxQQPanelDescWidth  = 30
	maxQQPanelListPages  = 20
)

type qqPanelItem struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Desc string `json:"desc,omitempty"`
}

type qqPanel struct {
	Items   []qqPanelItem `json:"items"`
	Remark  string        `json:"remark,omitempty"`
	Version int           `json:"version,omitempty"`
}

type qqPanelRecord struct {
	PanelID    string  `json:"panel_id"`
	Scope      string  `json:"scope"`
	TargetType string  `json:"target_type"`
	Panel      qqPanel `json:"panel"`
	Version    int     `json:"version"`
}

type qqListPanelsResponse struct {
	Records    []qqPanelRecord `json:"records"`
	NextCursor string          `json:"next_cursor"`
	IsEnd      bool            `json:"is_end"`
}

type qqCreatePanelResponse struct {
	PanelID string `json:"panel_id"`
}

func truncateQQWidth(s string, maxWidth int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxWidth <= 0 {
		return ""
	}
	var b strings.Builder
	width := 0
	for _, r := range s {
		rw := 1
		if r > 0x7f {
			rw = 2
		}
		if width+rw > maxWidth {
			break
		}
		b.WriteRune(r)
		width += rw
	}
	return strings.TrimSpace(b.String())
}

func buildQQPanelItems(commands []gateway.IMCommand) []qqPanelItem {
	items := make([]qqPanelItem, 0, min(len(commands), maxQQPanelItems))
	for _, cmd := range commands {
		if len(items) >= maxQQPanelItems {
			break
		}
		rawCmd := strings.TrimSpace(cmd.Command)
		if rawCmd == "" {
			continue
		}
		name := truncateQQWidth(rawCmd, maxQQPanelNameWidth)
		if name == "" {
			continue
		}
		items = append(items, qqPanelItem{
			Type: "command",
			Name: name,
			Desc: truncateQQWidth(cmd.Description, maxQQPanelDescWidth),
		})
	}
	return items
}

func qqPanelItemsEqual(a, b []qqPanelItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if strings.TrimSpace(a[i].Type) != strings.TrimSpace(b[i].Type) ||
			strings.TrimSpace(a[i].Name) != strings.TrimSpace(b[i].Name) ||
			strings.TrimSpace(a[i].Desc) != strings.TrimSpace(b[i].Desc) {
			return false
		}
	}
	return true
}

// SyncCommands 将网关内置斜杠指令同步到 QQ 单聊全局指令面板（/v2/panels）。
// 按 remark 认领自有面板，内容一致则跳过；变更时递增 version 触发客户端刷新，绝不覆盖自定义菜单（/v2/menu）。
func (c *Channel) SyncCommands(ctx context.Context, commands []gateway.IMCommand) error {
	items := buildQQPanelItems(commands)
	if len(items) == 0 {
		return nil
	}

	var existing *qqPanelRecord
	cursor := ""
	for page := 0; page < maxQQPanelListPages; page++ {
		path := "/v2/panels?scope=" + url.QueryEscape(qqCommandPanelScope) + "&limit=50"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var resp qqListPanelsResponse
		if err := c.doAPIJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return fmt.Errorf("list command panels: %w", err)
		}
		for i := range resp.Records {
			rec := &resp.Records[i]
			if strings.TrimSpace(rec.Panel.Remark) == qqCommandPanelRemark &&
				(rec.TargetType == "" || rec.TargetType == qqCommandPanelTarget) {
				found := *rec
				existing = &found
				break
			}
		}
		if existing != nil || resp.IsEnd {
			break
		}
		nextCursor := strings.TrimSpace(resp.NextCursor)
		if nextCursor == "" || nextCursor == cursor {
			break
		}
		cursor = nextCursor
	}

	if existing == nil {
		var created qqCreatePanelResponse
		body := map[string]any{
			"scope":       qqCommandPanelScope,
			"target_type": qqCommandPanelTarget,
			"panel": qqPanel{
				Items:   items,
				Remark:  qqCommandPanelRemark,
				Version: 1,
			},
		}
		if err := c.doAPIJSON(ctx, http.MethodPost, "/v2/panels", body, &created); err != nil {
			return fmt.Errorf("create command panel: %w", err)
		}
		c.logf("qqbot[%s]: created c2c command panel (id=%s, commands=%d)", c.id, created.PanelID, len(items))
		return nil
	}

	if qqPanelItemsEqual(existing.Panel.Items, items) {
		c.logf("qqbot[%s]: c2c command panel up to date (id=%s, commands=%d)", c.id, existing.PanelID, len(items))
		return nil
	}

	nextVersion := max(existing.Version, existing.Panel.Version) + 1
	if nextVersion < 1 {
		nextVersion = 1
	}
	updateBody := map[string]any{
		"panel": qqPanel{
			Items:   items,
			Remark:  qqCommandPanelRemark,
			Version: nextVersion,
		},
	}
	updatePath := "/v2/panels/" + url.PathEscape(existing.PanelID)
	if err := c.doAPIJSON(ctx, http.MethodPut, updatePath, updateBody, nil); err != nil {
		return fmt.Errorf("update command panel %q: %w", existing.PanelID, err)
	}
	c.logf("qqbot[%s]: updated c2c command panel (id=%s, version=%d, commands=%d)", c.id, existing.PanelID, nextVersion, len(items))
	return nil
}

func updateOpenCodeFence(openFence, chunk string) string {
	for _, line := range strings.Split(chunk, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "```") {
			continue
		}
		if openFence == "" {
			openFence = trimmed
		} else {
			openFence = ""
		}
	}
	return openFence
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
		part := strings.TrimSpace(string(remaining[:cut]))
		rest := remaining[cut:]
		if part != "" {
			if openFence := updateOpenCodeFence("", part); openFence != "" && strings.TrimSpace(string(rest)) != "" {
				fencePrefix := []rune(openFence + "\n")
				if len(fencePrefix) < cut && len([]rune(openFence))+8 < maxRunes {
					part += "\n```"
					next := make([]rune, 0, len(fencePrefix)+len(rest))
					next = append(next, fencePrefix...)
					next = append(next, rest...)
					rest = next
				}
			}
			chunks = append(chunks, part)
		}
		remaining = rest
	}
	return chunks
}
