package dingtalk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"HyperBot/service/adapter/im"
)

type apiError struct {
	HTTPStatus int
	Code       string
	Message    string
}

func (e *apiError) Error() string {
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = http.StatusText(e.HTTPStatus)
	}
	if e.Code != "" {
		return fmt.Sprintf("dingtalk api error (HTTP %d, code=%s): %s", e.HTTPStatus, e.Code, msg)
	}
	return fmt.Sprintf("dingtalk api error (HTTP %d): %s", e.HTTPStatus, msg)
}

func isFatalAuthError(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) {
		return false
	}
	if ae.HTTPStatus == http.StatusUnauthorized || ae.HTTPStatus == http.StatusForbidden {
		return true
	}
	code := strings.ToLower(strings.TrimSpace(ae.Code))
	return strings.Contains(code, "invalidclient") ||
		strings.Contains(code, "invalidauthentication") ||
		strings.Contains(code, "authenticationfailed") ||
		strings.Contains(code, "unauthorized")
}

func isUnauthorizedError(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.HTTPStatus == http.StatusUnauthorized
}

func isTokenExpiredOAPICode(code int) bool {
	return code == 40014 || code == 41001 || code == 42001
}

func (c *Channel) decodeOpenAPIResponse(resp *http.Response, out any) error {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return c.redactErr(fmt.Errorf("read response: %w", err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errEnv struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &errEnv)
		msg := c.redactSecret(strings.TrimSpace(errEnv.Message))
		if msg == "" {
			msg = c.redactSecret(strings.TrimSpace(string(raw)))
			if len(msg) > 256 {
				msg = msg[:256]
			}
		}
		return &apiError{
			HTTPStatus: resp.StatusCode,
			Code:       strings.TrimSpace(errEnv.Code),
			Message:    msg,
		}
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return c.redactErr(fmt.Errorf("decode dingtalk response: %w", err))
		}
	}
	return nil
}

