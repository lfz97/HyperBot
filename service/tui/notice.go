package tui

import (
	"fmt"

	"HyperBot/service/api"
	xansi "github.com/charmbracelet/x/ansi"
)

// renderNotice 按通知类型渲染底部单行提示文本；coded 通知的文案由 TUI 拼装。
func renderNotice(kind, code string, params map[string]string) string {
	switch kind {
	case api.NoticeNewConversation:
		return colorText(cInfo, "new conversation started")
	case api.NoticeCancelled:
		return colorText(cWarning, "session cancelled")
	case api.NoticeCleared:
		return colorText(cInfo, "history cleared")
	}
	text := noticeText(code, params)
	if text == "" {
		return ""
	}
	if kind == api.NoticeSuccess {
		return colorText(cSuccessSubtle, text)
	}
	if kind == api.NoticeWarning {
		return noticeWarning(text)
	}
	return noticeSub(text)
}

func formatBusyAgentNotice(cmd, agents string) string {
	if agents != "" {
		return "agent is running (" + agents + "), try " + cmd + " later"
	}
	return "agent is running, try " + cmd + " later"
}

func formatModelPresetNotice(verb, preset, mdl string) string {
	if mdl != "" {
		return verb + " " + preset + " (" + mdl + ")"
	}
	return verb + " " + preset
}

