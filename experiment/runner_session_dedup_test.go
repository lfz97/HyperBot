package experiment

import (
	"context"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	inmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

// dedupeSessionService 包装 session.Service，对尾部重复的未回复 user 消息幂等跳过落盘。
type dedupeSessionService struct {
	session.Service

	roleSeq []string // 已落盘消息的 role:content 序列
}

func (s *dedupeSessionService) eventUserContent(evt *event.Event) (string, bool) {
	if evt == nil || evt.Response == nil || len(evt.Response.Choices) == 0 {
		return "", false
	}
	m := evt.Response.Choices[0].Message
	if m.Role != model.RoleUser {
		return "", false
	}
	return m.Content, true
}

func (s *dedupeSessionService) AppendEvent(
	ctx context.Context, sess *session.Session, evt *event.Event, opts ...session.Option,
) error {
	if content, ok := s.eventUserContent(evt); ok {
		if len(s.roleSeq) > 0 && s.roleSeq[len(s.roleSeq)-1] == "user:"+content {
			return nil // 尾部已是同内容未回复 user，幂等跳过落盘
		}
		s.roleSeq = append(s.roleSeq, "user:"+content)
	} else if evt.Response != nil && len(evt.Response.Choices) > 0 &&
		evt.Response.Choices[0].Message.Role == model.RoleAssistant {
		s.roleSeq = append(s.roleSeq, "assistant")
	}
	return s.Service.AppendEvent(ctx, sess, evt, opts...)
}

func TestCleanRetryViaSessionDedup(t *testing.T) {
	gm := newGatedModel("unused", "A1-CLEAN-RETRY")
	fm := &failOnceModel{gatedModel: gm}
	ag := llmagent.New("dedup-agent", llmagent.WithModel(fm))

	svc := &dedupeSessionService{Service: inmemory.NewSessionService()}
	r := runner.NewRunner("dedup-app", ag, runner.WithSessionService(svc))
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

	ch2, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
	if err != nil {
		t.Fatalf("Run#2: %v", err)
	}
	<-fm.callStarted(1)
	fm.release(1)
	for range ch2 {
	}

	t.Log("===== session 层幂等去重后的重试模型视图 =====")
	reqs := fm.snapshotRequests()
	for i, msg := range reqs[1].Messages {
		content := msg.Content
		if len(content) > 50 {
			content = content[:50] + "..."
		}
		t.Logf("   [%d] %-9s %q", i, msg.Role, content)
	}

	// 框架会将 session 历史与当前 invocation 消息合并，仅去重 session 仍会拼出 "Q1\n\nQ1"
	if len(reqs[1].Messages) != 1 || reqs[1].Messages[0].Content != "Q1\n\nQ1" {
		t.Fatalf("视图=%+v, 期望单条 \"Q1\\n\\nQ1\"（session+invocation 拼接证据）", reqs[1].Messages)
	}
	t.Log("记录: 请求 = session + invocation（去重 session 后仍拼接 → BeforeModel 剥离是必需件）")
}

// TestCleanRetryMarkerDesign 验证标记过滤、session 跳过与 BeforeModel 剥离组合后的干净重试效果。
func TestCleanRetryMarkerDesign(t *testing.T) {
	const retryMarker = "[RETRY]"

	gm := newGatedModel("unused", "A1-MARKER-RETRY")
	fm := &failOnceModel{gatedModel: gm}

	// 框架会把连续 user 消息用 "\n\n" 合并，需按段剥离重试标记
	strip := llmagent.WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
		func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			keptMsgs := args.Request.Messages[:0]
			for _, m := range args.Request.Messages {
				if m.Role == model.RoleUser && strings.Contains(m.Content, retryMarker) {
					parts := strings.Split(m.Content, "\n\n")
					keptParts := parts[:0]
					for _, p := range parts {
						if p != retryMarker {
							keptParts = append(keptParts, p)
						}
					}
					if len(keptParts) == 0 {
						continue
					}
					m.Content = strings.Join(keptParts, "\n\n")
				}
				keptMsgs = append(keptMsgs, m)
			}
			args.Request.Messages = keptMsgs
			return nil, nil
		},
	))
	ag := llmagent.New("marker-agent", llmagent.WithModel(fm), strip)

	svc := &markerSkipSessionService{Service: inmemory.NewSessionService()}
	r := runner.NewRunner("marker-app", ag, runner.WithSessionService(svc))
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

	ch2, err := r.Run(ctx, "u", "s", model.NewUserMessage(retryMarker))
	if err != nil {
		t.Fatalf("Run#2: %v", err)
	}
	<-fm.callStarted(1)
	fm.release(1)
	for range ch2 {
	}

	t.Log("===== 三件套标记重试的模型视图 =====")
	reqs := fm.snapshotRequests()
	nUser := 0
	for i, msg := range reqs[1].Messages {
		t.Logf("   [%d] %-9s %q", i, msg.Role, msg.Content)
		if msg.Role == model.RoleUser {
			nUser++
		}
	}
	if nUser != 1 || reqs[1].Messages[len(reqs[1].Messages)-1].Content != "Q1" {
		t.Fatalf("重试视图不干净：user 数=%d（期望 1，内容恰为 Q1）", nUser)
	}
	if svc.sawMarker {
		t.Log("标记已拦截（未落盘）✓")
	}
	t.Log("PASS: 三件套成立——[RETRY] 标记 + session 跳过 + BeforeModel 剥离 = 干净重试")
}

// markerSkipSessionService 跳过内容为 [RETRY] 的 user 消息落盘，其余透传。
type markerSkipSessionService struct {
	session.Service
	sawMarker bool
}

func (s *markerSkipSessionService) AppendEvent(
	ctx context.Context, sess *session.Session, evt *event.Event, opts ...session.Option,
) error {
	if evt != nil && evt.Response != nil && len(evt.Response.Choices) > 0 {
		m := evt.Response.Choices[0].Message
		if m.Role == model.RoleUser && m.Content == "[RETRY]" {
			s.sawMarker = true
			return nil
		}
	}
	return s.Service.AppendEvent(ctx, sess, evt, opts...)
}
