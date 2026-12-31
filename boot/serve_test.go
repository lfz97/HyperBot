package boot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/adapter/httpapi"
	"HyperBot/service/adapter/im"
	"HyperBot/service/api"
	"HyperBot/service/gateway"
	"HyperBot/service/layout"
)

func TestBuildIMRuntimeUnifiedRoutes(t *testing.T) {
	t.Setenv("TEST_BOOT_QQ_SECRET", "env-secret-ok")
	t.Setenv("TEST_BOOT_TG_TOKEN", "123456789:env-tg-secret")

	cfg := &adapter.IMConfig{
		Channels: map[string]adapter.IMChannelConfig{
			"dt-shared": {
				Type:    api.IMPlatformDingTalk,
				Enabled: true,
				Options: map[string]string{
					api.IMFieldClientID:     "ding-app-10",
					api.IMFieldClientSecret: "${TEST_BOOT_QQ_SECRET}",
					api.IMFieldRobotCode:    "robot-10",
				},
			},
			"tg-extra": {
				Type:    api.IMPlatformTelegram,
				Enabled: true,
				Options: map[string]string{
					api.IMFieldBotToken: "${TEST_BOOT_TG_TOKEN}",
					api.IMFieldProxy:    "http://127.0.0.1:8080",
				},
				AllowUsers: []string{"42"},
			},
			"qq-off": {
				Type:    api.IMPlatformQQ,
				Enabled: false,
				Options: map[string]string{
					api.IMFieldAppID:     "102000011",
					api.IMFieldAppSecret: "ignored",
				},
			},
			"qq-unrouted": {
				Type:    api.IMPlatformQQ,
				Enabled: true,
				Options: map[string]string{
					api.IMFieldAppID:     "102000012",
					api.IMFieldAppSecret: "unused",
				},
			},
		},
		Routes: []adapter.IMRouteConfig{
			{Channel: "dt-shared", ChatType: "c2c", AgentID: "main"},
			{Channel: "dt-shared", ChatType: "group", AgentID: "ops"},
			{Channel: "dt-shared", ChatType: "group", PeerID: "vip-g1", AgentID: "main"},
			{Channel: "tg-extra", AgentID: "main"},
			{Channel: "qq-off", ChatType: "c2c", AgentID: "ops"},
		},
	}

	bindings, routes, err := buildIMRuntime(cfg, nil)
	if err != nil {
		t.Fatalf("buildIMRuntime: %v", err)
	}
	if len(bindings) != 2 {
		t.Fatalf("bindings len = %d, want 2 (dt-shared instantiated once + tg-extra)", len(bindings))
	}
	if bindings[0].Channel.ID() != "dingtalk:ding-app-10" || bindings[0].AgentID != "" || bindings[0].SenderIDLabel != "staff_id" {
		t.Fatalf("bindings[0] = (id=%q, agent=%q, label=%q)", bindings[0].Channel.ID(), bindings[0].AgentID, bindings[0].SenderIDLabel)
	}
	if _, ok := bindings[0].Channel.(im.DirectChannel); !ok {
		t.Fatal("dingtalk channel must implement im.DirectChannel")
	}
	if _, ok := bindings[0].Channel.(im.GroupChannel); !ok {
		t.Fatal("dingtalk channel must implement im.GroupChannel")
	}
	if bindings[1].Channel.ID() != "telegram:123456789" || bindings[1].AgentID != "" || bindings[1].SenderIDLabel != "user_id" {
		t.Fatalf("bindings[1] = (id=%q, agent=%q, label=%q)", bindings[1].Channel.ID(), bindings[1].AgentID, bindings[1].SenderIDLabel)
	}
	if _, ok := bindings[1].Channel.(im.DirectChannel); !ok {
		t.Fatal("telegram channel must implement im.DirectChannel")
	}
	if _, ok := bindings[1].Channel.(im.GroupChannel); ok {
		t.Fatal("telegram channel must not implement im.GroupChannel yet")
	}
	if len(routes) != 4 {
		t.Fatalf("routes len = %d, want 4 (disabled qq-off skipped): %+v", len(routes), routes)
	}
	if routes[0].ChannelID != "dingtalk:ding-app-10" || routes[0].ChatType != "c2c" || routes[0].AgentID != "main" {
		t.Fatalf("routes[0] = %+v", routes[0])
	}
	if routes[1].ChatType != "group" || routes[1].AgentID != "ops" {
		t.Fatalf("routes[1] = %+v", routes[1])
	}
	if routes[2].PeerID != "vip-g1" || routes[2].AgentID != "main" {
		t.Fatalf("routes[2] = %+v", routes[2])
	}
	if routes[3].ChannelID != "telegram:123456789" || routes[3].ChatType != "" || routes[3].AgentID != "main" {
		t.Fatalf("routes[3] = %+v", routes[3])
	}

	// 未知渠道名报错
	badRoute := cfg.Clone()
	badRoute.Routes = append(badRoute.Routes, adapter.IMRouteConfig{Channel: "ghost", AgentID: "main"})
	if _, _, err := buildIMRuntime(badRoute, nil); err == nil || !strings.Contains(err.Error(), "unknown channel") {
		t.Fatalf("expected unknown route channel error, got %v", err)
	}

	// 环境变量未设置导致密钥解析为空时报错
	badSecret := cfg.Clone()
	tgCh := badSecret.Channels["tg-extra"]
	tgCh.SetOption(api.IMFieldBotToken, "${MISSING_BOOT_TG_TOKEN}")
	badSecret.Channels["tg-extra"] = tgCh
	if _, _, err := buildIMRuntime(badSecret, nil); err == nil || !strings.Contains(err.Error(), "bot_token") {
		t.Fatalf("expected empty bot_token error, got %v", err)
	}
}

