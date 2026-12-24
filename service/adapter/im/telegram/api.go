package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"HyperBot/service/adapter/im"
	tgbot "github.com/go-telegram/bot"
	tgmodels "github.com/go-telegram/bot/models"
)

func isParseEntityError(err error) bool {
	if !errors.Is(err, tgbot.ErrorBadRequest) {
		return false
	}
	desc := strings.ToLower(err.Error())
	return strings.Contains(desc, "parse entities") ||
		strings.Contains(desc, "can't find end") ||
		strings.Contains(desc, "unsupported start tag") ||
		strings.Contains(desc, "unexpected end tag")
}

func isPermanentTelegramAPIError(err error) bool {
	return errors.Is(err, tgbot.ErrorBadRequest) ||
		errors.Is(err, tgbot.ErrorForbidden) ||
		errors.Is(err, tgbot.ErrorUnauthorized) ||
		errors.Is(err, tgbot.ErrorNotFound) ||
		errors.Is(err, tgbot.ErrorConflict)
}

func resolveTelegramMediaEndpoint(filePath, mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image":
		return "sendPhoto"
	case "video":
		return "sendVideo"
	case "voice":
		return "sendVoice"
	case "file":
		return "sendDocument"
	}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".png", ".jpg", ".jpeg", ".webp":
		return "sendPhoto"
	case ".mp4", ".mov":
		return "sendVideo"
	case ".ogg", ".oga", ".opus":
		return "sendVoice"
	case ".mp3", ".m4a", ".wav":
		return "sendAudio"
	default:
		return "sendDocument"
	}
}

func (c *Channel) sendMediaOnce(
	ctx context.Context,
	method string,
	peerID string,
	filePath string,
	caption string,
	parseMode tgmodels.ParseMode,
) (*tgmodels.Message, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open media file: %w", err)
	}
	defer f.Close()

	upload := &tgmodels.InputFileUpload{
		Filename: filepath.Base(filePath),
		Data:     f,
	}
	switch method {
	case "sendPhoto":
		return c.bot.SendPhoto(ctx, &tgbot.SendPhotoParams{
			ChatID:    peerID,
			Photo:     upload,
			Caption:   caption,
			ParseMode: parseMode,
		})
	case "sendVideo":
		return c.bot.SendVideo(ctx, &tgbot.SendVideoParams{
			ChatID:    peerID,
			Video:     upload,
			Caption:   caption,
			ParseMode: parseMode,
		})
	case "sendVoice":
		return c.bot.SendVoice(ctx, &tgbot.SendVoiceParams{
			ChatID:    peerID,
			Voice:     upload,
			Caption:   caption,
			ParseMode: parseMode,
		})
	case "sendAudio":
		return c.bot.SendAudio(ctx, &tgbot.SendAudioParams{
			ChatID:    peerID,
			Audio:     upload,
			Caption:   caption,
			ParseMode: parseMode,
		})
	default:
		return c.bot.SendDocument(ctx, &tgbot.SendDocumentParams{
			ChatID:    peerID,
			Document:  upload,
			Caption:   caption,
			ParseMode: parseMode,
		})
	}
}

func (c *Channel) sendMedia(ctx context.Context, peerID, filePath, mediaType, caption string, parseMode tgmodels.ParseMode) (*tgmodels.Message, error) {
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

	method := resolveTelegramMediaEndpoint(filePath, mediaType)
	sent, err := c.sendMediaOnce(ctx, method, peerID, filePath, caption, parseMode)
	if err == nil {
		return sent, nil
	}
	if parseMode != "" && isParseEntityError(err) {
		c.logf("telegram[%s]: caption HTML rejected (%v), falling back to plain caption", c.id, c.redactErr(err))
		sent, plainErr := c.sendMediaOnce(ctx, method, peerID, filePath, caption, "")
		return sent, c.redactErr(plainErr)
	}
	if method == "sendPhoto" && errors.Is(err, tgbot.ErrorBadRequest) {
		c.logf("telegram[%s]: sendPhoto rejected (%v), falling back to sendDocument", c.id, c.redactErr(err))
		sent, docErr := c.sendMediaOnce(ctx, "sendDocument", peerID, filePath, caption, parseMode)
		if docErr != nil && parseMode != "" && isParseEntityError(docErr) {
			sent, docErr = c.sendMediaOnce(ctx, "sendDocument", peerID, filePath, caption, "")
		}
		return sent, c.redactErr(docErr)
	}
	return nil, c.redactErr(err)
}

