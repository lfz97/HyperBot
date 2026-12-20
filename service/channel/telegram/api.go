package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"HyperBot/service/gateway/im"
)

type apiError struct {
	HTTPStatus  int
	ErrorCode   int
	Description string
	RetryAfter  int
}

func (e *apiError) Error() string {
	desc := strings.TrimSpace(e.Description)
	if desc == "" {
		desc = http.StatusText(e.HTTPStatus)
	}
	if e.ErrorCode != 0 {
		return fmt.Sprintf("telegram api error (HTTP %d, code=%d): %s", e.HTTPStatus, e.ErrorCode, desc)
	}
	return fmt.Sprintf("telegram api error (HTTP %d): %s", e.HTTPStatus, desc)
}

func isParseEntityError(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) || ae.HTTPStatus != http.StatusBadRequest {
		return false
	}
	desc := strings.ToLower(ae.Description)
	return strings.Contains(desc, "parse entities") ||
		strings.Contains(desc, "can't find end") ||
		strings.Contains(desc, "unsupported start tag") ||
		strings.Contains(desc, "unexpected end tag")
}

type tgResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Parameters  *struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

type tgUser struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
}

type tgChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type tgPhotoSize struct {
	FileID   string `json:"file_id"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int64  `json:"file_size"`
}

type tgDocument struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type tgVoice struct {
	FileID   string `json:"file_id"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type tgAudio struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type tgVideo struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type tgAnimation struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type tgVideoNote struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size"`
}

type tgSticker struct {
	FileID     string `json:"file_id"`
	IsAnimated bool   `json:"is_animated"`
	IsVideo    bool   `json:"is_video"`
	FileSize   int64  `json:"file_size"`
}

type tgTextQuote struct {
	Text string `json:"text"`
}

type tgMessage struct {
	MessageID      int64         `json:"message_id"`
	Date           int64         `json:"date"`
	From           *tgUser       `json:"from"`
	Chat           tgChat        `json:"chat"`
	Text           string        `json:"text"`
	Caption        string        `json:"caption"`
	ReplyToMessage *tgMessage    `json:"reply_to_message"`
	Quote          *tgTextQuote  `json:"quote"`
	Photo          []tgPhotoSize `json:"photo"`
	Document       *tgDocument   `json:"document"`
	Voice          *tgVoice      `json:"voice"`
	Audio          *tgAudio      `json:"audio"`
	Video          *tgVideo      `json:"video"`
	Animation      *tgAnimation  `json:"animation"`
	VideoNote      *tgVideoNote  `json:"video_note"`
	Sticker        *tgSticker    `json:"sticker"`
}

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

type tgFile struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size"`
	FilePath string `json:"file_path"`
}

type tgBotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

func (c *Channel) apiURL(method string) string {
	return c.baseURL + "/bot" + c.botToken + "/" + method
}

func (c *Channel) fileURL(filePath string) string {
	return c.baseURL + "/file/bot" + c.botToken + "/" + strings.TrimLeft(filePath, "/")
}

func (c *Channel) decodeAPIResponse(resp *http.Response, out any) error {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return c.redactErr(fmt.Errorf("read response: %w", err))
	}
	var env tgResponse
	decErr := json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || (decErr == nil && !env.OK) {
		ae := &apiError{
			HTTPStatus:  resp.StatusCode,
			ErrorCode:   env.ErrorCode,
			Description: c.redactToken(env.Description),
		}
		if env.Parameters != nil {
			ae.RetryAfter = env.Parameters.RetryAfter
		}
		if ae.Description == "" {
			snippet := strings.TrimSpace(c.redactToken(string(raw)))
			if len(snippet) > 256 {
				snippet = snippet[:256]
			}
			ae.Description = snippet
		}
		return ae
	}
	if decErr != nil {
		return c.redactErr(fmt.Errorf("decode telegram response: %w", decErr))
	}
	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return c.redactErr(fmt.Errorf("decode telegram result: %w", err))
		}
	}
	return nil
}

func (c *Channel) doJSON(ctx context.Context, method string, reqBody any, out any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		payload, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal %s: %w", method, err)
		}
		bodyReader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL(method), bodyReader)
	if err != nil {
		return c.redactErr(fmt.Errorf("build request %s: %w", method, err))
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return c.redactErr(fmt.Errorf("request %s: %w", method, err))
	}
	return c.decodeAPIResponse(resp, out)
}

