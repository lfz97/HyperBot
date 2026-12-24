//go:build !windows

package localexec

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

type procPlatformState struct{}

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func (procPlatformState) attach(*exec.Cmd) error { return nil }
func (procPlatformState) close()                 {}

func (procPlatformState) kill(p *os.Process) error {
	return signalProcessGroup(p, syscall.SIGKILL)
}

func (procPlatformState) signal(p *os.Process, sig syscall.Signal) error {
	return signalProcessGroup(p, sig)
}

func signalProcessGroup(p *os.Process, sig syscall.Signal) error {
	if p == nil || p.Pid <= 0 {
		return errors.New("process not available")
	}
	err := syscall.Kill(-p.Pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		if sig == syscall.SIGKILL {
			return p.Kill()
		}
		return p.Signal(sig)
	}
	return err
}
