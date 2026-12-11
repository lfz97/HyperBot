package tui

import (
	"encoding/json"
	"time"
)

// EngineView 定义 TUI 对引擎状态的拉取与操作提交接口。
type EngineView interface {
	Version() uint64
	Records() []string
	RunStateJSON() string
	NoticeJSON() string
	StartupInfo() ([]string, bool)
	SkillItemsJSON() string
	ToolMappersJSON() string
	SubmitInput(line string) bool
	Interrupt() bool
	NewConversation() bool // running 时拒绝并返回 false
	ClearRecords() bool    // running 时拒绝并返回 false
	ListResumeItems() string
	CheckoutSession(id string) error
	StartGoal(objective string) error // running 时拒绝
	FirstStartupJSON() string
	ApplyFirstStartupConfig(vals map[string]string) error
}

const noticeTTL = 4 * time.Second

// fetchRunState 拉取并解析运行状态快照，失败返回 false。
func (t *TUI) fetchRunState() (wireRunState, bool) {
	var rs wireRunState
	if err := json.Unmarshal([]byte(t.engine.RunStateJSON()), &rs); err != nil {
		return wireRunState{}, false
	}
	return rs, true
}

func (t *TUI) fetchStartupInfo() ([]string, bool) {
	return t.engine.StartupInfo()
}

func (t *TUI) fetchVersion() uint64 { return t.engine.Version() }

func (t *TUI) fetchRecords() []string { return t.engine.Records() }

// fetchNotice 解析 TTL 内的临时通知，过期或无效时回落到底部提示。
func (t *TUI) fetchNotice(running bool, w int) string {
	var wn wireNotice
	if err := json.Unmarshal([]byte(t.engine.NoticeJSON()), &wn); err == nil {
		if setAt, err := time.Parse(time.RFC3339, wn.SetAt); err == nil &&
			wn.Kind != "none" && time.Since(setAt) < noticeTTL {
			return renderNotice(wn.Kind, wn.Text)
		}
	}
	return composeHint(running, w)
}

// fetchSkillItems 拉取并解析引擎技能命令列表。
func (t *TUI) fetchSkillItems() []slashItem {
	var items []slashItem
	_ = json.Unmarshal([]byte(t.engine.SkillItemsJSON()), &items)
	return items
}

// fetchToolMappers 拉取并解析引擎提供的工具参数与结果字段映射。
func (t *TUI) fetchToolMappers() []ToolMapper {
	if t.engine == nil {
		return nil
	}
	var mappers []ToolMapper
	if err := json.Unmarshal([]byte(t.engine.ToolMappersJSON()), &mappers); err != nil {
		return nil
	}
	return mappers
}

func (t *TUI) submitInput(line string) bool { return t.engine.SubmitInput(line) }

func (t *TUI) interrupt() bool { return t.engine.Interrupt() }

func (t *TUI) newConversation() bool { return t.engine.NewConversation() }

func (t *TUI) clearRecords() bool { return t.engine.ClearRecords() }

func (t *TUI) startGoal(objective string) error { return t.engine.StartGoal(objective) }

// openResume 拉取可恢复会话列表并打开恢复弹框（空列表不打开）。
func (t *TUI) openResume() {
	var items []wireResumeItem
	if json.Unmarshal([]byte(t.engine.ListResumeItems()), &items) != nil {
		return
	}
	if len(items) == 0 {
		return
	}
	t.resume.setItems(items)
	t.resume.visible = true
}

// checkoutSession 提交会话切换并在成功后重置折叠状态。
func (t *TUI) checkoutSession(id string) bool {
	if t.engine.CheckoutSession(id) == nil {
		t.resetExpand() // 换会话后历史已替换，须同步作废展开态并强制重组
		return true
	}
	return false
}

// wireFirstStartup 对应首次启动状态快照。
type wireFirstStartup struct {
	State  string            `json:"state"` // booting | config | ready
	Fields map[string]string `json:"fields,omitempty"`
}

// fetchFirstStartup 拉取并解析首次启动状态，失败返回 false。
func (t *TUI) fetchFirstStartup() (wireFirstStartup, bool) {
	var fs wireFirstStartup
	if err := json.Unmarshal([]byte(t.engine.FirstStartupJSON()), &fs); err != nil {
		return wireFirstStartup{}, false
	}
	return fs, true
}

func (t *TUI) submitFirstStartupConfig(vals map[string]string) error {
	return t.engine.ApplyFirstStartupConfig(vals)
}
