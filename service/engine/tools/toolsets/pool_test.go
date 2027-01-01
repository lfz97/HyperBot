package toolsets

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type fakeManagedToolSet struct {
	name   string
	desc   string
	closed atomic.Int32
}

func (f *fakeManagedToolSet) Name() string                      { return f.name }
func (f *fakeManagedToolSet) Description() string               { return f.desc }
func (f *fakeManagedToolSet) Tools(context.Context) []tool.Tool { return nil }
func (f *fakeManagedToolSet) Close() error {
	f.closed.Add(1)
	return nil
}

func unwrapToolSet(ts tool.ToolSet) *fakeManagedToolSet {
	b, ok := ts.(*borrowedToolSet)
	if !ok {
		return nil
	}
	f, _ := b.Unwrap().(*fakeManagedToolSet)
	return f
}

type fakeBrokerBuild struct {
	mcps  []NamedMCP
	tools []tool.Tool
}

func newFakePool() (*ToolPool, *sync.Mutex, *[]*fakeManagedToolSet, *[]fakeBrokerBuild) {
	var mu sync.Mutex
	var localExecs []*fakeManagedToolSet
	var brokers []fakeBrokerBuild
	pool := NewPoolWithOptions(PoolOptions{
		NewLocalExec: func(workDir, outputDir string) tool.ToolSet {
			f := &fakeManagedToolSet{name: "localexec:" + workDir + "|" + outputDir}
			mu.Lock()
			localExecs = append(localExecs, f)
			mu.Unlock()
			return f
		},
		NewMCPBroker: func(mcps []NamedMCP) []tool.Tool {
			tools := make([]tool.Tool, 0, 4)
			for _, name := range []string{
				MCPListServersToolName,
				MCPListToolsToolName,
				MCPInspectToolsToolName,
				MCPCallToolName,
			} {
				tools = append(tools, function.NewFunctionTool(
					func(context.Context, struct{}) (struct{}, error) { return struct{}{}, nil },
					function.WithName(name),
				))
			}
			mu.Lock()
			brokers = append(brokers, fakeBrokerBuild{mcps: mcps, tools: tools})
			mu.Unlock()
			return tools
		},
	})
	return pool, &mu, &localExecs, &brokers
}

