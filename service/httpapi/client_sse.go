package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/logx"

	"github.com/cenkalti/backoff/v5"
	"github.com/tmaxmax/go-sse"
)

const (
	defaultSSELivenessTimeout = 3 * sseKeepaliveInterval // 45s：超过 3 个服务端心跳周期无任何数据即判定半开断链并重连
	sseReconnectInitDelay     = 100 * time.Millisecond
	sseReconnectMaxDelay      = 2 * time.Second
	sseStableConnectedMin     = 2 * time.Second
	sseMaxEventSize           = 8 << 20
)

// activityReader 包装响应体，在每次实际读到字节（含 : ping 注释心跳）时刷新最近活跃时间戳。
type activityReader struct {
	r            io.Reader
	lastActivity *atomic.Int64
}

func (a *activityReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 {
		a.lastActivity.Store(time.Now().UnixNano())
	}
	return n, err
}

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
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = sseReconnectInitDelay
	bo.MaxInterval = sseReconnectMaxDelay
	bo.RandomizationFactor = 0.3
	bo.Reset()

	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		connected, err := c.consumeSSE(ctx)
		if ctx.Err() != nil {
			return
		}
		if connected {
			if time.Since(started) >= sseStableConnectedMin {
				bo.Reset()
			}
			// 断线重连后清空水合标记，保证后续读取重新拉取最新快照，不丢失断线期间的事件。
			c.markAllUnhydrated()
		}
		delay := bo.NextBackOff()
		if delay == backoff.Stop {
			delay = sseReconnectMaxDelay
		}
		if connected {
			logx.TUI().Warnf("sse disconnected (will reconnect in %s): addr=%s err=%v", delay.Round(time.Millisecond), c.baseURL, err)
		} else {
			logx.TUI().Warnf("sse connect failed (retry in %s): addr=%s err=%v", delay.Round(time.Millisecond), c.baseURL, err)
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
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

	timeout := c.sseLivenessTimeout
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

	actReader := &activityReader{r: resp.Body, lastActivity: &lastActivity}
	var readErr error
	for ev, err := range sse.Read(actReader, &sse.ReadConfig{MaxEventSize: sseMaxEventSize}) {
		if err != nil {
			readErr = err
			break
		}
		if ev.Data == "" {
			continue
		}
		var gwEv api.GatewayEvent
		if err := json.Unmarshal([]byte(ev.Data), &gwEv); err != nil {
			logx.TUI().Warnf("sse dropped invalid event payload: addr=%s err=%v", c.baseURL, err)
			continue
		}
		c.applyEvent(gwEv)
	}
	if timedOut.Load() {
		return true, errors.New("SSE heartbeat timeout")
	}
	return true, readErr
}
