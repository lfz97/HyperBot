package qqbot

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"HyperBot/service/gateway"

	qqapi "github.com/ProgramCX/GoQQBot/pkg/api"
	qqrobot "github.com/ProgramCX/GoQQBot/pkg/api/robot"
	qqmsg "github.com/ProgramCX/GoQQBot/pkg/message"
)

var (
	msgIDNamePattern   = regexp.MustCompile(`(?i)msg[_ -]?id`)
	msgIDReasonPattern = regexp.MustCompile(`(?i)(invalid|unauthori[sz]ed|expired|not found|不存在|不合法|过期)`)
	refNamePattern     = regexp.MustCompile(`(?i)(message_reference|ref_idx|ref_msg_idx|reference|引用)`)
)

func isMsgIDRejected(err error) bool {
	var ae *qqapi.APIError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Code {
	case 304103, 40034005, 40034024, 40034128:
		return true
	}
	diag := ae.DiagnosticMessage()
	return ae.StatusCode == http.StatusBadRequest &&
		msgIDNamePattern.MatchString(diag) &&
		msgIDReasonPattern.MatchString(diag)
}

func isMarkdownRejected(err error) bool {
	var ae *qqapi.APIError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Code {
	case 22006, 40034008, 40034009, 40034010, 40034011, 40034124, 40034127, 50055, 50056, 50057:
		return true
	}
	return (ae.StatusCode == http.StatusBadRequest || ae.StatusCode == http.StatusForbidden) &&
		strings.Contains(strings.ToLower(ae.DiagnosticMessage()), "markdown")
}

func isReferenceRejected(err error) bool {
	var ae *qqapi.APIError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.Code {
	case 40061001, 40061002, 40034131:
		return true
	}
	return ae.StatusCode == http.StatusBadRequest &&
		refNamePattern.MatchString(ae.DiagnosticMessage())
}

func (c *Channel) withAuthRetry(ctx context.Context, fn func() error) error {
	tok, err := c.apiClient.AccessToken(ctx)
	if err != nil {
		return err
	}
	err = fn()
	if err == nil {
		return nil
	}
	var apiErr *qqapi.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized {
		c.apiClient.InvalidateToken(tok)
		return fn()
	}
	return err
}

func (c *Channel) sendC2COutgoing(
	ctx context.Context,
	peerID string,
	replyMsgID string,
	replyRefID string,
	base qqmsg.Outgoing,
) (*qqmsg.ReplyResult, error) {
	ref := strings.TrimSpace(replyRefID)
	out := base
	if ref != "" {
		out = out.Reference(ref)
	}

	sendOnce := func(msgID string, msgSeq int, payload qqmsg.Outgoing) (*qqmsg.ReplyResult, error) {
		var res *qqmsg.ReplyResult
		var sendErr error
		retryErr := c.withAuthRetry(ctx, func() error {
			res = nil
			var callErr error
			if msgID != "" {
				res, callErr = c.apiClient.SendReply(ctx, qqmsg.ReplyTarget{
					Scene:     qqmsg.SceneC2C,
					ID:        peerID,
					MessageID: msgID,
				}, payload.Sequence(msgSeq))
			} else {
				res, callErr = c.apiClient.SendMessage(ctx, qqmsg.Target{
					Scene: qqmsg.SceneC2C,
					ID:    peerID,
				}, payload)
			}
			sendErr = callErr
			// Do not retry when HTTP succeeded and only response decoding failed (res != nil).
			if res != nil {
				return nil
			}
			return callErr
		})
		if retryErr != nil {
			return nil, retryErr
		}
		return res, sendErr
	}

	useMsgID, msgSeq := c.limiter.allocate(replyMsgID)
	res, err := sendOnce(useMsgID, msgSeq, out)
	if err == nil || res != nil {
		return res, err
	}

	if useMsgID != "" && isMsgIDRejected(err) {
		c.limiter.markInvalid(useMsgID)
		c.logf("qqbot[%s]: msg_id rejected, retrying proactively", c.id)
		res, err = sendOnce("", 0, out)
		if err == nil || res != nil {
			return res, err
		}
	}

	if ref != "" && isReferenceRejected(err) {
		c.logf("qqbot[%s]: message_reference rejected (%v), retrying without reference", c.id, err)
		retryMsgID, retrySeq := c.limiter.allocate(replyMsgID)
		res, err = sendOnce(retryMsgID, retrySeq, base)
		if res == nil && retryMsgID != "" && isMsgIDRejected(err) {
			c.limiter.markInvalid(retryMsgID)
			c.logf("qqbot[%s]: msg_id rejected on reference fallback, retrying proactively", c.id)
			res, err = sendOnce("", 0, base)
		}
	}

	return res, err
}