func TestBuildIMRuntimeQQAndDingTalkSecretValidation(t *testing.T) {
	t.Setenv("TEST_BOOT_QQ_SECRET", "env-secret-ok")
	t.Setenv("TEST_BOOT_DT_SECRET", "dt-env-secret-ok")

	qqCfg := &adapter.IMConfig{
		Channels: map[string]adapter.IMChannelConfig{
			"qq-main": {
				Type:    api.IMPlatformQQ,
				Enabled: true,
				Options: map[string]string{
					api.IMFieldAppID:     "102000001",
					api.IMFieldAppSecret: "${MISSING_BOOT_QQ_SECRET}",
				},
			},
		},
		Routes: []adapter.IMRouteConfig{{Channel: "qq-main", AgentID: "main"}},
	}
	if _, _, err := buildIMRuntime(qqCfg, nil); err == nil || !strings.Contains(err.Error(), "app_secret") {
		t.Fatalf("expected empty app_secret error, got %v", err)
	}

	dtCfg := &adapter.IMConfig{
		Channels: map[string]adapter.IMChannelConfig{
			"dt-main": {
				Type:    api.IMPlatformDingTalk,
				Enabled: true,
				Options: map[string]string{
					api.IMFieldClientID:     "ding-app-1",
					api.IMFieldClientSecret: "${TEST_BOOT_DT_SECRET}",
					api.IMFieldRobotCode:    "robot-1",
				},
			},
		},
		Routes: []adapter.IMRouteConfig{{Channel: "dt-main", AgentID: "main"}},
	}
	bindings, _, err := buildIMRuntime(dtCfg, nil)
	if err != nil || len(bindings) != 1 || bindings[0].Channel.ID() != "dingtalk:ding-app-1" {
		t.Fatalf("buildIMRuntime(dingtalk) = (%+v, %v)", bindings, err)
	}
	ch := dtCfg.Channels["dt-main"]
	ch.SetOption(api.IMFieldRobotCode, "")
	dtCfg.Channels["dt-main"] = ch
	if _, _, err := buildIMRuntime(dtCfg, nil); err == nil || !strings.Contains(err.Error(), "robot_code") {
		t.Fatalf("expected empty robot_code error, got %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestDiscoverHealthyDaemonStrictClientGuard(t *testing.T) {
	cfgDir := t.TempDir()

	// 1. daemon.json 不存在 -> 严格报错提示先启动 HyperBot serve。
	if _, err := discoverHealthyDaemon(cfgDir, nil); err == nil || !strings.Contains(err.Error(), "HyperBot serve") {
		t.Fatalf("missing daemon.json err = %v, want HyperBot serve hint", err)
	}

	// 2. daemon.json 存在但指向的 Daemon 不可达 -> 拒绝回退内嵌并提示启动 HyperBot serve。
	daemonPath := filepath.Join(cfgDir, layout.DaemonStateFile)
	if err := httpapi.WriteDaemonInfo(daemonPath, httpapi.DaemonInfo{
		PID:       99999,
		Addr:      "127.0.0.1:19999",
		Token:     "tok-1",
		StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	failHC := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	})}
	if _, err := discoverHealthyDaemon(cfgDir, failHC); err == nil || !strings.Contains(err.Error(), "HyperBot serve") {
		t.Fatalf("unhealthy daemon err = %v, want HyperBot serve hint", err)
	}

	// 3. 当 Daemon 健康时正常返回发现信息。
	srv := httpapi.NewServer(nil, "tok-1")
	okHC := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		res := rec.Result()
		res.Request = r
		return res, nil
	})}
	info, err := discoverHealthyDaemon(cfgDir, okHC)
	if err != nil || info.Addr != "127.0.0.1:19999" || info.Token != "tok-1" {
		t.Fatalf("healthy discover = (%+v, %v)", info, err)
	}
}

