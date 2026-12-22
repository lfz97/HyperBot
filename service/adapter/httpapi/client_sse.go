package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/logx"
)

const (
	defaultSSELivenessTimeout = 3 * sseKeepaliveInterval // 45s：超过 3 个服务端心跳周期无任何数据即判定半开断链并重连
	sseReconnectInitDelay     = 100 * time.Millisecond
	sseReconnectMaxDelay      = 2 * time.Second
)

// WaitStreamReady 等待后台 SSE 流首次连通（主要用于测试同步）。
func (c *RemoteClient) WaitStreamReady(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-c.streamReady:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *RemoteClient) signalStreamReady() {
	c.mu.Lock()
	select {
	case <-c.streamReady:
	default:
		close(c.streamReady)
	}
	c.mu.Unlock()
}

func (c *RemoteClient) runEventLoop(ctx context.Context) {
	defer c.wg.Done()
	delay := sseReconnectInitDelay
	firstAttempt := true

	for {
		if ctx.Err() != nil {
			return
		}
		connected, err := c.consumeSSE(ctx)
		if ctx.Err() != nil {
			return
		}
		if connected {
			delay = sseReconnectInitDelay
			// 断线重连后清空水合标记，保证后续读取重新拉取最新快照，不丢失断线期间的事件。
			c.markAllUnhydrated()
			logx.TUI().Warnf("sse disconnected (will reconnect in %s): addr=%s err=%v", delay, c.baseURL, err)
		} else {
			if firstAttempt {
				firstAttempt = false
			}
			logx.TUI().Warnf("sse connect failed (retry in %s): addr=%s err=%v", delay, c.baseURL, err)
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay *= 2
		if delay > sseReconnectMaxDelay {
			delay = sseReconnectMaxDelay
		}
	}
}

func (c *RemoteClient) consumeSSE(ctx context.Context) (bool, error) {
	eventsURL := c.baseURL + "/v1/events"
	if c.userID != "" {
		q := url.Values{}
		q.Set("userId", c.userID)
		eventsURL += "?" + q.Encode()
	}

	timeout := c.sseReadTimeout
	if timeout <= 0 {
		timeout = defaultSSELivenessTimeout
	}
	reqCtx, reqCancel := context.WithCancel(ctx)
	defer reqCancel()

	handshakeTimer := time.AfterFunc(timeout, reqCancel)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, eventsURL, nil)
	if err != nil {
		handshakeTimer.Stop()
		return false, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.streamClient.Do(req)
	handshakeTimer.Stop()
	if err != nil {
		return false, err
	}
	var closeBodyOnce sync.Once
	closeBody := func() {
		closeBodyOnce.Do(func() { _ = resp.Body.Close() })
	}
	defer closeBody()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("SSE HTTP %d", resp.StatusCode)
	}
	logx.TUI().Infof("sse connected: addr=%s user=%q", c.baseURL, c.userID)
	c.signalStreamReady()

	var timedOut atomic.Bool
	var lastActivity atomic.Int64
	lastActivity.Store(time.Now().UnixNano())
	watchDone := make(chan struct{})
	watchExited := make(chan struct{})
	go func() {
		defer close(watchExited)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			select {
			case <-watchDone:
				return
			case <-reqCtx.Done():
				return
			case <-timer.C:
				idle := time.Since(time.Unix(0, lastActivity.Load()))
				if idle >= timeout {
					timedOut.Store(true)
					reqCancel()
					closeBody()
					return
				}
				timer.Reset(timeout - idle)
			}
		}
	}()
	defer func() {
		close(watchDone)
		<-watchExited
	}()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	var dataLines []string
	flushEvent := func() {
		if len(dataLines) == 0 {
			return
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		var ev api.GatewayEvent
		if err := json.Unmarshal([]byte(payload), &ev); err == nil {
			c.applyEvent(ev)
		}
	}

	for scanner.Scan() {
		lastActivity.Store(time.Now().UnixNano())
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			flushEvent()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flushEvent()
	if timedOut.Load() {
		return true, errors.New("SSE heartbeat timeout")
	}
	return true, scanner.Err()
}