func TestToolPoolReuseDiffIsolationAndBorrowedClose(t *testing.T) {
	pool, mu, localExecs, brokers := newFakePool()
	defer pool.Close()

	docsCfg := config.MCPServer{
		Enabled:     true,
		Type:        config.MCPTypeStreamableHTTP,
		Endpoint:    "http://127.0.0.1:8080/mcp",
		Headers:     map[string]string{"Authorization": "Bearer a"},
		Description: "docs server",
		Timeout:     0,
	}
	fetchCfg := config.MCPServer{
		Enabled: true,
		Type:    config.MCPTypeStdin,
		Command: "uvx",
		Args:    []string{"mcp-server-fetch"},
		Timeout: 60,
	}
	list := []NamedMCP{
		{ID: "docs", Config: docsCfg},
		{ID: "fetch", Config: fetchCfg},
		{ID: "docs", Config: docsCfg}, // duplicate ID is ignored preserving first-seen
	}

	got1, err := pool.Acquire(1, "main", "/ws", "/out", list)
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	if len(got1.MCPTools) != 4 || !slices.Equal(got1.MCPServers, []string{"docs", "fetch"}) {
		t.Fatalf("unexpected leased MCP broker: tools=%d servers=%v", len(got1.MCPTools), got1.MCPServers)
	}
	mainLE := unwrapToolSet(got1.MainLocalExec)
	workerLE := unwrapToolSet(got1.WorkerLocalExec)
	if mainLE == workerLE {
		t.Fatal("main and worker localexec instances must be isolated")
	}

	// Closing borrowed localexec handles must be a strict no-op.
	_ = got1.MainLocalExec.Close()
	_ = got1.WorkerLocalExec.Close()
	if mainLE.closed.Load() != 0 || workerLE.closed.Load() != 0 {
		t.Fatal("borrowed Close() must not close pooled localexec instances")
	}

	// Mutating returned MCPTools / MCPServers slices must not corrupt pooled state.
	origFirstTool := got1.MCPTools[0]
	got1.MCPTools[0] = nil
	got1.MCPServers[0] = "mutated"

	// Re-acquire with equivalent normalized config (default timeout 0 vs 120) must reuse all instances.
	docsEquiv := docsCfg
	docsEquiv.Timeout = 120
	got2, err := pool.Acquire(1, "main", "/ws", "/out", []NamedMCP{
		{ID: "docs", Config: docsEquiv},
		{ID: "fetch", Config: fetchCfg},
	})
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if unwrapToolSet(got2.MainLocalExec) != mainLE || unwrapToolSet(got2.WorkerLocalExec) != workerLE ||
		got2.MCPTools[0] != origFirstTool || !slices.Equal(got2.MCPServers, []string{"docs", "fetch"}) {
		t.Fatal("equivalent config must reuse exact pooled instances and defend against caller slice mutation")
	}
	if len(*localExecs) != 2 || len(*brokers) != 1 {
		t.Fatalf("unexpected allocations: localExecs=%d brokers=%d", len(*localExecs), len(*brokers))
	}

	// Another agent referencing the exact same MCP ID "docs" must receive a completely isolated pool (localexec + broker).
	opsGot, err := pool.Acquire(1, "ops", "/ws", "/out", []NamedMCP{{ID: "docs", Config: docsCfg}})
	if err != nil {
		t.Fatalf("Acquire ops: %v", err)
	}
	opsLE := unwrapToolSet(opsGot.MainLocalExec)
	opsWorkerLE := unwrapToolSet(opsGot.WorkerLocalExec)
	if opsLE == mainLE || opsWorkerLE == workerLE || opsGot.MCPTools[0] == origFirstTool {
		t.Fatal("distinct agents must have isolated localexec and MCP broker tools even for the same MCP ID")
	}

	// Rebuild on header, description, stdin args, and type changes.
	checkRebuild := func(gen uint64, prev tool.Tool, next []NamedMCP, label string) tool.Tool {
		t.Helper()
		res, err := pool.Acquire(gen, "main", "/ws", "/out", next)
		if err != nil {
			t.Fatalf("Acquire (%s): %v", label, err)
		}
		if len(res.MCPTools) != 4 || res.MCPTools[0] == prev {
			t.Fatalf("%s must rebuild MCP broker tools", label)
		}
		if mainLE.closed.Load() != 0 || workerLE.closed.Load() != 0 {
			t.Fatalf("%s must keep localexec alive", label)
		}
		return res.MCPTools[0]
	}

	docsHeader := docsCfg
	docsHeader.Headers = map[string]string{"Authorization": "Bearer b"}
	curTool := checkRebuild(2, origFirstTool, []NamedMCP{{ID: "docs", Config: docsHeader}, {ID: "fetch", Config: fetchCfg}}, "header change")

	docsDesc := docsHeader
	docsDesc.Description = "updated description"
	curTool = checkRebuild(2, curTool, []NamedMCP{{ID: "docs", Config: docsDesc}, {ID: "fetch", Config: fetchCfg}}, "description change")

	fetchArgs := fetchCfg
	fetchArgs.Args = []string{"mcp-server-fetch", "--verbose"}
	curTool = checkRebuild(2, curTool, []NamedMCP{{ID: "docs", Config: docsDesc}, {ID: "fetch", Config: fetchArgs}}, "args change")

	docsSSE := docsDesc
	docsSSE.Type = config.MCPTypeSSE
	curTool = checkRebuild(2, curTool, []NamedMCP{{ID: "docs", Config: docsSSE}, {ID: "fetch", Config: fetchArgs}}, "type change")

	// Change workDir for main: main's localexec pair rebuilds and closes old, MCP broker stays cached.
	mu.Lock()
	beforeWorkDirBrokers := len(*brokers)
	mu.Unlock()
	gotWorkDir, err := pool.Acquire(3, "main", "/ws-2", "/out", []NamedMCP{
		{ID: "docs", Config: docsSSE},
		{ID: "fetch", Config: fetchArgs},
	})
	if err != nil {
		t.Fatalf("Acquire workDir change: %v", err)
	}
	mainLE2 := unwrapToolSet(gotWorkDir.MainLocalExec)
	workerLE2 := unwrapToolSet(gotWorkDir.WorkerLocalExec)
	if mainLE2 == mainLE || workerLE2 == workerLE {
		t.Fatal("workDir change must rebuild localexec pair")
	}
	if mainLE.closed.Load() != 1 || workerLE.closed.Load() != 1 {
		t.Fatalf("old localexec must close on workDir change: mainLE=%d workerLE=%d", mainLE.closed.Load(), workerLE.closed.Load())
	}
	if len(*brokers) != beforeWorkDirBrokers || gotWorkDir.MCPTools[0] != curTool {
		t.Fatal("workDir change must preserve cached MCP broker tools")
	}

	// SyncExisting with changed MCP invalidates cache WITHOUT eagerly calling NewMCPBroker; workDir unchanged keeps localexec alive.
	newAdded := config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:9090/mcp"}
	fetchDisabled := fetchArgs
	fetchDisabled.Enabled = false
	beforeSyncBrokers := len(*brokers)
	pool.SyncExisting(4, "main", "/ws-2", "/out", []NamedMCP{
		{ID: "docs", Config: docsSSE},
		{ID: "extra", Config: newAdded},
		{ID: "fetch", Config: fetchDisabled},
	})
	if len(*brokers) != beforeSyncBrokers {
		t.Fatalf("SyncExisting must not eagerly construct MCP broker: %d -> %d", beforeSyncBrokers, len(*brokers))
	}
	if mainLE2.closed.Load() != 0 || workerLE2.closed.Load() != 0 {
		t.Fatalf("SyncExisting with same workDir must keep localexec alive: main=%d worker=%d",
			mainLE2.closed.Load(), workerLE2.closed.Load())
	}
	gotAfterSync, err := pool.Acquire(4, "main", "/ws-2", "/out", []NamedMCP{
		{ID: "docs", Config: docsSSE},
		{ID: "extra", Config: newAdded},
		{ID: "fetch", Config: fetchDisabled},
	})
	if err != nil {
		t.Fatalf("Acquire after SyncExisting: %v", err)
	}
	if len(*brokers) != beforeSyncBrokers+1 || !slices.Equal(gotAfterSync.MCPServers, []string{"docs", "extra"}) {
		t.Fatalf("Acquire after SyncExisting invalidation must rebuild broker: brokers=%d servers=%v", len(*brokers), gotAfterSync.MCPServers)
	}

	// Disabling all MCPs clears MCPTools and MCPServers to nil without calling NewMCPBroker.
	beforeClearBrokers := len(*brokers)
	gotCleared, err := pool.Acquire(4, "main", "/ws-2", "/out", []NamedMCP{
		{ID: "fetch", Config: fetchDisabled},
	})
	if err != nil {
		t.Fatalf("Acquire all disabled: %v", err)
	}
	if gotCleared.MCPTools != nil || gotCleared.MCPServers != nil || len(*brokers) != beforeClearBrokers {
		t.Fatalf("all disabled must clear broker tools to nil without constructing broker: %+v", gotCleared)
	}

	// SyncExisting on unstarted agent must not allocate.
	beforeLE := len(*localExecs)
	beforeBrokersUnstarted := len(*brokers)
	pool.SyncExisting(1, "unstarted", "/ws", "/out", []NamedMCP{{ID: "docs", Config: docsCfg}})
	if len(*localExecs) != beforeLE || len(*brokers) != beforeBrokersUnstarted {
		t.Fatalf("SyncExisting must ignore unstarted agents: localExecs=%d->%d brokers=%d->%d",
			beforeLE, len(*localExecs), beforeBrokersUnstarted, len(*brokers))
	}

	// Per-agent minGen: stale gen for main is rejected, concurrent acquire for ops still succeeds.
	if _, err := pool.Acquire(3, "main", "/ws-2", "/out", []NamedMCP{{ID: "docs", Config: docsHeader}}); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("stale Acquire(main, gen=3) err = %v, want ErrStaleGeneration", err)
	}
	if _, err := pool.Acquire(1, "ops", "/ws", "/out", []NamedMCP{{ID: "docs", Config: docsCfg}}); err != nil {
		t.Fatalf("Acquire(ops, gen=1) must not be blocked by main minGen=4: %v", err)
	}

	// PruneRemovedAgents closes ops only; ReleaseAgent closes main.
	pool.PruneRemovedAgents(5, func(id string) bool { return id == "main" })
	if opsLE.closed.Load() != 1 || opsWorkerLE.closed.Load() != 1 {
		t.Fatal("PruneRemovedAgents must close removed agent resources")
	}
	if mainLE2.closed.Load() != 0 || workerLE2.closed.Load() != 0 {
		t.Fatal("PruneRemovedAgents must keep valid agent resources alive")
	}

	pool.ReleaseAgent(6, "main")
	if mainLE2.closed.Load() != 1 || workerLE2.closed.Load() != 1 {
		t.Fatal("ReleaseAgent must close all localexec resources for target agent")
	}

	// Close is idempotent and rejects future Acquire.
	pool.Close()
	pool.Close()
	if _, err := pool.Acquire(10, "main", "/ws", "/out", nil); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("Acquire after Close err = %v, want ErrPoolClosed", err)
	}
}

func TestToolPoolConcurrentAccess(t *testing.T) {
	pool, _, _, _ := newFakePool()
	defer pool.Close()

	mcps := []NamedMCP{{ID: "h", Config: config.MCPServer{Enabled: true, Type: config.MCPTypeStreamableHTTP, Endpoint: "http://127.0.0.1:8080/mcp"}}}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				gen := uint64(j)
				_, _ = pool.Acquire(gen, "main", "/ws", "/out", mcps)
				if j%5 == 0 {
					pool.SyncExisting(gen, "main", "/ws", "/out", mcps)
				}
				if id%2 == 0 && j%7 == 0 {
					pool.ReleaseAgent(gen, "other")
				}
			}
		}(i)
	}
	wg.Wait()
}
