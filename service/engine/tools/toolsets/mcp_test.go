package toolsets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

type stubBrokerCallable struct {
	decl     *tool.Declaration
	metadata tool.ToolMetadata
	callFn   func(context.Context, []byte) (any, error)
}

func (s *stubBrokerCallable) Declaration() *tool.Declaration  { return s.decl }
func (s *stubBrokerCallable) ToolMetadata() tool.ToolMetadata { return s.metadata }
func (s *stubBrokerCallable) Call(ctx context.Context, jsonArgs []byte) (any, error) {
	return s.callFn(ctx, jsonArgs)
}

func findBrokerTool(t *testing.T, tools []tool.Tool, name string) tool.CallableTool {
	t.Helper()
	for _, tl := range tools {
		if tl != nil && tl.Declaration() != nil && tl.Declaration().Name == name {
			ct, ok := tl.(tool.CallableTool)
			if !ok {
				t.Fatalf("broker tool %q does not implement CallableTool", name)
			}
			return ct
		}
	}
	t.Fatalf("broker tool %q not found", name)
	return nil
}

func TestMCPBrokerToolsEmptyAndRegistration(t *testing.T) {
	if got := MCPBrokerTools(nil); got != nil {
		t.Fatalf("MCPBrokerTools(nil) = %v, want nil", got)
	}
	if got := MCPBrokerTools([]config.NamedMCP{
		{ID: "off", Config: config.MCPServer{Enabled: false, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:8080/mcp"}},
		{ID: "   ", Config: config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:8080/mcp"}},
	}); got != nil {
		t.Fatalf("MCPBrokerTools with only disabled/empty-id entries = %v, want nil", got)
	}

	tools := MCPBrokerTools([]config.NamedMCP{
		{
			ID: "  docs  ",
			Config: config.MCPServer{
				Enabled:     true,
				Type:        config.MCPTypeStreamableHTTP,
				Endpoint:    "http://127.0.0.1:8080/mcp",
				Description: "docs search",
			},
		},
		{
			ID: "disabled",
			Config: config.MCPServer{
				Enabled:  false,
				Type:     config.MCPTypeStreamableHTTP,
				Endpoint: "http://127.0.0.1:8081/mcp",
			},
		},
		{
			ID: "events",
			Config: config.MCPServer{
				Enabled:     true,
				Type:        config.MCPTypeSSE,
				Endpoint:    "http://127.0.0.1:8082/sse",
				Description: "sse stream",
				Timeout:     30,
			},
		},
		{
			ID: "docs", // duplicate must be skipped preserving first-seen
			Config: config.MCPServer{
				Enabled:     true,
				Type:        config.MCPTypeStreamableHTTP,
				Endpoint:    "http://127.0.0.1:9999/mcp",
				Description: "duplicate ignored",
			},
		},
		{
			ID: "fetch",
			Config: config.MCPServer{
				Enabled:     true,
				Type:        config.MCPTypeStdin,
				Command:     "uvx",
				Args:        []string{"mcp-server-fetch"},
				Description: "fetch helper",
				Timeout:     45,
			},
		},
	})
	if len(tools) != 4 {
		t.Fatalf("MCPBrokerTools returned %d tools, want 4", len(tools))
	}

	wantNames := []string{
		MCPListServersToolName,
		MCPListToolsToolName,
		MCPInspectToolsToolName,
		MCPCallToolName,
	}
	gotNames := make([]string, len(tools))
	for i, tl := range tools {
		gotNames[i] = tl.Declaration().Name
	}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("broker tool names = %v, want %v", gotNames, wantNames)
	}

	listServers := findBrokerTool(t, tools, MCPListServersToolName)
	rawRes, err := listServers.Call(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatalf("mcp_list_servers failed: %v", err)
	}
	rawJSON, err := json.Marshal(rawRes)
	if err != nil {
		t.Fatalf("marshal list_servers output: %v", err)
	}
	var parsed struct {
		Servers []struct {
			Name        string `json:"name"`
			Transport   string `json:"transport"`
			Description string `json:"description"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		t.Fatalf("unmarshal list_servers output: %v", err)
	}
	if len(parsed.Servers) != 3 {
		t.Fatalf("mcp_list_servers count = %d, want 3 (%+v)", len(parsed.Servers), parsed.Servers)
	}
	// mcpbroker sorts named servers lexicographically.
	if parsed.Servers[0].Name != "docs" || parsed.Servers[0].Transport != "streamable" || parsed.Servers[0].Description != "docs search" ||
		parsed.Servers[1].Name != "events" || parsed.Servers[1].Transport != "sse" || parsed.Servers[1].Description != "sse stream" ||
		parsed.Servers[2].Name != "fetch" || parsed.Servers[2].Transport != "stdio" || parsed.Servers[2].Description != "fetch helper" {
		t.Fatalf("unexpected mcp_list_servers output: %+v", parsed.Servers)
	}

	// SSRF guard: ad-hoc HTTP selectors must be rejected across discovery/inspection/call tools.
	for _, tc := range []struct {
		tool string
		args string
	}{
		{MCPListToolsToolName, `{"selector":"http://127.0.0.1:1/mcp"}`},
		{MCPInspectToolsToolName, `{"selector":"http://127.0.0.1:1/mcp","tools":["ping"]}`},
		{MCPCallToolName, `{"selector":"http://127.0.0.1:1/mcp.ping","arguments":{}}`},
	} {
		tl := findBrokerTool(t, tools, tc.tool)
		_, callErr := tl.Call(context.Background(), []byte(tc.args))
		if callErr == nil || !strings.Contains(callErr.Error(), "ad-hoc HTTP MCP is disabled") {
			t.Fatalf("%s ad-hoc call err = %v, want substring %q", tc.tool, callErr, "ad-hoc HTTP MCP is disabled")
		}
	}
}

func TestNamedMCPToConnectionConfigSeparation(t *testing.T) {
	stdioConn := namedMCPToConnectionConfig(config.MCPServer{
		Enabled:     true,
		Type:        config.MCPTypeStdin,
		Endpoint:    "http://should-be-omitted.example/mcp",
		Headers:     map[string]string{"Authorization": "Bearer secret"},
		Command:     "uvx",
		Args:        []string{"mcp-server-fetch"},
		Description: "stdio server",
		Timeout:     45,
	})
	if stdioConn.Transport != "stdio" || stdioConn.Command != "uvx" || !slices.Equal(stdioConn.Args, []string{"mcp-server-fetch"}) ||
		stdioConn.Timeout != 45*time.Second || stdioConn.Description != "stdio server" {
		t.Fatalf("unexpected stdio ConnectionConfig: %+v", stdioConn)
	}
	if stdioConn.ServerURL != "" || stdioConn.Headers != nil {
		t.Fatalf("stdio ConnectionConfig must never set ServerURL or Headers: %+v", stdioConn)
	}

	httpConn := namedMCPToConnectionConfig(config.MCPServer{
		Enabled:     true,
		Type:        config.MCPTypeStreamableHTTP,
		Endpoint:    "https://mcp.example.com/mcp",
		Headers:     map[string]string{"Authorization": "Bearer tok"},
		Command:     "should-be-omitted",
		Args:        []string{"--ignored"},
		Description: "http server",
	})
	if httpConn.Transport != string(config.MCPTypeStreamableHTTP) || httpConn.ServerURL != "https://mcp.example.com/mcp" ||
		httpConn.Headers["Authorization"] != "Bearer tok" || httpConn.Timeout != defaultMCPTimeout || httpConn.Description != "http server" {
		t.Fatalf("unexpected http ConnectionConfig: %+v", httpConn)
	}
	if httpConn.Command != "" || httpConn.Args != nil {
		t.Fatalf("http ConnectionConfig must never set Command or Args: %+v", httpConn)
	}
}

func TestFriendlyBrokerToolTimeoutAndCancelHandling(t *testing.T) {
	wantMeta := tool.ToolMetadata{ReadOnly: true, OpenWorld: true, ConcurrencySafe: true}
	var retErr error
	inner := &stubBrokerCallable{
		decl:     &tool.Declaration{Name: MCPCallToolName},
		metadata: wantMeta,
		callFn: func(context.Context, []byte) (any, error) {
			return "partial", retErr
		},
	}
	ft := &friendlyBrokerTool{
		inner: inner,
		timeouts: map[string]time.Duration{
			"docs":    2 * time.Minute,
			"docs.v2": 45 * time.Second,
			"events":  30 * time.Second,
			"flat":    40 * time.Millisecond,
		},
	}
	if ft.Declaration().Name != MCPCallToolName || ft.ToolMetadata() != wantMeta || ft.Original() != inner || !ft.IsConcurrencySafe() {
		t.Fatalf("wrapper did not forward Declaration/ToolMetadata/Original/IsConcurrencySafe: decl=%+v meta=%+v orig=%v safe=%v",
			ft.Declaration(), ft.ToolMetadata(), ft.Original() == inner, ft.IsConcurrencySafe())
	}

	// 1. Exact server name match (e.g. mcp_list_tools).
	retErr = fmt.Errorf("rpc failed: %w", context.DeadlineExceeded)
	_, err := ft.Call(context.Background(), []byte(`{"selector":"events"}`))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exact match must wrap context.DeadlineExceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), "30s") || !strings.Contains(err.Error(), "'timeout'") {
		t.Fatalf("unexpected friendly timeout message: %v", err)
	}

	// 2. Longest name+"." prefix match (docs.v2.run -> docs.v2 45s, not docs 2m0s).
	_, err = ft.Call(context.Background(), []byte(`{"selector":"docs.v2.run"}`))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "45s") {
		t.Fatalf("longest prefix match failed, got %v", err)
	}

	// 3. No matching selector falls back to generic timeout guidance still wrapping DeadlineExceeded.
	_, err = ft.Call(context.Background(), []byte(`{"selector":"unknown.tool"}`))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "'timeout'") {
		t.Fatalf("fallback timeout message mismatch, got %v", err)
	}

	// 4. Flattened %v timeout error (no %w wrap) must still rewrite via callCtx.Err().
	flatTool := &friendlyBrokerTool{
		inner: &stubBrokerCallable{
			decl: &tool.Declaration{Name: MCPCallToolName},
			callFn: func(ctx context.Context, _ []byte) (any, error) {
				<-ctx.Done()
				return nil, errors.New("http request failed: context deadline exceeded")
			},
		},
		timeouts: map[string]time.Duration{
			"flat": 40 * time.Millisecond,
		},
	}
	_, err = flatTool.Call(context.Background(), []byte(`{"selector":"flat.op"}`))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "40ms") || !strings.Contains(err.Error(), "'timeout'") {
		t.Fatalf("flattened timeout must be rewritten with DeadlineExceeded, got %v", err)
	}

	// 5. context.Canceled (ESC interrupt) must pass through untouched.
	retErr = fmt.Errorf("aborted: %w", context.Canceled)
	_, err = ft.Call(context.Background(), []byte(`{"selector":"events"}`))
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("context.Canceled must pass through untouched, got %v", err)
	}
	if strings.Contains(err.Error(), "timed out") {
		t.Fatalf("context.Canceled must not be rewritten as timeout, got %v", err)
	}
}

type sessionTrackResponseWriter struct {
	http.ResponseWriter
	sawSessionID *atomic.Bool
}

func (w *sessionTrackResponseWriter) WriteHeader(code int) {
	if w.Header().Get("Mcp-Session-Id") != "" {
		w.sawSessionID.Store(true)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *sessionTrackResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func TestMCPBrokerToolsStreamableHTTPEndToEndTimeoutCancelAndNoGetSSE(t *testing.T) {
	srv := tmcp.NewServer("test-mcp", "1.0.0", tmcp.WithServerPath("/mcp"))
	srv.RegisterTool(
		tmcp.NewTool("echo", tmcp.WithDescription("Echo text."), tmcp.WithString("text", tmcp.Required())),
		func(_ context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
			text, _ := req.Params.Arguments["text"].(string)
			return tmcp.NewTextResult("echo: " + text), nil
		},
	)
	srv.RegisterTool(
		tmcp.NewTool("slow_echo", tmcp.WithDescription("Slow echo."), tmcp.WithString("text", tmcp.Required())),
		func(ctx context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
			select {
			case <-time.After(3 * time.Second):
				text, _ := req.Params.Arguments["text"].(string)
				return tmcp.NewTextResult("slow: " + text), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	)

	var getCount atomic.Int32
	var sawSessionID atomic.Bool
	baseHandler := srv.HTTPHandler()
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getCount.Add(1)
		}
		baseHandler.ServeHTTP(&sessionTrackResponseWriter{
			ResponseWriter: w,
			sawSessionID:   &sawSessionID,
		}, r)
	}))
	t.Cleanup(func() {
		httpSrv.CloseClientConnections()
		httpSrv.Close()
	})
	endpoint := httpSrv.URL + "/mcp"

	tools := MCPBrokerTools([]config.NamedMCP{
		{ID: "fast", Config: config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: endpoint, Timeout: 5}},
		{ID: "short", Config: config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: endpoint, Timeout: 1}},
	})
	listTools := findBrokerTool(t, tools, MCPListToolsToolName)
	inspectTools := findBrokerTool(t, tools, MCPInspectToolsToolName)
	callTool := findBrokerTool(t, tools, MCPCallToolName)

	// 1. List tools on "fast".
	listRes, err := listTools.Call(context.Background(), []byte(`{"selector":"fast"}`))
	if err != nil {
		t.Fatalf("mcp_list_tools failed: %v", err)
	}
	listRaw, _ := json.Marshal(listRes)
	if !strings.Contains(string(listRaw), `"echo"`) || !strings.Contains(string(listRaw), `"slow_echo"`) {
		t.Fatalf("mcp_list_tools output missing expected tools: %s", listRaw)
	}

	// 2. Inspect "echo" schema.
	inspectRes, err := inspectTools.Call(context.Background(), []byte(`{"selector":"fast","tools":["echo"]}`))
	if err != nil {
		t.Fatalf("mcp_inspect_tools failed: %v", err)
	}
	inspectRaw, _ := json.Marshal(inspectRes)
	if !strings.Contains(string(inspectRaw), `"echo"`) || !strings.Contains(string(inspectRaw), `"text"`) {
		t.Fatalf("mcp_inspect_tools output missing expected schema: %s", inspectRaw)
	}

	// 3. Call "fast.echo" and confirm stateful Mcp-Session-Id was emitted.
	callRes, err := callTool.Call(context.Background(), []byte(`{"selector":"fast.echo","arguments":{"text":"hello"}}`))
	if err != nil {
		t.Fatalf("mcp_call fast.echo failed: %v", err)
	}
	callRaw, _ := json.Marshal(callRes)
	if !strings.Contains(string(callRaw), "echo: hello") {
		t.Fatalf("mcp_call fast.echo output = %s, want echo: hello", callRaw)
	}
	if !sawSessionID.Load() {
		t.Fatal("expected stateful MCP server to emit Mcp-Session-Id header")
	}

	// 4. Real per-server Timeout: 1 expiry must rewrite flattened transport timeout to wrap DeadlineExceeded.
	_, err = callTool.Call(context.Background(), []byte(`{"selector":"short.slow_echo","arguments":{"text":"wait"}}`))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "1s") || !strings.Contains(err.Error(), "'timeout'") {
		t.Fatalf("short.slow_echo timeout err = %v, want friendly 1s timeout wrapping DeadlineExceeded", err)
	}

	// 5. Caller cancellation (ESC) must NOT be rewritten as timeout.
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	_, err = callTool.Call(cancelCtx, []byte(`{"selector":"fast.slow_echo","arguments":{"text":"cancel"}}`))
	if err == nil {
		t.Fatal("canceled mcp_call must fail")
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timed out") {
		t.Fatalf("canceled mcp_call must not be rewritten as timeout, got %v", err)
	}

	// 6. Verify single-use streamable HTTP broker clients issued zero background GET-SSE requests.
	time.Sleep(50 * time.Millisecond)
	if got := getCount.Load(); got != 0 {
		t.Fatalf("expected 0 GET-SSE requests from streamable_http broker calls, got %d", got)
	}
}

func TestResolveEnabledMCPsAndServers(t *testing.T) {
	if got := EnabledMCPServers(nil); got != nil {
		t.Fatalf("EnabledMCPServers(nil) = %v, want nil", got)
	}
	disabledOnly := []config.NamedMCP{
		{ID: "off", Config: config.MCPServer{Enabled: false, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:1/mcp"}},
		{ID: "   ", Config: config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:2/mcp"}},
	}
	if enabled := resolveEnabledMCPs(disabledOnly); len(enabled) != 0 {
		t.Fatalf("expected empty enabled list, got %+v", enabled)
	}
	if servers := EnabledMCPServers(disabledOnly); servers != nil {
		t.Fatalf("EnabledMCPServers(disabledOnly) = %v, want nil", servers)
	}

	input := []config.NamedMCP{
		{ID: "  docs  ", Config: config.MCPServer{Enabled: true, Type: "stdio", Command: "uvx"}},
		{ID: "off", Config: config.MCPServer{Enabled: false, Type: config.MCPTypeSSE, Endpoint: "http://127.0.0.1:3/sse"}},
		{ID: "fetch", Config: config.MCPServer{Enabled: true, Command: "npx"}},
		{ID: "docs", Config: config.MCPServer{Enabled: true, Type: config.MCPTypeSSE, Endpoint: "http://127.0.0.1:4/sse"}},
	}
	enabled := resolveEnabledMCPs(input)
	if len(enabled) != 2 || enabled[0].ID != "docs" || enabled[0].Config.Type != config.MCPTypeStdin ||
		enabled[1].ID != "fetch" || enabled[1].Config.Type != config.MCPTypeStdin {
		t.Fatalf("unexpected resolved MCPs: %+v", enabled)
	}
	if got := EnabledMCPServers(input); !slices.Equal(got, []string{"docs", "fetch"}) {
		t.Fatalf("EnabledMCPServers = %v, want [docs fetch]", got)
	}
}