func TestHeadlessServeSupportsUnconfiguredStartAndZeroIMAdapters(t *testing.T) {
	root := t.TempDir()
	homeDir := filepath.Join(root, layout.HomeFolder)
	store := gateway.NewConfigStore(gateway.StoreOptions{
		HomeDir:   homeDir,
		DBPath:    layout.NewHome(homeDir).GatewayDB(),
		WorkDir:   root,
		OutputDir: filepath.Join(root, "output"),
	})
	t.Cleanup(func() { _ = store.Close() })
	gw := gateway.New(gateway.Options{Store: store})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatalf("Init in unconfigured dir: %v", err)
	}
	if bs := gw.Bootstrap(); !bs.Ready || bs.HasModels || len(bs.Agents) != 0 {
		t.Fatalf("Bootstrap() = %+v, want Ready=true HasModels=false Agents=[]", bs)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- adapter.RunAll(ctx)
	}()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("adapter.RunAll with 0 adapters failed: %v", err)
	}
}

func TestResolveServeSettingsPrecedence(t *testing.T) {
	cfgPath := layout.DefaultHome(t.TempDir()).HTTPConfig()
	httpStore := adapter.NewHTTPConfigStore(cfgPath)

	// 1. 首次自动落盘 adapters/http/config.json 并复用同一固定端口与 token。
	addr1, tok1, err := resolveServeSettings(httpStore, ServeOptions{})
	if err != nil {
		t.Fatalf("resolveServeSettings(1): %v", err)
	}
	if addr1 != adapter.DefaultHTTPAddr || len(tok1) != 64 {
		t.Fatalf("initial settings = (%q, len=%d)", addr1, len(tok1))
	}
	addr2, tok2, err := resolveServeSettings(httpStore, ServeOptions{})
	if err != nil || addr2 != addr1 || tok2 != tok1 {
		t.Fatalf("reused settings = (%q, %q, %v), want (%q, %q)", addr2, tok2, err, addr1, tok1)
	}

	// 2. CLI --addr / --token 临时覆盖本次生效值，但不改写磁盘上的 config.json。
	t.Setenv("TEST_CLI_SERVE_TOKEN", "cli-override-secret")
	ovAddr, ovTok, err := resolveServeSettings(httpStore, ServeOptions{
		Addr:  "0.0.0.0:19000",
		Token: "${TEST_CLI_SERVE_TOKEN}",
	})
	if err != nil || ovAddr != "0.0.0.0:19000" || ovTok != "cli-override-secret" {
		t.Fatalf("override settings = (%q, %q, %v)", ovAddr, ovTok, err)
	}
	afterAddr, afterTok, err := resolveServeSettings(httpStore, ServeOptions{})
	if err != nil || afterAddr != addr1 || afterTok != tok1 {
		t.Fatalf("CLI override must not mutate http config: got (%q, %q, %v), want (%q, %q)", afterAddr, afterTok, err, addr1, tok1)
	}

	// 3. 非法 CLI --addr 或含空白 --token 应由 HTTPConfig.Validate 提前拦截。
	if _, _, err := resolveServeSettings(httpStore, ServeOptions{Addr: "invalid-addr"}); err == nil {
		t.Fatal("expected invalid CLI --addr to fail validation")
	}
	if _, _, err := resolveServeSettings(httpStore, ServeOptions{Token: "bad token"}); err == nil {
		t.Fatal("expected CLI --token with whitespace to fail validation")
	}
}