func resolveQQFileType(filePath, mediaType string) qqmsg.FileType {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image":
		return qqmsg.FileTypeImage
	case "video":
		return qqmsg.FileTypeVideo
	case "voice":
		return qqmsg.FileTypeVoice
	case "file":
		return qqmsg.FileTypeFile
	}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
		return qqmsg.FileTypeImage
	case ".mp4":
		return qqmsg.FileTypeVideo
	case ".silk":
		return qqmsg.FileTypeVoice
	default:
		return qqmsg.FileTypeFile
	}
}

func (c *Channel) uploadC2CMedia(ctx context.Context, peerID, filePath, mediaType string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("open media file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat media file: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("media path is a directory: %s", filePath)
	}
	if info.Size() <= 0 {
		return "", fmt.Errorf("media file is empty: %s", filePath)
	}

	target := qqmsg.Target{Scene: qqmsg.SceneC2C, ID: peerID}
	fileName := filepath.Base(filePath)
	fileType := resolveQQFileType(filePath, mediaType)

	var uploaded *qqmsg.RichMediaResponse
	var uploadErr error
	retryErr := c.withAuthRetry(ctx, func() error {
		uploaded = nil
		var callErr error
		uploaded, callErr = c.apiClient.UploadFile(ctx, target, qqapi.FileUpload{
			Reader: f,
			Size:   info.Size(),
			Name:   fileName,
			Type:   fileType,
		})
		uploadErr = callErr
		if uploaded != nil {
			return nil
		}
		return callErr
	})
	if retryErr != nil {
		uploadErr = retryErr
	}

	if uploadErr != nil && uploaded == nil {
		var apiErr *qqapi.APIError
		canFallback := (errors.Is(uploadErr, qqapi.ErrAPIAccessDenied) ||
			(errors.As(uploadErr, &apiErr) &&
				(apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusMethodNotAllowed))) &&
			info.Size() <= MaxDirectUploadBytes
		if !canFallback {
			return "", uploadErr
		}

		c.logf("qqbot[%s]: multipart upload unavailable (%v), falling back to base64 file_data", c.id, uploadErr)
		data, readErr := io.ReadAll(io.NewSectionReader(f, 0, info.Size()))
		if readErr != nil {
			return "", fmt.Errorf("read media file for fallback upload: %w", readErr)
		}
		if int64(len(data)) > MaxDirectUploadBytes {
			return "", fmt.Errorf("file size %d exceeds legacy direct upload limit (%d bytes)", len(data), MaxDirectUploadBytes)
		}

		req := qqmsg.RichMediaRequest{
			FileType:   fileType,
			FileName:   fileName,
			FileData:   base64.StdEncoding.EncodeToString(data),
			SrvSendMsg: false,
		}
		retryErr = c.withAuthRetry(ctx, func() error {
			uploaded = nil
			var callErr error
			uploaded, callErr = c.apiClient.UploadMedia(ctx, target, req)
			uploadErr = callErr
			if uploaded != nil {
				return nil
			}
			return callErr
		})
		if retryErr != nil {
			return "", retryErr
		}
	}

	if uploadErr != nil {
		return "", uploadErr
	}
	if uploaded == nil || strings.TrimSpace(uploaded.FileInfo) == "" {
		return "", fmt.Errorf("qq media upload returned empty file_info")
	}
	return uploaded.FileInfo, nil
}

func (c *Channel) sendC2CTextChunk(ctx context.Context, peerID, replyMsgID, replyRefID, chunk string) (*qqmsg.ReplyResult, error) {
	res, err := c.sendC2COutgoing(ctx, peerID, replyMsgID, replyRefID, qqmsg.Markdown(chunk))
	if err == nil || res != nil {
		return res, err
	}
	if isMarkdownRejected(err) {
		c.logf("qqbot[%s]: markdown message rejected (%v), falling back to plain text", c.id, err)
		return c.sendC2COutgoing(ctx, peerID, replyMsgID, replyRefID, qqmsg.Text(chunk))
	}
	return nil, err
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

	var result gateway.SendResult
	firstRef := strings.TrimSpace(msg.ReplyToRefID)

	if filePath != "" {
		fileInfo, err := c.uploadC2CMedia(ctx, peerID, filePath, msg.MediaType)
		if err != nil {
			return gateway.SendResult{}, err
		}
		useRef := firstRef
		firstRef = ""
		// GoQQBot Outgoing.Build forbids combining content with msg_type=7 (media), so text is always sent separately.
		res, err := c.sendC2COutgoing(ctx, peerID, msg.ReplyToMsgID, useRef, qqmsg.Media(fileInfo))
		if res != nil {
			result.MessageID = res.ID
			result.MediaRefID = strings.TrimSpace(res.ExtInfo.RefIndex)
			result.RefID = result.MediaRefID
		}
		if err != nil {
			return result, err
		}
	}

	for _, chunk := range splitTextChunks(text, MaxTextRunes) {
		useRef := firstRef
		firstRef = ""
		res, err := c.sendC2CTextChunk(ctx, peerID, msg.ReplyToMsgID, useRef, chunk)
		if res != nil {
			result.MessageID = res.ID
			if refIdx := strings.TrimSpace(res.ExtInfo.RefIndex); refIdx != "" {
				result.RefID = refIdx
			}
		}
		if err != nil {
			return result, err
		}
	}

	return result, nil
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
	_, err := c.sendC2COutgoing(ctx, peerID, replyToMsgID, "", qqmsg.Typing(seconds))
	return err
}