func (c *Channel) getMe(ctx context.Context) (*tgUser, error) {
	var u tgUser
	if err := c.doJSON(ctx, "getMe", nil, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

func (c *Channel) deleteWebhook(ctx context.Context, dropPending bool) error {
	return c.doJSON(ctx, "deleteWebhook", map[string]any{
		"drop_pending_updates": dropPending,
	}, nil)
}

func (c *Channel) getUpdates(ctx context.Context, offset int64, timeout int) ([]tgUpdate, error) {
	var updates []tgUpdate
	err := c.doJSON(ctx, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         timeout,
		"allowed_updates": []string{"message"},
	}, &updates)
	if err != nil {
		return nil, err
	}
	return updates, nil
}

func (c *Channel) getFile(ctx context.Context, fileID string) (*tgFile, error) {
	var f tgFile
	if err := c.doJSON(ctx, "getFile", map[string]any{"file_id": fileID}, &f); err != nil {
		return nil, err
	}
	if strings.TrimSpace(f.FilePath) == "" {
		return nil, fmt.Errorf("telegram getFile returned empty file_path")
	}
	return &f, nil
}

func resolveTelegramMediaEndpoint(filePath, mediaType string) (method, field string) {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image":
		return "sendPhoto", "photo"
	case "video":
		return "sendVideo", "video"
	case "voice":
		return "sendVoice", "voice"
	case "file":
		return "sendDocument", "document"
	}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".png", ".jpg", ".jpeg", ".webp":
		return "sendPhoto", "photo"
	case ".mp4", ".mov":
		return "sendVideo", "video"
	case ".ogg", ".oga", ".opus":
		return "sendVoice", "voice"
	case ".mp3", ".m4a", ".wav":
		return "sendAudio", "audio"
	default:
		return "sendDocument", "document"
	}
}

func (c *Channel) uploadMultipart(
	ctx context.Context,
	method string,
	field string,
	peerID string,
	filePath string,
	caption string,
	parseMode string,
) (*tgMessage, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open media file: %w", err)
	}
	defer f.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		defer pw.Close()
		if err := mw.WriteField("chat_id", peerID); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if caption != "" {
			if err := mw.WriteField("caption", caption); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			if parseMode != "" {
				if err := mw.WriteField("parse_mode", parseMode); err != nil {
					_ = pw.CloseWithError(err)
					return
				}
			}
		}
		part, err := mw.CreateFormFile(field, filepath.Base(filePath))
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, f); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if err := mw.Close(); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL(method), pr)
	if err != nil {
		_ = pr.Close()
		return nil, c.redactErr(fmt.Errorf("build %s request: %w", method, err))
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		_ = pr.Close()
		return nil, c.redactErr(fmt.Errorf("request %s: %w", method, err))
	}
	var sent tgMessage
	if err := c.decodeAPIResponse(resp, &sent); err != nil {
		return nil, err
	}
	return &sent, nil
}

func (c *Channel) sendMedia(ctx context.Context, peerID, filePath, mediaType, caption, parseMode string) (*tgMessage, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return nil, fmt.Errorf("stat media file: %w", err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("media path is a directory: %s", filePath)
	}
	if info.Size() <= 0 {
		return nil, fmt.Errorf("media file is empty: %s", filePath)
	}

	method, field := resolveTelegramMediaEndpoint(filePath, mediaType)
	sent, err := c.uploadMultipart(ctx, method, field, peerID, filePath, caption, parseMode)
	if err == nil {
		return sent, nil
	}
	if parseMode != "" && isParseEntityError(err) {
		c.logf("telegram[%s]: caption HTML rejected (%v), falling back to plain caption", c.id, err)
		return c.uploadMultipart(ctx, method, field, peerID, filePath, caption, "")
	}
	var ae *apiError
	if method == "sendPhoto" && errors.As(err, &ae) && ae.HTTPStatus == http.StatusBadRequest {
		c.logf("telegram[%s]: sendPhoto rejected (%v), falling back to sendDocument", c.id, err)
		sent, docErr := c.uploadMultipart(ctx, "sendDocument", "document", peerID, filePath, caption, parseMode)
		if docErr != nil && parseMode != "" && isParseEntityError(docErr) {
			return c.uploadMultipart(ctx, "sendDocument", "document", peerID, filePath, caption, "")
		}
		return sent, docErr
	}
	return nil, err
}

func (c *Channel) sendTextChunk(ctx context.Context, peerID, chunk string) (*tgMessage, error) {
	htmlText := markdownToTelegramHTML(chunk)
	if utf16Len(htmlText) <= MaxMessageUTF16Units {
		var sent tgMessage
		err := c.doJSON(ctx, "sendMessage", map[string]any{
			"chat_id":    peerID,
			"text":       htmlText,
			"parse_mode": "HTML",
		}, &sent)
		if err == nil {
			return &sent, nil
		}
		if !isParseEntityError(err) {
			return nil, err
		}
		c.logf("telegram[%s]: HTML message rejected (%v), falling back to plain text", c.id, err)
	}

	var last *tgMessage
	for _, plain := range splitUTF16Chunks(chunk, MaxMessageUTF16Units) {
		var sent tgMessage
		if err := c.doJSON(ctx, "sendMessage", map[string]any{
			"chat_id": peerID,
			"text":    plain,
		}, &sent); err != nil {
			return last, err
		}
		copied := sent
		last = &copied
	}
	return last, nil
}

