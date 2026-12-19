package qqbot

import (
	"container/list"
	"sync"
	"time"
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
	maxTracked int
	window     time.Duration
	maxReplies int
	now        func() time.Time

	items map[string]*list.Element
	order *list.List
}

func newPassiveLimiter() *passiveLimiter {
	return &passiveLimiter{
		maxTracked: maxTrackedMessages,
		window:     passiveReplyWindow,
		maxReplies: passiveReplyLimit,
		now:        time.Now,
		items:      make(map[string]*list.Element),
		order:      list.New(),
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
	if el, ok := l.items[msgID]; ok {
		l.order.MoveToBack(el)
		return
	}
	l.evictIfNeededLocked()
	el := l.order.PushBack(&trackedMsg{id: msgID, firstSeenAt: at})
	l.items[msgID] = el
}

// allocate 返回本次应携带的 (msgID, msgSeq)；超窗、超次数或已失效时返回 ("", 0) 走主动消息。
func (l *passiveLimiter) allocate(msgID string) (string, int) {
	if msgID == "" {
		return "", 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	el, ok := l.items[msgID]
	if !ok {
		l.evictIfNeededLocked()
		el = l.order.PushBack(&trackedMsg{id: msgID, firstSeenAt: now})
		l.items[msgID] = el
	}
	tm := el.Value.(*trackedMsg)
	if tm.invalid || now.Sub(tm.firstSeenAt) > l.window || tm.count >= l.maxReplies {
		return "", 0
	}
	tm.count++
	l.order.MoveToBack(el)
	return msgID, tm.count
}

func (l *passiveLimiter) markInvalid(msgID string) {
	if msgID == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if el, ok := l.items[msgID]; ok {
		el.Value.(*trackedMsg).invalid = true
		l.order.MoveToBack(el)
		return
	}
	l.evictIfNeededLocked()
	el := l.order.PushBack(&trackedMsg{id: msgID, firstSeenAt: l.now(), invalid: true})
	l.items[msgID] = el
}

func (l *passiveLimiter) evictIfNeededLocked() {
	for l.order.Len() >= l.maxTracked {
		front := l.order.Front()
		if front == nil {
			return
		}
		l.order.Remove(front)
		delete(l.items, front.Value.(*trackedMsg).id)
	}
}
