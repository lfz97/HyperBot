package localexec

import (
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

const (
	StatusPending = "pending"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusFailed  = "failed"
	StatusKilled  = "killed"

	maxJobBufferBytes = 16 << 20
	truncatedBanner   = "...[earlier output truncated]\n"
)

type cappedBuffer struct {
	data      []byte
	limit     int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	limit := b.limit
	if limit <= 0 {
		limit = maxJobBufferBytes
	}
	if n >= limit {
		if len(b.data) > 0 || n > limit {
			b.truncated = true
		}
		b.data = append(b.data[:0], p[n-limit:]...)
		return n, nil
	}
	overflow := len(b.data) + n - limit
	if overflow > 0 {
		b.truncated = true
		remaining := len(b.data) - overflow
		copy(b.data, b.data[overflow:])
		b.data = b.data[:remaining]
	}
	b.data = append(b.data, p...)
	return n, nil
}

func (b *cappedBuffer) Len() int {
	return len(b.data)
}

func (b *cappedBuffer) Bytes() []byte {
	if !b.truncated {
		out := make([]byte, len(b.data))
		copy(out, b.data)
		return out
	}
	out := make([]byte, len(truncatedBanner)+len(b.data))
	copy(out, truncatedBanner)
	copy(out[len(truncatedBanner):], b.data)
	return out
}

type SubmitOptions struct {
	Command string
	Args    []string
	WorkDir string
}

type OutputOptions struct {
	Stream string // stdout 或 stderr
}

type StatusInfo struct {
	ID        string    `json:"Id"`
	Status    string    `json:"Status"`
	PID       int       `json:"Pid,omitempty"`
	ExitCode  int       `json:"ExitCode"`
	Error     string    `json:"Error,omitempty"`
	Command   string    `json:"Command"`
	CreatedAt time.Time `json:"CreatedAt"`
	StartedAt time.Time `json:"StartedAt,omitempty"`
	EndedAt   time.Time `json:"EndedAt,omitempty"`
}

type Job struct {
	SubmitOptions
	ID string

	cmd       *exec.Cmd
	platform  procPlatformState
	pid       int
	stdin     io.WriteCloser
	stdoutBuf cappedBuffer
	stderrBuf cappedBuffer
	ptmx      *os.File // PTY master fd，nil 表示普通 pipe 模式

	status   string
	exitCode int
	errStr   string

	createdAt time.Time
	startedAt time.Time
	endedAt   time.Time

	done     chan struct{}
	doneOnce sync.Once
	mu       sync.Mutex
}

func (j *Job) closeDone() {
	j.doneOnce.Do(func() { close(j.done) })
}

// Manager 管理所有命令任务的生命周期与输出缓存。
type Manager struct {
	mu        sync.RWMutex
	jobs      map[string]*Job
	closed    bool
	wg        sync.WaitGroup
	workDir   string
	outputDir string
}
