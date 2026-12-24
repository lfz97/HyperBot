package qqbot

import (
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
)

const (
	passiveReplyWindow = 60 * time.Minute
	passiveReplyLimit  = 4
	maxTrackedMessages = 4096
)

type trackedMsg struct {
	id          string
	firstSeenAt time.Time
	count       int
	invalid     bool
}

// passiveLimiter 管理 QQ 单聊被动回复的 60 分钟时间窗、4 次限额与 msg_seq 递增。
type passiveLimiter struct {
	mu         sync.Mutex
	window     time.Duration
	maxReplies int
	now        func() time.Time

	cache *expirable.LRU[string, *trackedMsg]
}

func newPassiveLimiter() *passiveLimiter {
	return &passiveLimiter{
		window:     passiveReplyWindow,
		maxReplies: passiveReplyLimit,
		now:        time.Now,
		cache:      expirable.NewLRU[string, *trackedMsg](maxTrackedMessages, nil, passiveReplyWindow),
	}
}

func (l *passiveLimiter) observeInbound(msgID string, at time.Time) {
	if msgID == "" {
		return
	}
	if at.IsZero() {
		at = l.now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if tm, ok := l.cache.Peek(msgID); ok {
		if !tm.invalid && tm.count < l.maxReplies {
			l.cache.Get(msgID)
		}
		return
	}
	l.cache.Add(msgID, &trackedMsg{id: msgID, firstSeenAt: at})
}

// allocate 返回本次应携带的 (msgID, msgSeq)；超窗、超次数或已失效时返回 ("", 0) 走主动消息。
func (l *passiveLimiter) allocate(msgID string) (string, int) {
	if msgID == "" {
		return "", 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	tm, ok := l.cache.Peek(msgID)
	if !ok {
		tm = &trackedMsg{id: msgID, firstSeenAt: now}
		l.cache.Add(msgID, tm)
	}
	if tm.invalid || now.Sub(tm.firstSeenAt) > l.window || tm.count >= l.maxReplies {
		return "", 0
	}
	tm.count++
	l.cache.Get(msgID)
	return msgID, tm.count
}

func (l *passiveLimiter) markInvalid(msgID string) {
	if msgID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if tm, ok := l.cache.Peek(msgID); ok {
		tm.invalid = true
		return
	}
	l.cache.Add(msgID, &trackedMsg{id: msgID, firstSeenAt: l.now(), invalid: true})
}
