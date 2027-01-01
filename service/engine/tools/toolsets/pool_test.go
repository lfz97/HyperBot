package toolsets

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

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

func newFakePool() (*ToolPool, *[]*fakeManagedToolSet) {
	var mu sync.Mutex
	var localExecs []*fakeManagedToolSet
	pool := NewPoolWithOptions(PoolOptions{
		NewLocalExec: func(workDir, outputDir string) tool.ToolSet {
			f := &fakeManagedToolSet{name: "localexec:" + workDir + "|" + outputDir}
			mu.Lock()
			localExecs = append(localExecs, f)
			mu.Unlock()
			return f
		},
	})
	return pool, &localExecs
}

func TestToolPoolReuseIsolationAndBorrowedClose(t *testing.T) {
	pool, localExecs := newFakePool()
	defer pool.Close()

	got1, err := pool.Acquire(1, "main", "/ws", "/out")
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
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

	// Re-acquire with identical directories must reuse exact instances.
	got2, err := pool.Acquire(1, "main", "/ws", "/out")
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if unwrapToolSet(got2.MainLocalExec) != mainLE || unwrapToolSet(got2.WorkerLocalExec) != workerLE {
		t.Fatal("unchanged directories must reuse exact pooled localexec instances")
	}
	if len(*localExecs) != 2 {
		t.Fatalf("unexpected allocations: localExecs=%d, want 2", len(*localExecs))
	}

	// Another agent must receive a completely isolated localexec pair.
	opsGot, err := pool.Acquire(1, "ops", "/ws", "/out")
	if err != nil {
		t.Fatalf("Acquire ops: %v", err)
	}
	opsLE := unwrapToolSet(opsGot.MainLocalExec)
	opsWorkerLE := unwrapToolSet(opsGot.WorkerLocalExec)
	if opsLE == mainLE || opsWorkerLE == workerLE {
		t.Fatal("distinct agents must have isolated localexec pools")
	}

	// Changing workDir for main rebuilds main's localexec pair and closes the old instances.
	gotWorkDir, err := pool.Acquire(3, "main", "/ws-2", "/out")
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

	// SyncExisting with unchanged dirs keeps localexec alive.
	pool.SyncExisting(4, "main", "/ws-2", "/out")
	if mainLE2.closed.Load() != 0 || workerLE2.closed.Load() != 0 {
		t.Fatalf("SyncExisting with same workDir must keep localexec alive: main=%d worker=%d",
			mainLE2.closed.Load(), workerLE2.closed.Load())
	}

	// SyncExisting with changed outputDir closes old localexec without eagerly rebuilding.
	beforeSyncAlloc := len(*localExecs)
	pool.SyncExisting(4, "main", "/ws-2", "/out-2")
	if mainLE2.closed.Load() != 1 || workerLE2.closed.Load() != 1 {
		t.Fatalf("SyncExisting with changed outputDir must close old localexec: main=%d worker=%d",
			mainLE2.closed.Load(), workerLE2.closed.Load())
	}
	if len(*localExecs) != beforeSyncAlloc {
		t.Fatalf("SyncExisting must not eagerly allocate localexec: %d -> %d", beforeSyncAlloc, len(*localExecs))
	}

	gotAfterSync, err := pool.Acquire(4, "main", "/ws-2", "/out-2")
	if err != nil {
		t.Fatalf("Acquire after SyncExisting: %v", err)
	}
	mainLE3 := unwrapToolSet(gotAfterSync.MainLocalExec)
	workerLE3 := unwrapToolSet(gotAfterSync.WorkerLocalExec)
	if mainLE3 == mainLE2 || workerLE3 == workerLE2 {
		t.Fatal("Acquire after SyncExisting dir change must allocate fresh localexec pair")
	}

	// SyncExisting on unstarted agent must not allocate.
	beforeLE := len(*localExecs)
	pool.SyncExisting(1, "unstarted", "/ws", "/out")
	if len(*localExecs) != beforeLE {
		t.Fatalf("SyncExisting must ignore unstarted agents: localExecs=%d->%d", beforeLE, len(*localExecs))
	}

	// Per-agent minGen: stale gen for main is rejected, concurrent acquire for ops still succeeds.
	if _, err := pool.Acquire(3, "main", "/ws-2", "/out-2"); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("stale Acquire(main, gen=3) err = %v, want ErrStaleGeneration", err)
	}
	if _, err := pool.Acquire(1, "ops", "/ws", "/out"); err != nil {
		t.Fatalf("Acquire(ops, gen=1) must not be blocked by main minGen=4: %v", err)
	}

	// PruneRemovedAgents closes ops only; ReleaseAgent closes main.
	pool.PruneRemovedAgents(5, func(id string) bool { return id == "main" })
	if opsLE.closed.Load() != 1 || opsWorkerLE.closed.Load() != 1 {
		t.Fatal("PruneRemovedAgents must close removed agent resources")
	}
	if mainLE3.closed.Load() != 0 || workerLE3.closed.Load() != 0 {
		t.Fatal("PruneRemovedAgents must keep valid agent resources alive")
	}

	pool.ReleaseAgent(6, "main")
	if mainLE3.closed.Load() != 1 || workerLE3.closed.Load() != 1 {
		t.Fatal("ReleaseAgent must close all localexec resources for target agent")
	}

	// Close is idempotent and rejects future Acquire.
	pool.Close()
	pool.Close()
	if _, err := pool.Acquire(10, "main", "/ws", "/out"); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("Acquire after Close err = %v, want ErrPoolClosed", err)
	}
}

func TestToolPoolConcurrentAccess(t *testing.T) {
	pool, _ := newFakePool()
	defer pool.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				gen := uint64(j)
				_, _ = pool.Acquire(gen, "main", "/ws", "/out")
				if j%5 == 0 {
					pool.SyncExisting(gen, "main", "/ws", "/out")
				}
				if id%2 == 0 && j%7 == 0 {
					pool.ReleaseAgent(gen, "other")
				}
			}
		}(i)
	}
	wg.Wait()
}
