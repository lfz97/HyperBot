package experiment

import (
	"context"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

func TestRunStatusLifecycle(t *testing.T) {
	gm := newGatedModel("A1", "A2")
	ag := llmagent.New("status-agent", llmagent.WithModel(gm))
	r := runner.NewRunner("status-app", ag)
	defer r.Close()

	mr, ok := r.(runner.ManagedRunner)
	if !ok {
		t.Fatal("runner 未实现 ManagedRunner（RunStatus/Cancel 不可用）")
	}

	const (
		reqID  = "exp-status-1"
		userID = "u1"
		sid    = "s1"
	)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, exists := mr.RunStatus(reqID); exists {
		t.Fatal("① 无 run 时 RunStatus 应返回 false")
	}
	t.Log("① 无 run: RunStatus=false ✓（拒绝判定的初始态）")

	ch1, err := r.Run(ctx, userID, sid,
		model.NewUserMessage("Q1"), agent.WithRequestID(reqID))
	if err != nil {
		t.Fatalf("Run#1: %v", err)
	}
	<-gm.callStarted(0)

	st, exists := mr.RunStatus(reqID)
	if !exists {
		t.Fatal("② run 进行中 RunStatus 应返回 true")
	}
	t.Logf("② run 进行中: RunStatus=true ✓ SessionKey={%s %s %s} StartedAt=%v EventCount=%d",
		st.SessionKey.AppName, st.SessionKey.UserID, st.SessionKey.SessionID,
		st.StartedAt.Format("15:04:05"), st.EventCount)

	gm.release(0)
	for ev := range ch1 {
		_ = ev
	}
	if _, exists = mr.RunStatus(reqID); exists {
		t.Fatal("③ run 结束后 RunStatus 应返回 false")
	}
	t.Log("③ 事件流抽干后: RunStatus=false ✓（翻转会发生在 unregisterRun，紧挨着 channel close）")

	ch2, err := r.Run(ctx, userID, sid,
		model.NewUserMessage("Q2"), agent.WithRequestID("exp-status-2"))
	if err != nil {
		t.Fatalf("Run#2: %v", err)
	}
	<-gm.callStarted(1)
	if _, busy := mr.RunStatus("exp-status-2"); busy {
		t.Log("④ busy 判定可用：查询方此刻应决定'拒绝提交'，而不是调第二次 Run ✓")
	}
	gm.release(1)
	for range ch2 {
	}
}
