//go:build !windows

package scheduler

import (
	"context"
	"testing"
	"time"
)

func TestRunShellCommandTimeoutKillsProcessGroup(t *testing.T) {
	start := time.Now()
	// 子进程后台 sleep 并持有 stdout，若只杀父 shell 则 cmd.Run 会挂死。
	res := runShellCommand(context.Background(), t.TempDir(), "(sleep 30) & sleep 30", 250*time.Millisecond)
	elapsed := time.Since(start)
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", res)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("command took too long to terminate process group: %s", elapsed)
	}
}
