package engine

import (
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestEnvelopeCodecAndParsePolicies(t *testing.T) {
	t.Run("view event hidden (new and legacy)", func(t *testing.T) {
		for _, raw := range []string{
			FormatSystemEvent(EventKindView, "attached 1 image"),
			ViewMarkerPrefix + "1 image",
		} {
			p := ParseUserMessage(raw)
			if len(p.Records) != 0 || p.MemoryQuery != "" || p.TitleText != "" || p.Ack != SteerAckNone {
				t.Fatalf("ParseUserMessage(%q) = %+v, want hidden empty", raw, p)
			}
			if !IsViewMarker(raw) {
				t.Fatalf("IsViewMarker(%q) = false, want true", raw)
			}
			if !isHiddenUserRecord(model.NewUserMessage(raw)) {
				t.Fatalf("isHiddenUserRecord(%q) = false, want true", raw)
			}
		}
	})

	t.Run("schedule event hidden and preview extracted", func(t *testing.T) {
		raw := WrapSystemEvent(EventKindSchedule, "[Schedule 2026-12-28 09:00:00] 任务: 巡检\n[Output]\ndisk 95% full")
		p := ParseUserMessage(raw)
		if len(p.Records) != 0 || p.MemoryQuery != "" || p.TitleText != "" || p.Ack != SteerAckNone {
			t.Fatalf("schedule should be completely hidden: %+v", p)
		}
		// 幂等包裹
		if again := WrapSystemEvent(EventKindSchedule, raw); again != raw {
			t.Fatalf("WrapSystemEvent not idempotent: got %q want %q", again, raw)
		}
		if prev := ExtractSystemEventPreview(raw); !strings.Contains(prev, "任务: 巡检") || strings.Contains(prev, "disk 95%") {
			t.Fatalf("ExtractSystemEventPreview = %q, want first header line only", prev)
		}
	})

	t.Run("taskrun status-only projects as RecSystem", func(t *testing.T) {
		body := FormatTaskRunEventBody([]TaskRunEvent{
			{RunID: "run-1", AgentName: "Worker", Status: "completed", Elapsed: "12s"},
			{RunID: "run-2", AgentName: "Worker", Status: "failed", Elapsed: "5s", Error: "boom"},
		})
		raw := FormatSystemEvent(EventKindTaskRun, body)
		p := ParseUserMessage(raw)
		if len(p.Records) != 1 || p.Records[0].Type != RecSystem {
			t.Fatalf("taskrun records = %+v, want single RecSystem", p.Records)
		}
		if !strings.Contains(p.Records[0].Text, "run-1") || !strings.Contains(p.Records[0].Text, "run-2") || strings.Contains(p.Records[0].Text, "get_task_run") {
			t.Fatalf("RecSystem text should compact bullet statuses only, got %q", p.Records[0].Text)
		}
		if p.MemoryQuery != "" || p.TitleText != "" || p.Ack != SteerAckWorker {
			t.Fatalf("taskrun parsed metadata = %+v", p)
		}
	})

	t.Run("Plan A merged taskrun + user steer", func(t *testing.T) {
		merged := ComposeSteerPrompt([]TaskRunEvent{
			{RunID: "run-a", AgentName: "Worker", Status: "completed", Elapsed: "8s"},
		}, []string{"first follow-up", "second follow-up"})
		p := ParseUserMessage(merged)
		if len(p.Records) != 2 || p.Records[0].Type != RecSystem || p.Records[1].Type != RecUser {
			t.Fatalf("merged records = %+v, want [RecSystem, RecUser]", p.Records)
		}
		wantUser := "first follow-up\n\nsecond follow-up"
		if p.Records[1].Text != wantUser || p.MemoryQuery != wantUser || p.TitleText != wantUser {
			t.Fatalf("merged user projection = %+v, want %q", p, wantUser)
		}
		if p.Ack != (SteerAckWorker | SteerAckUser) {
			t.Fatalf("merged ack = %v, want SteerAckWorker|SteerAckUser", p.Ack)
		}
	})

	t.Run("escaping close tag and unknown kind fallback", func(t *testing.T) {
		raw := FormatSystemEvent("custom_kind", "value with </hyperbot-event> inside")
		p := ParseUserMessage(raw)
		if len(p.Records) != 1 || p.Records[0].Type != RecSystem || !strings.Contains(p.Records[0].Text, "</hyperbot-event>") {
			t.Fatalf("unknown kind fallback = %+v", p)
		}
		if p.MemoryQuery != "" || p.Ack != SteerAckNone {
			t.Fatalf("unknown kind metadata = %+v", p)
		}
	})
}
