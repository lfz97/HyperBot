package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/layout"
)

func TestGatewayDeleteAgentGuardsEvictionAndRoomCleanup(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-del"
	cfg.Models[DefaultModelPreset] = m
	cfg.Models["alt"] = config.Model{
		Model: "alt-model", BaseURL: "https://alt.example", APIKey: "sk-alt", APIType: config.APITypeOpenAI,
	}
	cfg.Agents["ops"] = AgentConfig{Name: "OpsBot", Model: "alt"}
	store, _ := newTestConfigStore(t, cfg)
	home := layout.NewHome(store.homeDir())

	mainEng := newFakeEngine()
	opsEng := newFakeEngine()
	started := make(chan struct{})
	release := make(chan struct{})
	opsEng.runHandler = func(ctx context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		close(started)
		select {
		case <-release:
			return engine.TurnOutcomeCompleted
		case <-ctx.Done():
			return engine.TurnOutcomeCancelled
		}
	}

	hookBlocked := false
	gw := New(Options{
		Store: store,
		EngineFactory: func(id string, _ EngineOptions) Engine {
			if id == "ops" {
				return opsEng
			}
			return mainEng
		},
		BeforeAgentDelete: func(agentID string) error {
			if hookBlocked && agentID == "ops" {
				return errors.New("agent ops is bound to IM channel")
			}
			return nil
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	// Write a persona file under agents/ops/ to verify DeleteAgent preserves data files.
	opsSoul := home.Agent("ops").Soul()
	if err := os.WriteFile(opsSoul, []byte("# Ops Soul\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unknown agent rejected.
	if err := gw.DeleteAgent("ghost"); err == nil {
		t.Fatal("DeleteAgent(ghost) must fail")
	}

	// Deleting model preset referenced by ops must fail.
	if err := gw.DeleteModelPreset("alt"); err == nil {
		t.Fatal("DeleteModelPreset(alt) must fail while referenced by ops")
	}

	// Busy agent rejected with busy_agent notice.
	opsKey := api.SessionKey{AgentID: "ops", UserID: "u1", SessionID: "s-ops"}
	if _, _, ok := gw.Submit(opsKey, "work"); !ok {
		t.Fatal("Submit(ops) failed")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("ops turn did not start")
	}
	if err := gw.DeleteAgent("ops"); err == nil {
		t.Fatal("DeleteAgent(ops) while busy must fail")
	}
	if n := readNotice(t, newTestView(gw, "s-main")); n.Code != api.NoticeCodeBusyAgent || n.Params["agents"] != "ops" {
		t.Fatalf("busy delete notice = %+v, want busy_agent(ops)", n)
	}
	close(release)
	waitKeyIdle(t, gw, opsKey)

	// Hook blocks deletion cleanly without evicting engine or room.
	hookBlocked = true
	if err := gw.DeleteAgent("ops"); err == nil || !strings.Contains(err.Error(), "IM channel") {
		t.Fatalf("DeleteAgent(ops) with blocking hook = %v", err)
	}
	if _, sh := fakeStats(opsEng); sh != 0 {
		t.Fatalf("blocked DeleteAgent must not shut down engine, shutdowns=%d", sh)
	}

	// Once hook allows, DeleteAgent removes ops from catalog/DB, shuts down engine, cleans room, preserves disk dir.
	hookBlocked = false
	if err := gw.DeleteAgent("ops"); err != nil {
		t.Fatalf("DeleteAgent(ops): %v", err)
	}
	if containsString(testAgentIDs(gw), "ops") {
		t.Fatalf("ops must be removed from catalog, got %v", testAgentIDs(gw))
	}
	if _, sh := fakeStats(opsEng); sh != 1 {
		t.Fatalf("deleted ops engine shutdowns = %d, want 1", sh)
	}
	gw.mu.Lock()
	_, roomLeft := gw.rooms[opsKey]
	gw.mu.Unlock()
	if roomLeft {
		t.Fatal("deleted agent room must be removed from gw.rooms")
	}
	if _, err := os.Stat(opsSoul); err != nil {
		t.Fatalf("DeleteAgent must keep agents/ops/SOUL.md: %v", err)
	}
	if n := readNotice(t, newTestView(gw, "s-main")); n.Code != api.NoticeCodeAgentDeleted || n.Params[api.NoticeParamAgentID] != "ops" {
		t.Fatalf("delete notice = %+v, want agent_deleted(ops)", n)
	}

	// Now "alt" model preset is unreferenced and can be deleted cleanly.
	if err := gw.DeleteModelPreset("alt"); err != nil {
		t.Fatalf("DeleteModelPreset(alt): %v", err)
	}
	if n := readNotice(t, newTestView(gw, "s-main")); n.Code != api.NoticeCodeModelDeleted || n.Params["preset"] != "alt" {
		t.Fatalf("model delete notice = %+v, want model_deleted(alt)", n)
	}

	// Cannot delete the last remaining agent.
	if err := gw.DeleteAgent(testAgentID); err == nil {
		t.Fatal("DeleteAgent must refuse deleting the last remaining agent")
	}
}

func TestGatewayReloadRefusesCorruptObservabilityAndEmptyAgents(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-reload"
	cfg.Models[DefaultModelPreset] = m
	store, _ := newTestConfigStore(t, cfg)
	home := layout.NewHome(store.homeDir())

	gw := New(Options{
		Store:         store,
		EngineFactory: func(string, EngineOptions) Engine { return newFakeEngine() },
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	obsPath := home.ObservabilityConfig()
	if err := os.MkdirAll(filepath.Dir(obsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(obsPath, []byte(`{broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gw.Reload(""); err == nil {
		t.Fatal("Reload with corrupt observability.json must fail")
	}
	if n := readNotice(t, newTestView(gw, "s-err")); n.Code != api.NoticeCodeConfigReloadFailed {
		t.Fatalf("notice = %+v, want config_reload_failed", n)
	}
	if !containsString(testAgentIDs(gw), testAgentID) {
		t.Fatal("failed Reload must preserve running catalog")
	}
}

func TestGatewayHasAgentFalseDuringDelete(t *testing.T) {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-del-race"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["ops"] = AgentConfig{Name: "Ops", Model: DefaultModelPreset}
	store, _ := newTestConfigStore(t, cfg)

	gw := New(Options{
		Store:         store,
		EngineFactory: func(string, EngineOptions) Engine { return newFakeEngine() },
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	var hasDuringHook bool
	gw.SetBeforeAgentDelete(func(agentID string) error {
		hasDuringHook = gw.HasAgent(agentID)
		return errors.New("blocked by IM channel")
	})
	if err := gw.DeleteAgent("ops"); err == nil {
		t.Fatal("expected DeleteAgent(ops) to fail from BeforeAgentDelete hook")
	}
	if hasDuringHook {
		t.Fatal("HasAgent(ops) must return false while BeforeAgentDelete is executing")
	}
	if !gw.HasAgent("ops") {
		t.Fatal("HasAgent(ops) must return true again after DeleteAgent aborts")
	}
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
