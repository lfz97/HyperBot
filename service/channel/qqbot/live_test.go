package qqbot

import (
	"context"
	"os"
	"testing"
	"time"

	"HyperBot/service/gateway"
)

func TestLiveQQBotHandshake(t *testing.T) {
	appID := os.Getenv("QQBOT_LIVE_APP_ID")
	appSecret := os.Getenv("QQBOT_APP_SECRET")
	if appID == "" || appSecret == "" {
		t.Skip("set QQBOT_LIVE_APP_ID and QQBOT_APP_SECRET to run live QQ Bot handshake")
	}

	readyCh := make(chan string, 1)
	ch, err := New(Config{
		ID:        "qq:live-test",
		AppID:     appID,
		AppSecret: appSecret,
		OnReady: func(botID, username string) {
			select {
			case readyCh <- username + " (" + botID + ")":
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- ch.Start(ctx, func(context.Context, gateway.InboundMessage) {})
	}()

	select {
	case bot := <-readyCh:
		t.Logf("live READY received for bot %s", bot)
		cancel()
	case err := <-done:
		t.Fatalf("Start exited before READY: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for live READY")
	}

	if err := <-done; err != nil {
		t.Fatalf("Start shutdown error: %v", err)
	}
}
