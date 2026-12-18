package localexec

import (
	"bytes"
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
)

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
	pid       int
	stdin     io.WriteCloser
	stdoutBuf bytes.Buffer
	stderrBuf bytes.Buffer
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
	if j != nil && j.done != nil {
		j.doneOnce.Do(func() { close(j.done) })
	}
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