// noticeText 把引擎的结构化通知原因翻译成展示文案（含 UI 自己的命令名）。
func noticeText(code string, params map[string]string) string {
	p := func(k string) string { return params[k] }
	switch code {
	case api.NoticeCodeBusyNew:
		return formatBusyAgentNotice("/new", "")
	case api.NoticeCodeBusyGoal:
		return formatBusyAgentNotice("/goal", "")
	case api.NoticeCodeBusyClear:
		return "agent is running, try again later"
	case api.NoticeCodeBusyResume:
		return formatBusyAgentNotice("/resume", "")
	case api.NoticeCodeBusyReload:
		return formatBusyAgentNotice("/reload", p("agents"))
	case api.NoticeCodeBusyModel:
		return formatBusyAgentNotice("/model", p("agents"))
	case api.NoticeCodeBusyAgent:
		return formatBusyAgentNotice("/agent", p("agents"))
	case api.NoticeCodeModelSwitched:
		return formatModelPresetNotice("switched model to", p("preset"), p("model"))
	case api.NoticeCodeModelAdded:
		return formatModelPresetNotice("added model", p("preset"), p("model"))
	case api.NoticeCodeModelUpdated:
		return formatModelPresetNotice("updated model", p("preset"), p("model"))
	case api.NoticeCodeModelDeleted:
		return "deleted model " + p("preset")
	case api.NoticeCodeModelUnknown:
		return "unknown model preset " + p("preset") + ", use /model to list them"
	case api.NoticeCodeModelSwitchFailed:
		return "failed to switch model: " + p("err")
	case api.NoticeCodeNoModelConfigured:
		return "no model configured yet, run /model to add one"
	case api.NoticeCodeIMBound:
		return "bound agent " + p(api.NoticeParamAgentID) + " to IM channel " + p("name") + " (restart serve to apply)"
	case api.NoticeCodeIMUnbound:
		return "unbound IM channel for agent " + p(api.NoticeParamAgentID) + " (restart serve to apply)"
	case api.NoticeCodeIMAdded:
		if ag := p(api.NoticeParamAgentID); ag != "" {
			return "added IM channel " + p("name") + " (" + p("type") + ") and bound to " + ag + " (restart serve to apply)"
		}
		return "added IM channel " + p("name") + " (" + p("type") + ") (restart serve to apply)"
	case api.NoticeCodeIMUpdated:
		return "updated IM channel " + p("name") + " (" + p("type") + ") (restart serve to apply)"
	case api.NoticeCodeIMDeleted:
		return "deleted IM channel " + p("name") + " (restart serve to apply)"
	case api.NoticeCodeIMRouteSaved:
		return "saved IM route " + p("channel") + " [" + p("scope") + "] -> " + p(api.NoticeParamAgentID) + " (restart serve to apply)"
	case api.NoticeCodeIMRouteDeleted:
		return "deleted IM route " + p("channel") + " [" + p("scope") + "] (restart serve to apply)"
	case api.NoticeCodeIMUnknown:
		return "unknown IM channel " + p("name") + ", use /im to list them"
	case api.NoticeCodeIMSaveFailed:
		return "failed to update IM channel: " + p("err")
	case api.NoticeCodeQueueFull:
		if max := p("max"); max != "" {
			return "message queue full (max " + max + ")"
		}
		return "message queue full"
	case api.NoticeCodeAgentUnknown:
		return "unknown agent " + p(api.NoticeParamAgentID) + ", use /agent to list them"
	case api.NoticeCodeAgentSwitched:
		return "switched to agent " + p(api.NoticeParamAgentID)
	case api.NoticeCodeAgentCreated:
		return "created agent " + p(api.NoticeParamAgentID)
	case api.NoticeCodeAgentCreateFailed:
		return "failed to create agent: " + p("err")
	case api.NoticeCodeAgentDeleted:
		return "deleted agent " + p(api.NoticeParamAgentID)
	case api.NoticeCodeConfigReloaded:
		return "config reloaded"
	case api.NoticeCodeAgentReloaded:
		return "agent " + p(api.NoticeParamAgentID) + " reloaded"
	case api.NoticeCodeReloadUsage:
		return "usage: /reload [all]"
	case api.NoticeCodeGoalUsage:
		return "usage: /goal <objective>"
	case api.NoticeCodeGoalStarted:
		return "goal started"
	case api.NoticeCodeGoalFailed:
		return "failed to start goal: " + p("err")
	case api.NoticeCodeEngineNotReady:
		return "engine is not ready"
	case api.NoticeCodeResumeEmpty:
		return "no previous sessions in this workspace, try /resume all"
	case api.NoticeCodeResumeEmptyAll:
		return "no previous sessions"
	case api.NoticeCodeResumeFailed:
		return "failed to read session list: " + p("err")
	case api.NoticeCodeResumed:
		return "resumed session " + p(api.NoticeParamSessionID)
	case api.NoticeCodeObsUnsupported:
		return fmt.Sprintf("observability service %q is not supported, tracing disabled", p("service"))
	case api.NoticeCodeObsStartFailed:
		return "observability start failed (" + p("err") + "): tracing disabled"
	case api.NoticeCodeObsEnabled:
		return "langfuse tracing enabled"
	case api.NoticeCodeConfigReloadFailed:
		return "config reload failed, using previous config: " + p("err")
	case api.NoticeCodeAgentIgnored:
		return "ignored invalid agent config: " + p("err")
	case api.NoticeCodeAgentStartFailed:
		return "failed to start agent " + p(api.NoticeParamAgentID) + ": " + p("err")
	case api.NoticeCodeSessionDBDirFailed:
		return "sqlite session db directory create failed (" + p("err") + "), fallback to in-memory session service"
	case api.NoticeCodeSessionServiceFailed:
		return "sqlite session service failed (" + p("err") + "), fallback to in-memory session service"
	case api.NoticeCodeBootConfigFolderCreated:
		return "config folder not found, created default"
	case api.NoticeCodeBootLogUnwritable:
		return "log file not writable, framework logs discarded"
	case api.NoticeCodeCopied:
		if n := p("chars"); n != "" {
			return "copied " + n + " chars"
		}
		return "copied to clipboard"
	}
	return ""
}

// composeHintForWidth 在给定右侧剩余宽度下逐档降级生成底部常驻操作提示。
func composeHintForWidth(running bool, avail int) string {
	full := "type / for commands · click ▸ to expand"
	if running {
		full = "esc to interrupt · " + full
	}
	short := "/ commands · click ▸"
	if running {
		short = "esc interrupt · / · click ▸"
	}
	tiny := "/ · ▸"
	if running {
		tiny = "esc · / · ▸"
	}
	for _, h := range []string{full, short, tiny} {
		if xansi.StringWidth(h) <= avail {
			return noticeSub(h)
		}
	}
	return noticeSub("▸")
}