func (c *Channel) getAccessToken(ctx context.Context) (string, error) {
	now := c.now()
	c.tokenMu.Lock()
	if c.accessToken != "" && now.Before(c.tokenExpiresAt) {
		tok := c.accessToken
		c.tokenMu.Unlock()
		return tok, nil
	}
	c.tokenMu.Unlock()

	payload, err := json.Marshal(map[string]string{
		"appKey":    c.clientID,
		"appSecret": c.clientSecret,
	})
	if err != nil {
		return "", fmt.Errorf("marshal accessToken request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+"/v1.0/oauth2/accessToken", bytes.NewReader(payload))
	if err != nil {
		return "", c.redactErr(fmt.Errorf("build accessToken request: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", c.redactErr(fmt.Errorf("request accessToken: %w", err))
	}
	var res struct {
		AccessToken string `json:"accessToken"`
		ExpireIn    int64  `json:"expireIn"`
	}
	if err := c.decodeOpenAPIResponse(resp, &res); err != nil {
		return "", err
	}
	tok := strings.TrimSpace(res.AccessToken)
	if tok == "" {
		return "", fmt.Errorf("dingtalk accessToken response returned empty token")
	}
	ttl := time.Duration(res.ExpireIn)*time.Second - tokenRefreshMargin
	if ttl < 10*time.Second {
		ttl = 10 * time.Second
	}

	c.tokenMu.Lock()
	c.accessToken = tok
	c.tokenExpiresAt = c.now().Add(ttl)
	c.tokenMu.Unlock()
	return tok, nil
}

func (c *Channel) invalidateAccessToken(stale string) {
	c.tokenMu.Lock()
	if c.accessToken == stale {
		c.accessToken = ""
		c.tokenExpiresAt = time.Time{}
	}
	c.tokenMu.Unlock()
}

func (c *Channel) doOpenAPIJSON(ctx context.Context, path string, reqBody any, out any) error {
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.getAccessToken(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+path, bytes.NewReader(payload))
		if err != nil {
			return c.redactErr(fmt.Errorf("build request %s: %w", path, err))
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("x-acs-dingtalk-access-token", tok)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return c.redactErr(fmt.Errorf("request %s: %w", path, err))
		}
		err = c.decodeOpenAPIResponse(resp, out)
		if err == nil {
			return nil
		}
		if attempt == 0 && isUnauthorizedError(err) {
			c.invalidateAccessToken(tok)
			continue
		}
		return err
	}
	return nil
}

func (c *Channel) isAllowedWebhookURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if c.customBaseURL {
		return u.Scheme == "http" || u.Scheme == "https"
	}
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && (host == "oapi.dingtalk.com" || strings.HasSuffix(host, ".dingtalk.com"))
}

func (c *Channel) cacheSessionWebhook(key webhookKey, entry sessionWebhookEntry) {
	entry.URL = strings.TrimSpace(entry.URL)
	if entry.URL == "" || !c.isAllowedWebhookURL(entry.URL) {
		return
	}
	now := c.now()
	if !entry.ExpiresAt.IsZero() && !now.Before(entry.ExpiresAt) {
		return
	}

	c.webhookMu.Lock()
	defer c.webhookMu.Unlock()
	if _, exists := c.sessionWebhooks[key]; !exists && len(c.sessionWebhooks) >= c.maxSessionWebhooks {
		var oldestKey webhookKey
		var oldestExp time.Time
		first := true
		for k, v := range c.sessionWebhooks {
			if first || v.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.ExpiresAt
				first = false
			}
		}
		if !first {
			delete(c.sessionWebhooks, oldestKey)
		}
	}
	c.sessionWebhooks[key] = entry
}

func (c *Channel) lookupSessionWebhook(key webhookKey) (string, bool) {
	now := c.now()
	c.webhookMu.RLock()
	entry, ok := c.sessionWebhooks[key]
	c.webhookMu.RUnlock()
	if !ok || entry.URL == "" {
		return "", false
	}
	if !entry.ExpiresAt.IsZero() && !now.Before(entry.ExpiresAt.Add(-webhookExpiryMargin)) {
		c.evictSessionWebhook(key, entry.URL)
		return "", false
	}
	return entry.URL, true
}

func (c *Channel) evictSessionWebhook(key webhookKey, urlMatch string) {
	c.webhookMu.Lock()
	if cur, ok := c.sessionWebhooks[key]; ok && cur.URL == urlMatch {
		delete(c.sessionWebhooks, key)
	}
	c.webhookMu.Unlock()
}

func (c *Channel) sendViaSessionWebhook(ctx context.Context, webhookURL, title, markdown string) error {
	payload, err := json.Marshal(map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"title": title,
			"text":  markdown,
		},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(payload))
	if err != nil {
		return c.redactErr(fmt.Errorf("build sessionWebhook request: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return c.redactErr(fmt.Errorf("request sessionWebhook: %w", err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return c.redactErr(fmt.Errorf("read sessionWebhook response: %w", err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &apiError{HTTPStatus: resp.StatusCode, Message: c.redactSecret(strings.TrimSpace(string(raw)))}
	}
	var env struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if json.Unmarshal(raw, &env) == nil && env.ErrCode != 0 {
		return fmt.Errorf("dingtalk sessionWebhook error (errcode=%d): %s", env.ErrCode, c.redactSecret(env.ErrMsg))
	}
	return nil
}

func (c *Channel) sendOpenAPIMessage(ctx context.Context, chatType, peerID, msgKey string, msgParam map[string]any) (string, error) {
	paramBytes, err := json.Marshal(msgParam)
	if err != nil {
		return "", fmt.Errorf("marshal msgParam: %w", err)
	}
	var path string
	body := map[string]any{
		"robotCode": c.robotCode,
		"msgKey":    msgKey,
		"msgParam":  string(paramBytes),
	}
	if chatType == im.ChatTypeGroup {
		path = "/v1.0/robot/groupMessages/send"
		body["openConversationId"] = peerID
	} else {
		path = "/v1.0/robot/oToMessages/batchSend"
		body["userIds"] = []string{peerID}
	}
	var res struct {
		ProcessQueryKey string `json:"processQueryKey"`
	}
	if err := c.doOpenAPIJSON(ctx, path, body, &res); err != nil {
		return "", err
	}
	return strings.TrimSpace(res.ProcessQueryKey), nil
}

func resolveDingTalkUploadType(filePath, mediaType string) string {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "file" || mediaType == "voice" || mediaType == "video" {
		return "file"
	}
	if mediaType == "image" {
		return "image"
	}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".bmp":
		return "image"
	default:
		return "file"
	}
}

func (c *Channel) uploadMedia(ctx context.Context, filePath, dtType string) (string, error) {
	baseName := filepath.Base(filePath)
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.getAccessToken(ctx)
		if err != nil {
			return "", err
		}
		f, err := os.Open(filePath)
		if err != nil {
			return "", fmt.Errorf("open media file: %w", err)
		}

		pr, pw := io.Pipe()
		mw := multipart.NewWriter(pw)
		go func() {
			defer f.Close()
			if err := mw.WriteField("type", dtType); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			part, err := mw.CreateFormFile("media", baseName)
			if err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			if _, err := io.Copy(part, f); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
			_ = pw.CloseWithError(mw.Close())
		}()

		uploadURL := fmt.Sprintf("%s/media/upload?access_token=%s&type=%s", c.oapiBaseURL, url.QueryEscape(tok), url.QueryEscape(dtType))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, pr)
		if err != nil {
			_ = pr.Close()
			return "", c.redactErr(fmt.Errorf("build media upload request: %w", err))
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())

		resp, err := c.httpClient.Do(req)
		if err != nil {
			_ = pr.Close()
			return "", c.redactErr(fmt.Errorf("upload media: %w", err))
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return "", c.redactErr(fmt.Errorf("read media upload response: %w", readErr))
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.invalidateAccessToken(tok)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", &apiError{HTTPStatus: resp.StatusCode, Message: c.redactSecret(strings.TrimSpace(string(raw)))}
		}
		var env struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
			MediaID string `json:"media_id"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return "", c.redactErr(fmt.Errorf("decode media upload response: %w", err))
		}
		if env.ErrCode != 0 {
			if attempt == 0 && isTokenExpiredOAPICode(env.ErrCode) {
				c.invalidateAccessToken(tok)
				continue
			}
			return "", fmt.Errorf("dingtalk media upload error (errcode=%d): %s", env.ErrCode, c.redactSecret(env.ErrMsg))
		}
		mediaID := strings.TrimSpace(env.MediaID)
		if mediaID == "" {
			return "", fmt.Errorf("dingtalk media upload returned empty media_id")
		}
		return mediaID, nil
	}
	return "", fmt.Errorf("dingtalk media upload failed after token refresh")
}

func (c *Channel) sendMedia(ctx context.Context, chatType, peerID, filePath, mediaType string) (string, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return "", fmt.Errorf("stat media file: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("media path is a directory: %s", filePath)
	}
	if info.Size() <= 0 {
		return "", fmt.Errorf("media file is empty: %s", filePath)
	}
	if info.Size() > MaxMediaBytes {
		return "", fmt.Errorf("media file exceeds 20 MiB limit: %s (%d bytes)", filePath, info.Size())
	}

	dtType := resolveDingTalkUploadType(filePath, mediaType)
	mediaID, err := c.uploadMedia(ctx, filePath, dtType)
	if err != nil {
		return "", err
	}
	baseName := filepath.Base(filePath)
	fileExt := strings.TrimPrefix(strings.ToLower(filepath.Ext(baseName)), ".")
	if fileExt == "" {
		fileExt = "bin"
	}

	if dtType == "image" {
		pqk, err := c.sendOpenAPIMessage(ctx, chatType, peerID, "sampleImageMsg", map[string]any{
			"photoURL": mediaID,
		})
		if err == nil {
			return pqk, nil
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.HTTPStatus != http.StatusBadRequest {
			return "", err
		}
		c.logf("dingtalk[%s]: sampleImageMsg rejected (%v), falling back to sampleFile", c.id, err)
		fileMediaID, upErr := c.uploadMedia(ctx, filePath, "file")
		if upErr != nil {
			return "", upErr
		}
		mediaID = fileMediaID
	}

	return c.sendOpenAPIMessage(ctx, chatType, peerID, "sampleFile", map[string]any{
		"mediaId":  mediaID,
		"fileName": baseName,
		"fileType": fileExt,
	})
}

func markdownTitle(text string) string {
	for _, line := range strings.Split(text, "\n") {
		s := strings.TrimSpace(line)
		s = strings.TrimLeft(s, "#>-*` ")
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		runes := []rune(s)
		if len(runes) > 40 {
			s = string(runes[:40])
		}
		return s
	}
	return "HyperBot"
}