// Send 向 Telegram 单聊目标发送 Markdown（转 HTML，解析失败降级纯文本）和/或流式本地富媒体附件。
func (c *Channel) Send(ctx context.Context, msg im.OutboundMessage) (im.SendResult, error) {
	chatType := strings.TrimSpace(msg.ChatType)
	if chatType != "" && chatType != im.ChatTypeC2C {
		return im.SendResult{}, fmt.Errorf("telegram currently supports c2c only, got %q", chatType)
	}
	peerID := strings.TrimSpace(msg.PeerID)
	if peerID == "" {
		return im.SendResult{}, fmt.Errorf("peer_id is required")
	}
	text := strings.TrimSpace(msg.Text)
	filePath := strings.TrimSpace(msg.FilePath)
	if text == "" && filePath == "" {
		return im.SendResult{}, fmt.Errorf("outbound message requires text or file_path")
	}

	var result im.SendResult
	if filePath != "" {
		caption := ""
		parseMode := ""
		if text != "" {
			htmlCaption := markdownToTelegramHTML(text)
			if utf16Len(htmlCaption) <= MaxCaptionUTF16Units {
				caption = htmlCaption
				parseMode = "HTML"
				text = ""
			} else if utf16Len(text) <= MaxCaptionUTF16Units {
				caption = text
				text = ""
			}
		}
		sent, err := c.sendMedia(ctx, peerID, filePath, msg.MediaType, caption, parseMode)
		if err != nil {
			return im.SendResult{}, err
		}
		sentID := strconv.FormatInt(sent.MessageID, 10)
		result.MessageID = sentID
		result.MediaRefID = sentID
		result.RefID = sentID
	}

	for _, chunk := range splitTextChunks(text, DefaultChunkRunes) {
		sent, err := c.sendTextChunk(ctx, peerID, chunk)
		if sent != nil {
			sentID := strconv.FormatInt(sent.MessageID, 10)
			result.MessageID = sentID
			result.RefID = sentID
		}
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

// NotifyTyping 向 Telegram 单聊用户发送 typing 状态（sendChatAction）。
func (c *Channel) NotifyTyping(ctx context.Context, peerID, _ string, _ int) error {
	peerID = strings.TrimSpace(peerID)
	if peerID == "" {
		return nil
	}
	return c.doJSON(ctx, "sendChatAction", map[string]any{
		"chat_id": peerID,
		"action":  "typing",
	}, nil)
}

var tgCommandNamePattern = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

func buildTelegramCommands(commands []im.Command) []tgBotCommand {
	out := make([]tgBotCommand, 0, len(commands))
	for _, cmd := range commands {
		name := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(cmd.Command), "/"))
		if !tgCommandNamePattern.MatchString(name) {
			continue
		}
		desc := strings.TrimSpace(cmd.Description)
		if desc == "" {
			desc = name
		}
		if runes := []rune(desc); len(runes) > 256 {
			desc = string(runes[:256])
		}
		out = append(out, tgBotCommand{Command: name, Description: desc})
		if len(out) >= 100 {
			break
		}
	}
	return out
}

// SyncCommands 将网关内置斜杠指令同步到 Telegram 快捷命令菜单（setMyCommands）。
func (c *Channel) SyncCommands(ctx context.Context, commands []im.Command) error {
	cmds := buildTelegramCommands(commands)
	if len(cmds) == 0 {
		return nil
	}
	return c.doJSON(ctx, "setMyCommands", map[string]any{"commands": cmds}, nil)
}

// FetchAttachment 实现 im.AttachmentFetcher，通过 Telegram getFile 两阶段获取并打开文件下载流。
func (c *Channel) FetchAttachment(ctx context.Context, att im.InboundAttachment) (io.ReadCloser, int64, error) {
	fileID := strings.TrimSpace(att.FileID)
	if fileID == "" {
		return nil, 0, fmt.Errorf("telegram attachment missing file_id: %w", im.ErrPermanentDownload)
	}
	f, err := c.getFile(ctx, fileID)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.HTTPStatus >= 400 && ae.HTTPStatus < 500 && ae.HTTPStatus != http.StatusTooManyRequests {
			return nil, 0, fmt.Errorf("%v: %w", err, im.ErrPermanentDownload)
		}
		return nil, 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.fileURL(f.FilePath), nil)
	if err != nil {
		return nil, 0, c.redactErr(fmt.Errorf("build telegram file request: %w", err))
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, c.redactErr(fmt.Errorf("download telegram file: %w", err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		msg := fmt.Sprintf("telegram file download failed: HTTP %d", resp.StatusCode)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return nil, 0, fmt.Errorf("%s: %w", msg, im.ErrPermanentDownload)
		}
		return nil, 0, errors.New(msg)
	}
	return resp.Body, resp.ContentLength, nil
}