const (
	qqCommandPanelScope  = qqrobot.ScopeC2C
	qqCommandPanelTarget = qqrobot.TargetAll
	qqCommandPanelRemark = "hyperbot:c2c"
	maxQQPanelItems      = 20
	maxQQPanelNameWidth  = 14
	maxQQPanelDescWidth  = 30
	maxQQPanelListPages  = 20
)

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

func buildQQPanelItems(commands []gateway.IMCommand) []qqrobot.PanelItem {
	items := make([]qqrobot.PanelItem, 0, min(len(commands), maxQQPanelItems))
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
		items = append(items, qqrobot.PanelItem{
			Type:        qqrobot.PanelCommand,
			Name:        name,
			Description: truncateQQWidth(cmd.Description, maxQQPanelDescWidth),
		})
	}
	return items
}

func qqPanelItemsEqual(a, b []qqrobot.PanelItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if strings.TrimSpace(string(a[i].Type)) != strings.TrimSpace(string(b[i].Type)) ||
			strings.TrimSpace(a[i].Name) != strings.TrimSpace(b[i].Name) ||
			strings.TrimSpace(a[i].Description) != strings.TrimSpace(b[i].Description) {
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

	var existing *qqrobot.PanelRecord
	cursor := ""
	for page := 0; page < maxQQPanelListPages; page++ {
		var resp *qqrobot.PanelPage
		err := c.withAuthRetry(ctx, func() error {
			resp = nil
			var callErr error
			resp, callErr = c.robotClient.ListPanels(ctx, qqCommandPanelScope, cursor, 50)
			if resp != nil {
				return nil
			}
			return callErr
		})
		if err != nil {
			return fmt.Errorf("list command panels: %w", err)
		}
		if resp == nil {
			break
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
		var created *qqrobot.CreatePanelResult
		req := qqrobot.CreatePanelRequest{
			Scope:      qqCommandPanelScope,
			TargetType: qqCommandPanelTarget,
			Panel: qqrobot.Panel{
				Items:   items,
				Remark:  qqCommandPanelRemark,
				Version: 1,
			},
		}
		var createErr error
		retryErr := c.withAuthRetry(ctx, func() error {
			created = nil
			var callErr error
			created, callErr = c.robotClient.CreatePanel(ctx, req)
			createErr = callErr
			if created != nil {
				return nil
			}
			return callErr
		})
		if retryErr != nil {
			return fmt.Errorf("create command panel: %w", retryErr)
		}
		if createErr != nil {
			return fmt.Errorf("create command panel: %w", createErr)
		}
		createdID := ""
		if created != nil {
			createdID = created.ID
		}
		c.logf("qqbot[%s]: created c2c command panel (id=%s, commands=%d)", c.id, createdID, len(items))
		return nil
	}

	if qqPanelItemsEqual(existing.Panel.Items, items) {
		c.logf("qqbot[%s]: c2c command panel up to date (id=%s, commands=%d)", c.id, existing.ID, len(items))
		return nil
	}

	nextVersion := max(existing.Version, existing.Panel.Version) + 1
	if nextVersion < 1 {
		nextVersion = 1
	}
	updatePanel := qqrobot.Panel{
		Items:   items,
		Remark:  qqCommandPanelRemark,
		Version: nextVersion,
	}
	var res *qqrobot.VersionResult
	var updateErr error
	retryErr := c.withAuthRetry(ctx, func() error {
		res = nil
		var callErr error
		res, callErr = c.robotClient.UpdatePanel(ctx, existing.ID, updatePanel)
		updateErr = callErr
		if res != nil {
			return nil
		}
		return callErr
	})
	if retryErr != nil {
		return fmt.Errorf("update command panel %q: %w", existing.ID, retryErr)
	}
	if updateErr != nil {
		return fmt.Errorf("update command panel %q: %w", existing.ID, updateErr)
	}
	c.logf("qqbot[%s]: updated c2c command panel (id=%s, version=%d, commands=%d)", c.id, existing.ID, nextVersion, len(items))
	return nil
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
