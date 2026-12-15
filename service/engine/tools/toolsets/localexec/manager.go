package localexec

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// Submit 创建待执行的命令任务并返回任务 ID。
func (m *Manager) Submit(opts SubmitOptions) string {
	id := randomID()
	job := &Job{SubmitOptions: opts, ID: id, status: StatusPending, createdAt: time.Now()}
	m.mu.Lock()
	m.jobs[id] = job
	m.mu.Unlock()
	return id
}

// Start 启动指定任务。
func (m *Manager) Start(id string) error {
	// Windows 不支持 PTY，降级使用普通 pipe
	if runtime.GOOS == "windows" {
		err := m.startCmdWithPipe(id)
		return err
	} else {
		err := m.startCmdWithPty(id)
		return err
	}

}

func (m *Manager) startCmdWithPipe(id string) error {
	job := m.get(id)
	if job == nil {
		return errors.New("job not found")
	}
	job.mu.Lock()
	defer job.mu.Unlock()

	if job.status != StatusPending {
		return errors.New("job not in pending status")
	}
	if !m.tryAddWorker() {
		job.status = StatusFailed
		job.errStr = "manager closed"
		return errors.New("manager closed")
	}
	cmd := buildCmd(job.SubmitOptions)
	// 使用非 *os.File 的 writer 使 cmd.Wait 等待输出拷贝完成，避免 StdoutPipe 提前关闭丢数据
	cmd.Stdout = lockedWriter{mu: &job.mu, buf: &job.stdoutBuf}
	cmd.Stderr = lockedWriter{mu: &job.mu, buf: &job.stderrBuf}
	// WaitDelay 防止子进程派生后台进程持住管道写端导致 Wait 永久阻塞
	cmd.WaitDelay = pipeWaitDelay
	stdin, err := cmd.StdinPipe()
	if err != nil {
		m.wg.Done()
		job.status = StatusFailed
		job.errStr = err.Error()
		return err
	}
	job.stdin = stdin
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		m.wg.Done()
		job.status = StatusFailed
		job.errStr = err.Error()
		return err
	}
	job.cmd = cmd
	job.pid = cmd.Process.Pid
	job.status = StatusRunning
	job.startedAt = time.Now()
	go func() {
		defer m.wg.Done()
		err := cmd.Wait()
		// ErrWaitDelay 仅表示管道未及时关闭（非进程退出失败），按成功收尾
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
		job.mu.Lock()
		defer job.mu.Unlock()
		job.endedAt = time.Now()
		job.pid = 0
		if err != nil {
			if job.status != StatusKilled {
				job.status = StatusFailed
			}
			job.errStr = err.Error()
			if exitErr, ok := err.(*exec.ExitError); ok {
				job.exitCode = exitErr.ExitCode()
			}
		} else if job.status != StatusKilled {
			job.status = StatusDone
			job.exitCode = 0
		}
	}()
	return nil
}

func (m *Manager) startCmdWithPty(id string) error {
	job := m.get(id)
	if job == nil {
		return errors.New("job not found")
	}
	job.mu.Lock()
	defer job.mu.Unlock()

	if job.status != StatusPending {
		return errors.New("job not in pending status")
	}
	if !m.tryAddWorker() {
		job.status = StatusFailed
		job.errStr = "manager closed"
		return errors.New("manager closed")
	}
	cmd := buildCmd(job.SubmitOptions)
	// 用 PTY 替代 pipe，防止交互式程序直写 /dev/tty 破坏 TUI
	ptmx, err := pty.Start(cmd)
	if err != nil {
		m.wg.Done()
		job.status = StatusFailed
		job.errStr = err.Error()
		return err
	}
	job.ptmx = ptmx
	job.stdin = nil // PTY 模式通过 ptmx 写 stdin

	job.cmd = cmd
	job.pid = cmd.Process.Pid
	job.status = StatusRunning
	job.startedAt = time.Now()

	copyDone := make(chan struct{})
	go func() {
		copyStream(ptmx, &job.stdoutBuf, &job.mu)
		close(copyDone)
	}()

	go func() {
		defer m.wg.Done()
		err := cmd.Wait()
		// 先等输出拷贝完成再置终态，超时则关闭 ptmx 防止后台残留进程卡住收尾
		select {
		case <-copyDone:
		case <-time.After(time.Second):
			ptmx.Close()
			<-copyDone
		}
		ptmx.Close()
		job.mu.Lock()
		defer job.mu.Unlock()
		job.endedAt = time.Now()
		job.pid = 0
		if err != nil {
			if job.status != StatusKilled {
				job.status = StatusFailed
			}
			job.errStr = err.Error()
			if exitErr, ok := err.(*exec.ExitError); ok {
				job.exitCode = exitErr.ExitCode()
			}
		} else if job.status != StatusKilled {
			job.status = StatusDone
			job.exitCode = 0
		}
	}()

	return nil
}

func statusSnapshot(job *Job) StatusInfo {
	job.mu.Lock()
	defer job.mu.Unlock()
	return StatusInfo{
		ID:        job.ID,
		Status:    job.status,
		PID:       job.pid,
		ExitCode:  job.exitCode,
		Error:     job.errStr,
		Command:   job.Command,
		CreatedAt: job.createdAt,
		StartedAt: job.startedAt,
		EndedAt:   job.endedAt,
	}
}