func (c *Channel) sendTextChunk(ctx context.Context, peerID, chunk string) (*tgmodels.Message, error) {
	htmlText := markdownToTelegramHTML(chunk)
	if utf16Len(htmlText) <= MaxMessageUTF16Units {
		sent, err := c.bot.SendMessage(ctx, &tgbot.SendMessageParams{
			ChatID:    peerID,
			Text:      htmlText,
			ParseMode: tgmodels.ParseModeHTML,
		})
		if err == nil {
			return sent, nil
		}
		if !isParseEntityError(err) {
			return nil, c.redactErr(err)
		}
		c.logf("telegram[%s]: HTML message rejected (%v), falling back to plain text", c.id, c.redactErr(err))
	}

	var last *tgmodels.Message
	for _, plain := range splitUTF16Chunks(chunk, MaxMessageUTF16Units) {
		sent, err := c.bot.SendMessage(ctx, &tgbot.SendMessageParams{
			ChatID: peerID,
			Text:   plain,
		})
		if err != nil {
			return last, c.redactErr(err)
		}
		last = sent
	}
	return last, nil
}

// SendC2C 向 Telegram 单聊目标发送 Markdown（转 HTML，解析失败降级纯文本）和/或本地富媒体附件。
func (c *Channel) SendC2C(ctx context.Context, msg im.OutboundMessage) (im.SendResult, error) {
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
		var parseMode tgmodels.ParseMode
		if text != "" {
			htmlCaption := markdownToTelegramHTML(text)
			if utf16Len(htmlCaption) <= MaxCaptionUTF16Units {
				caption = htmlCaption
				parseMode = tgmodels.ParseModeHTML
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
		sentID := strconv.Itoa(sent.ID)
		result.MessageID = sentID
		result.MediaRefID = sentID
		result.RefID = sentID
	}

	for _, chunk := range im.SplitTextChunks(text, DefaultChunkRunes) {
		sent, err := c.sendTextChunk(ctx, peerID, chunk)
		if sent != nil {
			sentID := strconv.Itoa(sent.ID)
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
	_, err := c.bot.SendChatAction(ctx, &tgbot.SendChatActionParams{
		ChatID: peerID,
		Action: tgmodels.ChatActionTyping,
	})
	return c.redactErr(err)
}

var tgCommandNamePattern = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

func buildTelegramCommands(commands []im.Command) []tgmodels.BotCommand {
	out := make([]tgmodels.BotCommand, 0, len(commands))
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
		out = append(out, tgmodels.BotCommand{Command: name, Description: desc})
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
	_, err := c.bot.SetMyCommands(ctx, &tgbot.SetMyCommandsParams{Commands: cmds})
	return c.redactErr(err)
}

// FetchAttachment 实现 im.AttachmentFetcher，通过 go-telegram/bot GetFile 获取并打开文件下载流。
func (c *Channel) FetchAttachment(ctx context.Context, att im.InboundAttachment) (io.ReadCloser, int64, error) {
	fileID := strings.TrimSpace(att.FileID)
	if fileID == "" {
		return nil, 0, fmt.Errorf("telegram attachment missing file_id: %w", im.ErrPermanentDownload)
	}
	f, err := c.bot.GetFile(ctx, &tgbot.GetFileParams{FileID: fileID})
	if err != nil {
		redacted := c.redactErr(err)
		if isPermanentTelegramAPIError(err) {
			return nil, 0, fmt.Errorf("%v: %w", redacted, im.ErrPermanentDownload)
		}
		return nil, 0, redacted
	}
	if f == nil || strings.TrimSpace(f.FilePath) == "" {
		return nil, 0, fmt.Errorf("telegram getFile returned empty file_path")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.bot.FileDownloadLink(f), nil)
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
