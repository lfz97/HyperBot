package tui

import (
	"strings"
	"testing"
	"time"
)

type fatalPullView struct {
	*fakeView
	composeCalls int
}

func (v *fatalPullView) RunStateJSON(agentID, userID, sessionID string) string {
	return `{"running":false,"fatal":{"text":"fatal exploded"}}`
}

func (v *fatalPullView) Records(agentID, userID, sessionID string) []string {
	v.composeCalls++
	return nil
}

func TestPullOnceComposesSameFatalOnlyOnce(t *testing.T) {
	engine := &fatalPullView{fakeView: &fakeView{}}
	tu := NewTui(engine)
	const width = 80

	// 预设版本与宽度，确保首次重组仅由 fatal 触发。
	tu.pull.seenVersion = engine.Version("", "", "")
	tu.pull.composedWidth = width

	first, ok := tu.pullOnce(width)
	if !ok {
		t.Fatal("first pull failed")
	}
	if got := engine.composeCalls; got != 1 {
		t.Fatalf("first fatal triggered %d composes, want 1", got)
	}
	if !strings.Contains(first.view, "fatal exploded") {
		t.Fatalf("first fatal missing from composed view: %q", first.view)
	}

	// 清零上次重组时间使节流窗口立即过期，验证相同 fatal 不再重组。
	tu.pull.lastCompose = time.Time{}
	if _, ok := tu.pullOnce(width); !ok {
		t.Fatal("second pull failed")
	}
	if got := engine.composeCalls; got != 1 {
		t.Fatalf("identical fatal triggered another compose: got %d composes, want 1", got)
	}
	if tu.pull.pending {
		t.Fatal("identical fatal left another compose pending")
	}
}

func TestPullBootstrapsClientOwnedTarget(t *testing.T) {
	fake := &fakeView{}
	tu := NewTui(fake)
	tu.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu.width, tu.height = 100, 30

	// 网关就绪前不建立目标
	if got := tu.currentTarget(); got.valid() {
		t.Fatalf("target must start empty, got %+v", got)
	}

	frame, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("pullOnce failed")
	}
	if frame.bootAgent != "main" || frame.bootUser != "uid-test" {
		t.Fatalf("frame must carry the gateway defaults: %+v", frame)
	}
	updated, _ := tu.applyFrame(frame)
	tu = updated.(*TUI)

	tgt := tu.currentTarget()
	if !tgt.valid() || tgt.agentID != "main" || tgt.userID != "uid-test" || tgt.sessionID == "" {
		t.Fatalf("applyFrame must establish a client-owned target, got %+v", tgt)
	}
	if tu.cursor["main"] != tgt.sessionID {
		t.Fatal("the first session must be remembered as the agent cursor")
	}

	// 目标建立后停止轮询启动态，且后续提交都带这个三元组
	next, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("second pullOnce failed")
	}
	if next.bootAgent != "" {
		t.Fatal("boot polling must stop once the target is established")
	}
	if !tu.submitInput("hello") {
		t.Fatal("submitInput failed")
	}
	if fake.lastKey != tgt {
		t.Fatalf("submit addressed %+v, want %+v", fake.lastKey, tgt)
	}
}

func TestPullRecomposesBannerOnTargetSwitch(t *testing.T) {
	eng := &bannerPullView{fakeView: &fakeView{}, info: sampleBannerInfo()}
	tu := NewTui(eng)
	tu.setTarget(sessionTarget{agentID: "main", userID: "uid-test", sessionID: "sess-a"})

	if _, ok := tu.pullOnce(140); !ok {
		t.Fatal("first pull failed")
	}
	if !tu.pull.bannerDone {
		t.Fatal("banner must be composed for a valid target")
	}

	// 换 Agent/会话后横幅必须按新目标重排，而不是沿用旧缓存
	tu.setTarget(sessionTarget{agentID: "ops", userID: "uid-test", sessionID: "sess-b"})
	if _, ok := tu.pullOnce(140); !ok {
		t.Fatal("second pull failed")
	}
	if tu.pull.lastTarget.agentID != "ops" {
		t.Fatalf("pull state must track the new target, got %+v", tu.pull.lastTarget)
	}
	if !tu.pull.bannerDone {
		t.Fatal("banner must be recomposed after a target switch")
	}
}