// Status 返回指定任务的状态信息。
func (m *Manager) Status(id string) StatusInfo {
	job := m.get(id)
	if job == nil {
		return StatusInfo{ID: id, Status: "not-found"}
	}
	return statusSnapshot(job)
}

// StatusAll 返回所有任务的状态列表。
func (m *Manager) StatusAll() []StatusInfo {
	m.mu.RLock()
	jobs := make([]*Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		jobs = append(jobs, job)
	}
	m.mu.RUnlock()

	res := make([]StatusInfo, 0, len(jobs))
	for _, job := range jobs {
		res = append(res, statusSnapshot(job))
	}
	return res
}

// Output 返回指定任务缓存的 stdout 或 stderr 字节副本。
func (m *Manager) Output(id string, opts OutputOptions) ([]byte, error) {
	job := m.get(id)
	if job == nil {
		return nil, errors.New("job not found")
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	var buf *bytes.Buffer
	if strings.ToLower(opts.Stream) == "stderr" {
		buf = &job.stderrBuf
	} else {
		buf = &job.stdoutBuf
	}
	data := buf.Bytes()
	// 锁内拷贝数据返回，防止锁外访问 buffer 底层切片发生竞争
	out := make([]byte, len(data))
	copy(out, data)
	return out, nil
}

// WriteStdin 向运行中任务的标准输入写入数据。
func (m *Manager) WriteStdin(id string, data []byte) error {
	job := m.get(id)
	if job == nil {
		return errors.New("job not found")
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.status != StatusRunning {
		return errors.New("job not running")
	}
	if job.ptmx != nil {
		_, err := job.ptmx.Write(data)
		return err
	}
	if job.stdin == nil {
		return errors.New("stdin not available")
	}
	_, err := job.stdin.Write(data)
	return err
}

// signals 仅收录 Windows syscall 也定义的值以保证跨平台编译（Windows 运行期走 Kill）。
var signals = map[string]syscall.Signal{
	"HUP":  syscall.SIGHUP,
	"INT":  syscall.SIGINT,
	"QUIT": syscall.SIGQUIT,
	"ABRT": syscall.SIGABRT,
	"TERM": syscall.SIGTERM,
	"KILL": syscall.SIGKILL,
}

// Signal 向运行中任务发送指定信号（Windows 仅支持强制结束）。
func (m *Manager) Signal(id, signal string) error {
	job := m.get(id)
	if job == nil {
		return errors.New("job not found")
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.status != StatusRunning {
		return errors.New("job not running")
	}
	if job.cmd == nil || job.cmd.Process == nil {
		return errors.New("process not available")
	}
	if runtime.GOOS == "windows" {
		return job.cmd.Process.Kill()
	}
	name := strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(signal), "SIG"))
	sig, ok := signals[name]
	if !ok {
		return fmt.Errorf("unsupported signal %q; want one of SIGHUP/SIGINT/SIGQUIT/SIGABRT/SIGTERM/SIGKILL", signal)
	}
	return job.cmd.Process.Signal(sig)
}

// Kill 强制终止指定任务。
func (m *Manager) Kill(id string) error {
	job := m.get(id)
	if job == nil {
		return errors.New("job not found")
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	return killJobLocked(job)
}

// Close 终止所有运行中的后台任务、清空作业表并等待收尾协程退出。
func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	jobs := make([]*Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		jobs = append(jobs, job)
	}
	m.jobs = map[string]*Job{}
	m.mu.Unlock()

	var errs []error
	for _, job := range jobs {
		job.mu.Lock()
		if job.status == StatusRunning {
			if err := killJobLocked(job); err != nil && !errors.Is(err, os.ErrProcessDone) {
				errs = append(errs, err)
			}
		}
		job.mu.Unlock()
	}
	m.wg.Wait()
	return errors.Join(errs...)
}

func (m *Manager) tryAddWorker() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return false
	}
	m.wg.Add(1)
	return true
}

func killJobLocked(job *Job) error {
	if job.cmd == nil || job.cmd.Process == nil {
		return errors.New("process not available")
	}
	if err := job.cmd.Process.Kill(); err != nil {
		return err
	}
	if job.ptmx != nil {
		_ = job.ptmx.Close()
	}
	if job.stdin != nil {
		_ = job.stdin.Close()
	}
	job.status = StatusKilled
	job.endedAt = time.Now()
	job.pid = 0
	return nil
}

func (m *Manager) get(id string) *Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.jobs[id]
}

// copyStream 分块读取 PTY 输出并按块加锁写入 buf，保证运行中可并发读取已输出内容。
func copyStream(r io.Reader, buf *bytes.Buffer, mu *sync.Mutex) {
	b := make([]byte, 32*1024)
	for {
		n, err := r.Read(b)
		if n > 0 {
			mu.Lock()
			buf.Write(b[:n])
			mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// pipeWaitDelay 限制 pipe 模式下进程退出后等待输出收尾的时长。
const pipeWaitDelay = 2 * time.Second

// lockedWriter 复用 Job 的互斥锁与缓冲区接收 exec 拷贝协程的输出，确保与 Output() 并发安全。
type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func buildCmd(opts SubmitOptions) *exec.Cmd {
	cmd := exec.Command(opts.Command, opts.Args...)
	if opts.WorkDir != "" {
		cmd.Dir = opts.WorkDir
	}
	return cmd
}