func splitTextChunks(text string, maxRunes int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	runes := []rune(text)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return []string{text}
	}
	var chunks []string
	remaining := runes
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

// SendC2C 向钉钉单聊发送附件（OpenAPI）和/或 Markdown 文本（优先未过期的 sessionWebhook，失败或缺失回退 OpenAPI）。
func (c *Channel) SendC2C(ctx context.Context, msg im.OutboundMessage) (im.SendResult, error) {
	return c.send(ctx, im.ChatTypeC2C, msg)
}

// SendGroup 向钉钉群聊发送附件（OpenAPI）和/或 Markdown 文本（优先未过期的 sessionWebhook，失败或缺失回退 OpenAPI）。
func (c *Channel) SendGroup(ctx context.Context, msg im.OutboundMessage) (im.SendResult, error) {
	return c.send(ctx, im.ChatTypeGroup, msg)
}

func (c *Channel) send(ctx context.Context, chatType string, msg im.OutboundMessage) (im.SendResult, error) {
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
		pqk, err := c.sendMedia(ctx, chatType, peerID, filePath, msg.MediaType)
		if err != nil {
			return im.SendResult{}, err
		}
		result.MessageID = pqk
		result.MediaRefID = pqk
		result.RefID = pqk
	}

	key := webhookKey{chatType: chatType, peerID: peerID}
	for _, chunk := range splitTextChunks(text, DefaultChunkRunes) {
		title := markdownTitle(chunk)
		sentViaWebhook := false
		if whURL, ok := c.lookupSessionWebhook(key); ok {
			if err := c.sendViaSessionWebhook(ctx, whURL, title, chunk); err == nil {
				sentViaWebhook = true
			} else {
				c.logf("dingtalk[%s]: sessionWebhook send failed (%v), falling back to OpenAPI", c.id, err)
				c.evictSessionWebhook(key, whURL)
			}
		}
		if !sentViaWebhook {
			pqk, err := c.sendOpenAPIMessage(ctx, chatType, peerID, "sampleMarkdown", map[string]any{
				"title": title,
				"text":  chunk,
			})
			if pqk != "" {
				result.MessageID = pqk
				result.RefID = pqk
			}
			if err != nil {
				return result, err
			}
		}
	}
	return result, nil
}

