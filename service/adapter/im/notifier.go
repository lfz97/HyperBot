package im

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/logx"
)

const broadcastConcurrency = 4

// systemNotifier 是 IM 适配器发出的所有系统/状态类消息（非 Agent 内容）的唯一出站角色。
// 统一收口 [系统] 标签、发送超时、取消感知、单用户失败隔离及白名单/Agent 存活守卫。
type systemNotifier struct {
	channels      map[string]*boundChannel
	replyBindings *replyBindingStore
	hasAgent      func(agentID string) bool
	isAllowed     func(bc *boundChannel, senderID string) bool
	timeout       time.Duration
}

func (n *systemNotifier) sendTimeout() time.Duration {
	if n != nil && n.timeout > 0 {
		return n.timeout
	}
	return sendTimeout
}

func formatSystemText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if text == SystemNoticePrefix || strings.HasPrefix(text, SystemNoticePrefix+" ") || strings.HasPrefix(text, SystemNoticePrefix+"\n") {
		return text
	}
	return SystemNoticePrefix + " " + text
}

func formatOnlineNotice(agentID string) string {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return "HyperBot 已上线，随时可以开始对话。"
	}
	return fmt.Sprintf("HyperBot 已上线（Agent: %s），随时可以开始对话。", agentID)
}

func (n *systemNotifier) Send(ctx context.Context, bc *boundChannel, route DeliveryRoute, text string) {
	if n == nil || bc == nil {
		return
	}
	text = formatSystemText(text)
	if text == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, n.sendTimeout())
	defer cancel()
	if _, err := bc.send(sendCtx, route.Conversation.ChatType, OutboundMessage{
		PeerID:       route.Conversation.PeerID,
		ReplyToMsgID: route.ReplyToMsgID,
		Text:         text,
	}); err != nil && ctx.Err() == nil {
		logx.Adapter().Warnf("im system send failed: channel=%s chat_type=%s peer=%s err=%v",
			route.Conversation.ChannelID, route.Conversation.ChatType, route.Conversation.PeerID, err)
	}
}

func (n *systemNotifier) BroadcastC2C(ctx context.Context, channelID, text string) {
	if n == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	text = formatSystemText(text)
	if text == "" {
		return
	}
	channelID = strings.TrimSpace(channelID)
	bc := n.channels[channelID]
	if bc == nil || bc.direct == nil {
		return
	}
	if n.hasAgent != nil && !n.hasAgent(bc.agentID) {
		logx.Adapter().Warnf("im system broadcast skipped: channel=%s bound agent %q is unavailable", channelID, bc.agentID)
		return
	}
	peers := n.replyBindings.C2CPeers(channelID)
	if len(peers) == 0 {
		return
	}
	var targets []string
	var skipped int
	for _, peerID := range peers {
		if ctx.Err() != nil {
			return
		}
		if n.isAllowed != nil && !n.isAllowed(bc, peerID) {
			skipped++
			continue
		}
		targets = append(targets, peerID)
	}
	if len(targets) == 0 {
		logx.Adapter().Infof("im system broadcast finished: channel=%s agent=%s sent=0 failed=0 skipped=%d",
			channelID, bc.agentID, skipped)
		return
	}

	sem := make(chan struct{}, min(broadcastConcurrency, len(targets)))
	var (
		wg     sync.WaitGroup
		sent   atomic.Int64
		failed atomic.Int64
	)
	for _, peerID := range targets {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(peer string) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					failed.Add(1)
					logx.Adapter().Errorf("im system broadcast panic recovered: channel=%s agent=%s peer=%s panic=%v",
						channelID, bc.agentID, peer, r)
				}
			}()
			sendCtx, cancel := context.WithTimeout(ctx, n.sendTimeout())
			_, err := bc.direct.SendC2C(sendCtx, OutboundMessage{
				PeerID: peer,
				Text:   text,
			})
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				failed.Add(1)
				logx.Adapter().Warnf("im system broadcast failed: channel=%s agent=%s peer=%s err=%v",
					channelID, bc.agentID, peer, err)
				return
			}
			sent.Add(1)
		}(peerID)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}
	logx.Adapter().Infof("im system broadcast finished: channel=%s agent=%s sent=%d failed=%d skipped=%d",
		channelID, bc.agentID, sent.Load(), failed.Load(), skipped)
}
