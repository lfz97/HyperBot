package experiment

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

// gatedModel 通过显式放行闸门控制每次模型调用的结束时机。
type gatedModel struct {
	name string

	mu       sync.Mutex
	requests []*model.Request
	started  []chan struct{}
	callSeq  int

	releases []chan struct{}
	answers  []string
}

func newGatedModel(answers ...string) *gatedModel {
	m := &gatedModel{name: "gated-model", answers: answers}
	for range answers {
		m.releases = append(m.releases, make(chan struct{}))
	}
	return m
}

func (m *gatedModel) release(n int) { close(m.releases[n]) }

// callStarted 阻塞等待第 n 次模型调用登记后再返回其信号通道。
func (m *gatedModel) callStarted(n int) <-chan struct{} {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		if len(m.started) > n {
			ch := m.started[n]
			m.mu.Unlock()
			return ch
		}
		m.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	panic(fmt.Sprintf("gatedModel: model call #%d never started within 10s", n+1))
}

func (m *gatedModel) GenerateContent(
	_ context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	m.mu.Lock()
	n := m.callSeq
	m.callSeq++
	m.requests = append(m.requests, req)
	started := make(chan struct{})
	m.started = append(m.started, started)
	m.mu.Unlock()
	close(started)

	<-m.releases[n]

	ch := make(chan *model.Response, 1)
	ch <- &model.Response{
		ID:   fmt.Sprintf("resp-%d", n+1),
		Done: true,
		Choices: []model.Choice{{
			Index:   0,
			Message: model.NewAssistantMessage(m.answers[n]),
		}},
	}
	close(ch)
	return ch, nil
}

func (m *gatedModel) Info() model.Info { return model.Info{Name: m.name} }

func (m *gatedModel) dumpRequests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for i, req := range m.requests {
		var b strings.Builder
		fmt.Fprintf(&b, "model call #%d saw %d messages:\n", i+1, len(req.Messages))
		for j, msg := range req.Messages {
			content := msg.Content
			if len(content) > 60 {
				content = content[:60] + "..."
			}
			fmt.Fprintf(&b, "  [%d] %-9s %q\n", j, msg.Role, content)
		}
		out = append(out, b.String())
	}
	return out
}

// drainRun 收集一个 run 的事件流直到关闭，记录关键事件摘要。
func drainRun(name string, ch <-chan *event.Event) []string {
	var summary []string
	for ev := range ch {
		switch {
		case ev.Error != nil:
			summary = append(summary, fmt.Sprintf("%s: ERROR event: %v (terminal=%v)",
				name, ev.Error, ev.IsTerminalError()))
		case ev.IsRunnerCompletion():
			summary = append(summary, fmt.Sprintf("%s: RunnerCompletion", name))
		default:
			if ev.Response != nil && len(ev.Response.Choices) > 0 {
				c := ev.Response.Choices[0]
				content := c.Message.Content
				if c.Delta.Content != "" {
					content = c.Delta.Content
				}
				if len(content) > 40 {
					content = content[:40] + "..."
				}
				summary = append(summary, fmt.Sprintf("%s: response %q (partial=%v)",
					name, content, ev.Response.IsPartial))
			}
		}
	}
	summary = append(summary, fmt.Sprintf("%s: event channel CLOSED", name))
	return summary
}

func TestRunOverlap(t *testing.T) {
	gm := newGatedModel(
		"answer-ONE",
		"answer-TWO",
		"answer-THREE",
	)

	ag := llmagent.New("overlap-agent", llmagent.WithModel(gm))
	r := runner.NewRunner("overlap-app", ag)
	defer r.Close()

	const (
		userID    = "u1"
		sessionID = "s1"
	)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	t.Log(">> 发起 Run#1 (Q1)")
	ch1, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("Q1"))
	if err != nil {
		t.Fatalf("Run#1 failed: %v", err)
	}
	var ev1 []string
	go func() { ev1 = drainRun("run1", ch1) }()

	<-gm.callStarted(0)

	t.Log(">> Run#1 仍在进行中，发起 Run#2 (Q2)")
	ch2, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("Q2"))
	if err != nil {
		t.Logf("!! Run#2 直接返回错误（框架拒绝并发）: %v", err)
		return
	}
	t.Log(">> Run#2 未被拒绝，拿到了事件通道")
	var ev2 []string
	go func() { ev2 = drainRun("run2", ch2) }()

	select {
	case <-gm.callStarted(1):
		t.Log(">> Run#2 已真正进入模型调用（与 Run#1 并行执行中）")
	case <-time.After(5 * time.Second):
		t.Fatal("Run#2 的模型调用 5s 内未出现：Run#2 被阻塞在某处（可能排队等锁）")
	}

	t.Log(">> 放行 Run#1 的模型 → Run#1 完成")
	gm.release(0)
	// 等待事件循环落盘 assistant 响应
	time.Sleep(500 * time.Millisecond)

	t.Log(">> 放行 Run#2 的模型 → Run#2 完成")
	gm.release(1)
	time.Sleep(500 * time.Millisecond)

	t.Log(">> 发起 Run#3 复查最终 session 内容")
	ch3, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("Q3"))
	if err != nil {
		t.Fatalf("Run#3 failed: %v", err)
	}
	<-gm.callStarted(2)
	gm.release(2)
	for range ch3 {
	}

	t.Log("\n========== 实验结果 ==========")
	t.Log("1) 各模型调用看到的上下文（关键证据：Run#2 是否看到 assistant-1）：")
	for _, d := range gm.dumpRequests() {
		t.Log(d)
	}
	t.Log("2) Run#1 事件流：")
	for _, s := range ev1 {
		t.Log("   " + s)
	}
	t.Log("3) Run#2 事件流：")
	for _, s := range ev2 {
		t.Log("   " + s)
	}
}

// TestSameRequestIDConcurrent 验证同一 RequestID 并发 Run 会被框架去重拒绝。
func TestSameRequestIDConcurrent(t *testing.T) {
	gm := newGatedModel("a", "b")
	ag := llmagent.New("dup-agent", llmagent.WithModel(gm))
	r := runner.NewRunner("dup-app", ag)
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const reqID = "fixed-request-id"
	_, err1 := r.Run(ctx, "u", "s", model.NewUserMessage("m1"), agent.WithRequestID(reqID))
	if err1 != nil {
		t.Fatalf("first Run failed: %v", err1)
	}
	_, err2 := r.Run(ctx, "u", "s", model.NewUserMessage("m2"), agent.WithRequestID(reqID))
	t.Logf("第二个同 RequestID 的 Run 返回: err=%v", err2)
}
