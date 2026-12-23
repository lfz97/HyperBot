package toolsets

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/tool"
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

func newFakePool() (*ToolPool, *sync.Mutex, *[]*fakeManagedToolSet, *[]*fakeManagedToolSet) {
	var mu sync.Mutex
	var localExecs []*fakeManagedToolSet
	var mcps []*fakeManagedToolSet
	pool := NewPoolWithOptions(PoolOptions{
		NewLocalExec: func(workDir, outputDir string) tool.ToolSet {
			f := &fakeManagedToolSet{name: "localexec:" + workDir + "|" + outputDir}
			mu.Lock()
			localExecs = append(localExecs, f)
			mu.Unlock()
			return f
		},
		NewHttpMCP: func(cfg config.HttpMCP) tool.ToolSet {
			f := &fakeManagedToolSet{name: cfg.Name, desc: cfg.Description}
			mu.Lock()
			mcps = append(mcps, f)
			mu.Unlock()
			return f
		},
		NewStdinMCP: func(cfg config.StdinMCP) tool.ToolSet {
			f := &fakeManagedToolSet{name: cfg.Name, desc: cfg.Description}
			mu.Lock()
			mcps = append(mcps, f)
			mu.Unlock()
			return f
		},
	})
	return pool, &mu, &localExecs, &mcps
}

