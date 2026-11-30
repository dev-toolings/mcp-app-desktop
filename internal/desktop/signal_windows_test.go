//go:build windows

package desktop

import (
	"os"
	"syscall"
)

// sendSignal has no signals to send on Windows: every one ends the process,
// as TerminateProcess does. The e2e scenarios that use it need ps and stay
// Unix-only in practice; this keeps the package's tests compiling.
func sendSignal(pid int, sig syscall.Signal) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
