//go:build !windows

package desktop

import "syscall"

// sendSignal delivers sig to pid (the e2e scenarios simulate crashes and
// dev-loop restarts with it).
func sendSignal(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }
