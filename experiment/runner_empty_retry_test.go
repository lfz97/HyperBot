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

func TestCleanRetryEmptyMessage(t *testing.T) {
	gm := newGatedModel("unused", "A1-EMPTY-RETRY")
	fm := &failOnceModel{gatedModel: gm}
	ag := llmagent.New("empty-agent", llmagent.WithModel(fm))
	r := runner.NewRunner("empty-app", ag)
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	ch1, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
	if err != nil {
		t.Fatalf("Run#1: %v", err)
	}
	<-fm.callStarted(0)
	fm.release(0)
	for range ch1 {
	}

	ch2, err := r.Run(ctx, "u", "s", model.NewUserMessage(""))
	if err != nil {
		t.Fatalf("Run#2（空消息）: %v", err)
	}
	<-fm.callStarted(1)
	fm.release(1)
	for range ch2 {
	}

	t.Log("===== 空 invocation 消息重试的模型视图 =====")
	reqs := fm.snapshotRequests()
	nUser, userContent := 0, ""
	for i, msg := range reqs[1].Messages {
		content := msg.Content
		if len(content) > 50 {
			content = content[:50] + "..."
		}
		t.Logf("   [%d] %-9s %q", i, msg.Role, content)
		if msg.Role == model.RoleUser {
			nUser++
			userContent += msg.Content
		}
	}
	if nUser != 1 || userContent != "Q1" {
		t.Fatalf("视图不干净：user 消息 %d 条，拼接内容 %q（期望单条 Q1）", nUser, userContent)
	}
	t.Log("PASS: 空消息重试视图干净——零手术方案成立")
}

// TestCleanRetryEmptyViaRewriter 验证通过 rewriter 改写为空消息来跳过重复落盘。
func TestCleanRetryEmptyViaRewriter(t *testing.T) {
	const retryMarker = "[RETRY]"
	gm := newGatedModel("unused", "A1-REWRITER-RETRY")
	fm := &failOnceModel{gatedModel: gm}

	ag := llmagent.New("rw-agent", llmagent.WithModel(fm))
	r := runner.NewRunner("rw-app", ag)
	defer r.Close()

	rewriter := agent.WithUserMessageRewriter(
		func(_ context.Context, args *agent.UserMessageRewriteArgs) ([]model.Message, error) {
			if args.OriginalMessage.Content == retryMarker {
				// 返回无 payload 消息以便框架 filterPayloadMessages 跳过落盘
				return []model.Message{{Role: model.RoleUser, Content: ""}}, nil
			}
			return []model.Message{args.OriginalMessage}, nil
		},
	)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	ch1, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
	if err != nil {
		t.Fatalf("Run#1: %v", err)
	}
	<-fm.callStarted(0)
	fm.release(0)
	for range ch1 {
	}

	ch2, err := r.Run(ctx, "u", "s", model.NewUserMessage(retryMarker), rewriter)
	if err != nil {
		t.Fatalf("Run#2: %v", err)
	}
	<-fm.callStarted(1)
	fm.release(1)
	for range ch2 {
	}

	t.Log("===== rewriter 空消息变体的模型视图 =====")
	reqs := fm.snapshotRequests()
	nUser, userContent := 0, ""
	for i, msg := range reqs[1].Messages {
		content := msg.Content
		if len(content) > 50 {
			content = content[:50] + "..."
		}
		t.Logf("   [%d] %-9s %q", i, msg.Role, content)
		if msg.Role == model.RoleUser {
			nUser++
			userContent += msg.Content
		}
	}
	if nUser != 1 || userContent != "Q1" {
		t.Fatalf("视图不干净：user 消息 %d 条，拼接内容 %q（期望单条 Q1）", nUser, userContent)
	}
	t.Log("PASS: rewriter 变体视图干净")
}