// FetchAttachment 实现 im.AttachmentFetcher，用 downloadCode 换取临时下载链并打开响应流。
func (c *Channel) FetchAttachment(ctx context.Context, att im.InboundAttachment) (io.ReadCloser, int64, error) {
	code := strings.TrimSpace(att.FileID)
	if code == "" {
		return nil, 0, fmt.Errorf("dingtalk attachment missing downloadCode: %w", im.ErrPermanentDownload)
	}
	var dlResp struct {
		DownloadURL string `json:"downloadUrl"`
	}
	if err := c.doOpenAPIJSON(ctx, "/v1.0/robot/messageFiles/download", map[string]string{
		"robotCode":    c.robotCode,
		"downloadCode": code,
	}, &dlResp); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.HTTPStatus >= 400 && ae.HTTPStatus < 500 && ae.HTTPStatus != http.StatusTooManyRequests {
			return nil, 0, fmt.Errorf("%v: %w", err, im.ErrPermanentDownload)
		}
		return nil, 0, err
	}
	dlURL := strings.TrimSpace(dlResp.DownloadURL)
	if dlURL == "" {
		return nil, 0, fmt.Errorf("dingtalk messageFiles/download returned empty downloadUrl: %w", im.ErrPermanentDownload)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return nil, 0, c.redactErr(fmt.Errorf("build dingtalk file request: %w", err))
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, c.redactErr(fmt.Errorf("download dingtalk file: %w", err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		msg := fmt.Sprintf("dingtalk file download failed: HTTP %d", resp.StatusCode)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return nil, 0, fmt.Errorf("%s: %w", msg, im.ErrPermanentDownload)
		}
		return nil, 0, errors.New(msg)
	}
	return resp.Body, resp.ContentLength, nil
}