func TestToolPoolReuseDiffAndBorrowedClose(t *testing.T) {
	pool, _, localExecs, mcps := newFakePool()
	defer pool.Close()

	http1 := config.HttpMCP{
		Enabled:     true,
		Name:        "docs",
		Type:        config.Streamable_HTTP,
		Endpoint:    "http://127.0.0.1:8080/mcp",
		Headers:     map[string]string{"Authorization": "Bearer a"},
		Description: "docs server",
		Timeout:     0,
	}
	stdin1 := config.StdinMCP{
		Enabled: true,
		Name:    "fetch",
		Command: "uvx",
		Args:    []string{"mcp-server-fetch"},
		Timeout: 60,
	}

	got1, err := pool.Acquire(1, "main", "/ws", "/out", []config.HttpMCP{http1}, []config.StdinMCP{stdin1})
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	if !got1.Managed || len(got1.MCPs) != 2 {
		t.Fatalf("unexpected leased tools: %+v", got1)
	}
	mainLE := unwrapToolSet(got1.MainLocalExec)
	workerLE := unwrapToolSet(got1.WorkerLocalExec)
	if mainLE == workerLE {
		t.Fatal("main and worker localexec instances must be isolated")
	}
	docs1 := unwrapToolSet(got1.MCPs[0])
	fetch1 := unwrapToolSet(got1.MCPs[1])
	if got1.MCPs[0].(interface{ Description() string }).Description() != "docs server" {
		t.Fatalf("borrowedToolSet must forward Description()")
	}

	// Closing borrowed handles must be a strict no-op.
	_ = got1.MainLocalExec.Close()
	_ = got1.WorkerLocalExec.Close()
	for _, ts := range got1.MCPs {
		_ = ts.Close()
	}
	if mainLE.closed.Load() != 0 || workerLE.closed.Load() != 0 || docs1.closed.Load() != 0 || fetch1.closed.Load() != 0 {
		t.Fatal("borrowed Close() must not close pooled instances")
	}

	// Re-acquire with equivalent normalized config (default timeout 0 vs 120, nil vs empty args) must reuse all instances.
	http1Equiv := http1
	http1Equiv.Timeout = 120
	got2, err := pool.Acquire(1, "main", "/ws", "/out", []config.HttpMCP{http1Equiv}, []config.StdinMCP{stdin1})
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if unwrapToolSet(got2.MainLocalExec) != mainLE || unwrapToolSet(got2.WorkerLocalExec) != workerLE ||
		unwrapToolSet(got2.MCPs[0]) != docs1 || unwrapToolSet(got2.MCPs[1]) != fetch1 {
		t.Fatal("equivalent config must reuse exact pooled instances")
	}
	if len(*localExecs) != 2 || len(*mcps) != 2 {
		t.Fatalf("unexpected allocations: localExecs=%d mcps=%d", len(*localExecs), len(*mcps))
	}

	// Change only header on docs: docs must rebuild and close old, while fetch and localexec stay alive.
	http1Header := http1
	http1Header.Headers = map[string]string{"Authorization": "Bearer b"}
	got3, err := pool.Acquire(2, "main", "/ws", "/out", []config.HttpMCP{http1Header}, []config.StdinMCP{stdin1})
	if err != nil {
		t.Fatalf("Acquire 3: %v", err)
	}
	docs2 := unwrapToolSet(got3.MCPs[0])
	if docs2 == docs1 {
		t.Fatal("header change must rebuild docs MCP")
	}
	if docs1.closed.Load() != 1 || fetch1.closed.Load() != 0 || mainLE.closed.Load() != 0 || workerLE.closed.Load() != 0 {
		t.Fatalf("unexpected closes after header change: docs1=%d fetch1=%d mainLE=%d workerLE=%d",
			docs1.closed.Load(), fetch1.closed.Load(), mainLE.closed.Load(), workerLE.closed.Load())
	}

	// Change workspace: localexec pair rebuilds and closes old, MCPs stay alive.
	got4, err := pool.Acquire(3, "main", "/ws-2", "/out", []config.HttpMCP{http1Header}, []config.StdinMCP{stdin1})
	if err != nil {
		t.Fatalf("Acquire 4: %v", err)
	}
	mainLE2 := unwrapToolSet(got4.MainLocalExec)
	workerLE2 := unwrapToolSet(got4.WorkerLocalExec)
	if mainLE2 == mainLE || workerLE2 == workerLE {
		t.Fatal("workspace change must rebuild localexec pair")
	}
	if mainLE.closed.Load() != 1 || workerLE.closed.Load() != 1 || docs2.closed.Load() != 0 || fetch1.closed.Load() != 0 {
		t.Fatalf("unexpected closes after workspace change: mainLE=%d workerLE=%d docs2=%d fetch1=%d",
			mainLE.closed.Load(), workerLE.closed.Load(), docs2.closed.Load(), fetch1.closed.Load())
	}

	// Disable fetch via SyncExisting: fetch1 closes immediately, docs2 & new localexec stay alive, new MCP is NOT eagerly created.
	newAdded := config.HttpMCP{Enabled: true, Name: "extra", Type: config.Streamable_HTTP, Endpoint: "http://127.0.0.1:9090/mcp"}
	stdinDisabled := stdin1
	stdinDisabled.Enabled = false
	beforeMCPCount := len(*mcps)
	pool.SyncExisting(4, "main", "/ws-2", "/out", []config.HttpMCP{http1Header, newAdded}, []config.StdinMCP{stdinDisabled})
	if len(*mcps) != beforeMCPCount {
		t.Fatalf("SyncExisting must not eagerly construct new MCPs: %d -> %d", beforeMCPCount, len(*mcps))
	}
	if fetch1.closed.Load() != 1 || docs2.closed.Load() != 0 || mainLE2.closed.Load() != 0 || workerLE2.closed.Load() != 0 {
		t.Fatalf("unexpected closes after SyncExisting: fetch1=%d docs2=%d mainLE2=%d workerLE2=%d",
			fetch1.closed.Load(), docs2.closed.Load(), mainLE2.closed.Load(), workerLE2.closed.Load())
	}

	// SyncExisting on unstarted agent must not allocate.
	pool.SyncExisting(1, "unstarted", "/ws", "/out", []config.HttpMCP{http1}, nil)
	if len(*localExecs) != 4 || len(*mcps) != beforeMCPCount {
		t.Fatalf("SyncExisting must ignore unstarted agents: localExecs=%d mcps=%d", len(*localExecs), len(*mcps))
	}

	// Per-agent minGen: stale gen for main is rejected, concurrent acquire for ops still succeeds.
	if _, err := pool.Acquire(3, "main", "/ws-2", "/out", []config.HttpMCP{http1Header}, nil); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("stale Acquire(main, gen=3) err = %v, want ErrStaleGeneration", err)
	}
	if _, err := pool.Acquire(1, "ops", "/ws-ops", "/out", []config.HttpMCP{http1}, nil); err != nil {
		t.Fatalf("Acquire(ops, gen=1) must not be blocked by main minGen=4: %v", err)
	}

	// Change transport kind / args / description / timeout all produce distinct fingerprints.
	stdinArgs := stdin1
	stdinArgs.Args = []string{"mcp-server-fetch", "--debug"}
	if stdinMCPFingerprint(stdin1) == stdinMCPFingerprint(stdinArgs) {
		t.Fatal("stdin args change must change fingerprint")
	}
	httpDesc := http1
	httpDesc.Description = "changed"
	if httpMCPFingerprint(http1) == httpMCPFingerprint(httpDesc) {
		t.Fatal("http description change must change fingerprint")
	}
	httpType := http1
	httpType.Type = config.SSE
	if httpMCPFingerprint(http1) == httpMCPFingerprint(httpType) {
		t.Fatal("http type change must change fingerprint")
	}

	// PruneRemovedAgents closes ops only; ReleaseAgent closes main.
	opsEntry := pool.agents["ops"]
	opsLE := opsEntry.mainLocalExec.(*fakeManagedToolSet)
	opsWorkerLE := opsEntry.workerLocalExec.(*fakeManagedToolSet)
	opsDocs := opsEntry.mcps["docs"].ts.(*fakeManagedToolSet)

	pool.PruneRemovedAgents(5, func(id string) bool { return id == "main" })
	if opsLE.closed.Load() != 1 || opsWorkerLE.closed.Load() != 1 || opsDocs.closed.Load() != 1 {
		t.Fatal("PruneRemovedAgents must close removed agent resources")
	}
	if mainLE2.closed.Load() != 0 || docs2.closed.Load() != 0 {
		t.Fatal("PruneRemovedAgents must keep valid agent resources alive")
	}

	pool.ReleaseAgent(6, "main")
	if mainLE2.closed.Load() != 1 || workerLE2.closed.Load() != 1 || docs2.closed.Load() != 1 {
		t.Fatal("ReleaseAgent must close all resources for target agent")
	}

	// Close is idempotent and rejects future Acquire.
	pool.Close()
	pool.Close()
	if _, err := pool.Acquire(10, "main", "/ws", "/out", nil, nil); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("Acquire after Close err = %v, want ErrPoolClosed", err)
	}
}

func TestToolPoolConcurrentAccess(t *testing.T) {
	pool, _, _, _ := newFakePool()
	defer pool.Close()

	httpCfg := []config.HttpMCP{{Enabled: true, Name: "h", Type: config.Streamable_HTTP, Endpoint: "http://127.0.0.1:8080/mcp"}}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				gen := uint64(j)
				_, _ = pool.Acquire(gen, "main", "/ws", "/out", httpCfg, nil)
				if j%5 == 0 {
					pool.SyncExisting(gen, "main", "/ws", "/out", httpCfg, nil)
				}
				if id%2 == 0 && j%7 == 0 {
					pool.ReleaseAgent(gen, "other")
				}
			}
		}(i)
	}
	wg.Wait()
}
