package boot

import (
	"strings"
	"testing"

	"HyperBot/service/api"
	"HyperBot/service/gateway"
)

func TestBuildChannelBindings(t *testing.T) {
	t.Setenv("TEST_BOOT_QQ_SECRET", "env-secret-ok")
	cfg := &gateway.GatewayConfig{
		Channels: map[string]gateway.IMChannelConfig{
			"qq-main": {
				Type:       api.IMPlatformQQ,
				Enabled:    true,
				AppID:      "102000001",
				AppSecret:  "${TEST_BOOT_QQ_SECRET}",
				AllowUsers: []string{"u1"},
			},
			"qq-disabled": {
				Type:      api.IMPlatformQQ,
				Enabled:   false,
				AppID:     "102000002",
				AppSecret: "ignored",
			},
			"qq-unbound": {
				Type:      api.IMPlatformQQ,
				Enabled:   true,
				AppID:     "102000003",
				AppSecret: "unused",
			},
		},
		IMBindings: map[string]string{
			"main": "qq-main",
			"ops":  "qq-disabled",
		},
	}

	bindings, err := buildChannelBindings(cfg, nil)
	if err != nil {
		t.Fatalf("buildChannelBindings: %v", err)
	}
	if len(bindings) != 1 {
		t.Fatalf("bindings len = %d, want 1 (enabled and bound only): %+v", len(bindings), bindings)
	}
	b := bindings[0]
	if b.AgentID != "main" || b.Channel.ID() != "qq:102000001" || b.Channel.Platform() != api.IMPlatformQQ {
		t.Fatalf("unexpected binding: agent=%q id=%q platform=%q", b.AgentID, b.Channel.ID(), b.Channel.Platform())
	}

	// 环境变量未设置导致密钥解析为空时报错
	badSecret := cfg.Clone()
	ch := badSecret.Channels["qq-main"]
	ch.AppSecret = "${MISSING_BOOT_QQ_SECRET}"
	badSecret.Channels["qq-main"] = ch
	if _, err := buildChannelBindings(badSecret, nil); err == nil || !strings.Contains(err.Error(), "app_secret") {
		t.Fatalf("expected empty secret error, got %v", err)
	}

	// 未知渠道名报错
	badRef := cfg.Clone()
	badRef.IMBindings["main"] = "missing"
	if _, err := buildChannelBindings(badRef, nil); err == nil || !strings.Contains(err.Error(), "unknown channel") {
		t.Fatalf("expected unknown channel error, got %v", err)
	}
}
