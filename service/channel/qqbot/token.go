package qqbot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// flexInt 兼容 QQ 接口同时以字符串 ("7200") 或整数 (7200) 返回 expires_in。
type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		str = strings.TrimSpace(str)
		if str == "" {
			*f = 0
			return nil
		}
		n, err := strconv.Atoi(str)
		if err != nil {
			return err
		}
		*f = flexInt(n)
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	*f = flexInt(n)
	return nil
}

type tokenResponse struct {
	AccessToken string  `json:"access_token"`
	ExpiresIn   flexInt `json:"expires_in"`
	Code        int     `json:"code"`
	ErrCode     int     `json:"err_code"`
	Message     string  `json:"message"`
}

// tokenManager 负责 QQ Bot AccessToken 的获取、内存缓存与临期自动刷新；绝不在日志或错误中泄露密钥或令牌。
type tokenManager struct {
	baseURL    string
	appID      string
	appSecret  string
	httpClient *http.Client
	now        func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

func newTokenManager(baseURL, appID, appSecret string, httpClient *http.Client) *tokenManager {
	return &tokenManager{
		baseURL:    strings.TrimRight(baseURL, "/"),
		appID:      appID,
		appSecret:  appSecret,
		httpClient: httpClient,
		now:        time.Now,
	}
}

func (tm *tokenManager) get(ctx context.Context) (string, error) {
	tm.mu.Lock()
	if tm.token != "" && tm.now().Before(tm.expiresAt) {
		tok := tm.token
		tm.mu.Unlock()
		return tok, nil
	}
	tm.mu.Unlock()

	tok, ttl, err := tm.fetch(ctx)
	if err != nil {
		return "", err
	}

	margin := 60 * time.Second
	if ttl <= margin {
		margin = ttl / 2
	}
	refreshAt := tm.now().Add(ttl - margin)

	tm.mu.Lock()
	tm.token = tok
	tm.expiresAt = refreshAt
	tm.mu.Unlock()
	return tok, nil
}

func (tm *tokenManager) invalidate(failedToken string) {
	tm.mu.Lock()
	if tm.token == failedToken {
		tm.token = ""
		tm.expiresAt = time.Time{}
	}
	tm.mu.Unlock()
}

func (tm *tokenManager) fetch(ctx context.Context) (string, time.Duration, error) {
	body, err := json.Marshal(map[string]string{
		"appId":        tm.appID,
		"clientSecret": tm.appSecret,
	})
	if err != nil {
		return "", 0, fmt.Errorf("marshal token request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tm.baseURL+"/app/getAppAccessToken", bytes.NewReader(body))
	if err != nil {
		return "", 0, fmt.Errorf("build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := tm.httpClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("request access token: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, fmt.Errorf("read token response: %w", err)
	}

	var tr tokenResponse
	if err := json.Unmarshal(raw, &tr); err != nil {
		return "", 0, fmt.Errorf("decode token response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || tr.AccessToken == "" {
		code := tr.ErrCode
		if code == 0 {
			code = tr.Code
		}
		return "", 0, fmt.Errorf("getAppAccessToken failed (HTTP %d, code=%d): %s", resp.StatusCode, code, strings.TrimSpace(tr.Message))
	}

	ttl := time.Duration(tr.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 7200 * time.Second
	}
	return tr.AccessToken, ttl, nil
}
