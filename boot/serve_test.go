package boot

import (
	"strings"
	"testing"

	"HyperBot/service/api"
	"HyperBot/service/gateway"
)

func TestBuildChannelBindings(t *testing.T) {
	t.Setenv("TEST_BOOT_QQ_SECRET", "env-secret-ok")
	t.Setenv("TEST_BOOT_TG_TOKEN", "123456789:env-tg-secret")
	cfg := &gateway.GatewayConfig{
		Channels: map[string]gateway.IMChannelConfig{
			"qq-main": {
				Type:       api.IMPlatformQQ,
				Enabled:    true,
				AppID:      "102000001",
				AppSecret:  "${TEST_BOOT_QQ_SECRET}",
				AllowUsers: []string{"u1"},
			},
			"tg-main": {
				Type:       api.IMPlatformTelegram,
				Enabled:    true,
				BotToken:   "${TEST_BOOT_TG_TOKEN}",
				Proxy:      "http://127.0.0.1:8080",
				AllowUsers: []string{"42"},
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
			"tg":   "tg-main",
		},
	}

	bindings, err := buildChannelBindings(cfg, nil)
	if err != nil {
		t.Fatalf("buildChannelBindings: %v", err)
	}
	if len(bindings) != 2 {
		t.Fatalf("bindings len = %d, want 2 (enabled and bound only): %+v", len(bindings), bindings)
	}
	// IMBindings keys sorted: "main", "tg"
	b := bindings[0]
	if b.AgentID != "main" || b.Channel.ID() != "qq:102000001" || b.Channel.Platform() != api.IMPlatformQQ {
		t.Fatalf("unexpected qq binding: agent=%q id=%q platform=%q", b.AgentID, b.Channel.ID(), b.Channel.Platform())
	}
	tb := bindings[1]
	if tb.AgentID != "tg" || tb.Channel.ID() != "telegram:123456789" || tb.Channel.Platform() != api.IMPlatformTelegram {
		t.Fatalf("unexpected telegram binding: agent=%q id=%q platform=%q", tb.AgentID, tb.Channel.ID(), tb.Channel.Platform())
	}

	// 环境变量未设置导致 QQ 密钥解析为空时报错
	badSecret := cfg.Clone()
	ch := badSecret.Channels["qq-main"]
	ch.AppSecret = "${MISSING_BOOT_QQ_SECRET}"
	badSecret.Channels["qq-main"] = ch
	if _, err := buildChannelBindings(badSecret, nil); err == nil || !strings.Contains(err.Error(), "app_secret") {
		t.Fatalf("expected empty app_secret error, got %v", err)
	}

	// 环境变量未设置导致 Telegram bot_token 解析为空时报错
	badTGSecret := cfg.Clone()
	tgCh := badTGSecret.Channels["tg-main"]
	tgCh.BotToken = "${MISSING_BOOT_TG_TOKEN}"
	badTGSecret.Channels["tg-main"] = tgCh
	if _, err := buildChannelBindings(badTGSecret, nil); err == nil || !strings.Contains(err.Error(), "bot_token") {
		t.Fatalf("expected empty bot_token error, got %v", err)
	}

	// 未知渠道名报错
	badRef := cfg.Clone()
	badRef.IMBindings["main"] = "missing"
	if _, err := buildChannelBindings(badRef, nil); err == nil || !strings.Contains(err.Error(), "unknown channel") {
		t.Fatalf("expected unknown channel error, got %v", err)
	}
}
