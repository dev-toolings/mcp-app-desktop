//go:build !windows

package desktop

import (
	"os/exec"
	"syscall"
)

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// procSys holds nothing on Unix: the process group and the ps record do.
type procSys struct{}

// startProcess starts cmd in its own process group.
func startProcess(cmd *exec.Cmd) (procSys, error) {
	setProcessGroup(cmd)
	return procSys{}, cmd.Start()
}

// terminateSys has nothing to add on Unix: terminate signals the group and
// the recorded descendants.
func (p *ownedProc) terminateSys() ([]int, bool) { return nil, false }

// signalGroup sends SIGTERM (or SIGKILL) to a whole process group.
func signalGroup(pgid int, kill bool) {
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	_ = syscall.Kill(-pgid, sig)
}

// signalPID sends SIGTERM (or SIGKILL) to one process.
func signalPID(pid int, kill bool) {
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	_ = syscall.Kill(pid, sig)
}

// processGroupOf returns the process group of pid.
func processGroupOf(pid int) (int, error) { return syscall.Getpgid(pid) }

// groupAlive reports whether any process of the group remains (one that
// belongs to another user counts: it exists).
func groupAlive(pgid int) bool {
	if pgid <= 1 {
		return true
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || err == syscall.EPERM
}
