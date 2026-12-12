package engine

import (
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

// TestSessionOpBlocksTurnAndSessionChanges 锁定会话变更槽位的互斥语义：
// /resume 切换（或其它会话变更）持有期间，新 turn 与其它会话变更必须被拒绝，
// 否则两边会并发改写 SessionId/records。
func TestSessionOpBlocksTurnAndSessionChanges(t *testing.T) {
	e := newDirectSubmitEngine(newFakeManagedRunner())

	if !e.turns.beginSessionOp() {
		t.Fatal("idle engine must grant the session op slot")
	}
	if e.SubmitInput("blocked") {
		t.Fatal("SubmitInput must be rejected while a session op holds the slot")
	}
	if e.NewConversation() {
		t.Fatal("NewConversation must be rejected while a session op holds the slot")
	}
	if e.ClearRecords() {
		t.Fatal("ClearRecords must be rejected while a session op holds the slot")
	}
	if err := e.StartGoal("blocked"); err == nil {
		t.Fatal("StartGoal must be rejected while a session op holds the slot")
	}
	if err := e.CheckoutSession("other"); err == nil {
		t.Fatal("a second CheckoutSession must be rejected")
	}

	e.turns.endSessionOp()
	if !e.NewConversation() {
		t.Fatal("session op slot must be released")
	}
}

// TestSessionOpRejectedWhileRunning 保证运行中的 turn 会独占槽位，
// 会话变更不能与 run 并发。
func TestSessionOpRejectedWhileRunning(t *testing.T) {
	e := newDirectSubmitEngine(newFakeManagedRunner())
	e.setRunning(true)
	defer e.setRunning(false)

	if e.turns.beginSessionOp() {
		e.turns.endSessionOp()
		t.Fatal("running turn must block the session op slot")
	}
	if e.NewConversation() {
		t.Fatal("NewConversation must be rejected while running")
	}
	if e.ClearRecords() {
		t.Fatal("ClearRecords must be rejected while running")
	}
	if err := e.StartGoal("blocked"); err == nil {
		t.Fatal("StartGoal must be rejected while running")
	}
	if err := e.CheckoutSession("other"); err == nil {
		t.Fatal("CheckoutSession must be rejected while running")
	}
}

// TestSessionOpReleasedOnCheckoutError 保证切换失败（会话不存在）后槽位
// 会释放，用户可以继续 /new 或重试。
func TestSessionOpReleasedOnCheckoutError(t *testing.T) {
	e := newDirectSubmitEngine(newFakeManagedRunner())
	e.runtime.sessionService = inmemory.NewSessionService()

	if err := e.CheckoutSession("missing"); err == nil {
		t.Fatal("CheckoutSession on a missing session must fail")
	}
	if !e.NewConversation() {
		t.Fatal("failed checkout must release the session op slot")
	}
}
