//go:build windows

package desktop

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Windows has no process groups, and `ps` does not exist there to record the
// descendants: every launched process is put in a job object of its own
// instead. Whatever it starts joins the job, an orphan whose parent has gone
// included, so the whole tree is ended with one TerminateJobObject and the
// survivors are read from the job.
//
// The job is not created with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE: a dev
// command must outlive the server that launched it (devsession.go), and its
// job handle closes with the server.

// procSys is the job holding the launched process and its descendants;
// 0 when none could be set up (the taskkill fallback then applies).
type procSys struct {
	job syscall.Handle
}

var (
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = kernel32.NewProc("CreateJobObjectW")
	procAssignProcessToJobObject = kernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = kernel32.NewProc("TerminateJobObject")
	procQueryInformationJob      = kernel32.NewProc("QueryInformationJobObject")
	procNtResumeProcess          = syscall.NewLazyDLL("ntdll.dll").NewProc("NtResumeProcess")
	user32                       = syscall.NewLazyDLL("user32.dll")
	procEnumWindows              = user32.NewProc("EnumWindows")
	procGetWindowThreadProcessId = user32.NewProc("GetWindowThreadProcessId")
	procIsWindowVisible          = user32.NewProc("IsWindowVisible")
	procPostMessageW             = user32.NewProc("PostMessageW")
)

const (
	createSuspended            = 0x00000004
	processSetQuota            = 0x0100
	processTerminate           = 0x0001
	processSuspendResume       = 0x0800
	jobObjectBasicAccounting   = 1
	jobObjectBasicProcessIDs   = 3
	errorMoreData              = syscall.Errno(234)
	wmClose                    = 0x0010
	jobTerminateExitCode       = 1
	jobTerminateConfirmTimeout = 3 * time.Second
)

func setProcessGroup(cmd *exec.Cmd) {}

// startProcess starts cmd suspended, puts it in a new job and only then lets
// it run: nothing it starts can escape the job by being created before the
// assignment. A job that cannot be set up (an older system refusing nested
// jobs, a host job forbidding it) is reported on stderr and the process runs
// without one.
func startProcess(cmd *exec.Cmd) (procSys, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createSuspended
	if err := cmd.Start(); err != nil {
		return procSys{}, err
	}
	// The process is suspended and cmd holds a handle on it: its pid cannot
	// be recycled before OpenProcess.
	h, err := syscall.OpenProcess(processSetQuota|processTerminate|processSuspendResume, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return procSys{}, fmt.Errorf("open launched process: %w", err)
	}
	defer syscall.CloseHandle(h)
	var sys procSys
	job, _, jerr := procCreateJobObjectW.Call(0, 0)
	if job != 0 {
		if ok, _, aerr := procAssignProcessToJobObject.Call(job, uintptr(h)); ok != 0 {
			sys.job = syscall.Handle(job)
		} else {
			_ = syscall.CloseHandle(syscall.Handle(job))
			jerr = aerr
		}
	}
	if sys.job == 0 && cmd.Stderr != nil {
		fmt.Fprintf(cmd.Stderr, "mcp-app-desktop: no job object for pid %d (%v): stop may leave descendants running\n", cmd.Process.Pid, jerr)
	}
	if st, _, _ := procNtResumeProcess.Call(uintptr(h)); st != 0 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if sys.job != 0 {
			_ = syscall.CloseHandle(sys.job)
		}
		return procSys{}, fmt.Errorf("resume launched process: NTSTATUS 0x%x", st)
	}
	return sys, nil
}

// jobPIDs lists the processes running in the job (at most the first 4096).
func jobPIDs(job syscall.Handle) ([]int, error) {
	// JOBOBJECT_BASIC_PROCESS_ID_LIST
	var list struct {
		Assigned, Listed uint32
		PIDs             [4096]uintptr
	}
	ok, _, err := procQueryInformationJob.Call(uintptr(job), jobObjectBasicProcessIDs,
		uintptr(unsafe.Pointer(&list)), unsafe.Sizeof(list), 0)
	if ok == 0 && err != errorMoreData {
		return nil, err
	}
	out := make([]int, 0, list.Listed)
	for _, pid := range list.PIDs[:min(int(list.Listed), len(list.PIDs))] {
		out = append(out, int(pid))
	}
	return out, nil
}

// jobActive is the number of processes still running in the job.
func jobActive(job syscall.Handle) (int, error) {
	// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION
	var info struct {
		TotalUserTime, TotalKernelTime, ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime int64
		TotalPageFaultCount, TotalProcesses, ActiveProcesses, TotalTerminatedProcesses     uint32
	}
	ok, _, err := procQueryInformationJob.Call(uintptr(job), jobObjectBasicAccounting,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), 0)
	if ok == 0 {
		return 0, err
	}
	return int(info.ActiveProcesses), nil
}

var (
	enumMu      sync.Mutex
	enumTargets map[uint32]bool
	enumClosed  map[int]bool
	enumWindows = syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		var pid uint32
		procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if enumTargets[pid] {
			if vis, _, _ := procIsWindowVisible.Call(hwnd); vis != 0 {
				procPostMessageW.Call(hwnd, wmClose, 0, 0)
				enumClosed[int(pid)] = true
			}
		}
		return 1
	})
)

// closeWindows asks the visible top-level windows of pids to close, as
// taskkill without /F does; it returns the pids that own one. A console
// process has none: it is ended by the job.
func closeWindows(pids []int) map[int]bool {
	enumMu.Lock()
	defer enumMu.Unlock()
	enumTargets, enumClosed = map[uint32]bool{}, map[int]bool{}
	for _, pid := range pids {
		enumTargets[uint32(pid)] = true
	}
	procEnumWindows.Call(enumWindows, 0)
	closed := enumClosed
	enumTargets, enumClosed = nil, nil
	return closed
}

// terminateSys ends the job: the windows of its processes are asked to close
// and given terminateGrace to do so, then every process left in the job is
// terminated. It returns the pids still in the job after that, and false when
// the process has no job.
func (p *ownedProc) terminateSys() ([]int, bool) {
	job := p.sys.job
	if job == 0 {
		return nil, false
	}
	p.release()
	defer func() {
		_ = syscall.CloseHandle(job)
		p.sys.job = 0
	}()
	empty := func() bool {
		n, err := jobActive(job)
		return err == nil && n == 0
	}
	if pids, err := jobPIDs(job); err == nil && len(pids) > 0 {
		windowed := closeWindows(pids)
		for deadline := time.Now().Add(terminateGrace); len(windowed) > 0 && time.Now().Before(deadline); {
			time.Sleep(200 * time.Millisecond)
			if empty() {
				return nil, true
			}
			live, err := jobPIDs(job)
			if err != nil {
				break
			}
			still := false
			for _, pid := range live {
				if windowed[pid] {
					still = true
					break
				}
			}
			if !still {
				break
			}
		}
	}
	if !empty() {
		procTerminateJobObject.Call(uintptr(job), jobTerminateExitCode)
	}
	for deadline := time.Now().Add(jobTerminateConfirmTimeout); !empty() && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	if empty() {
		return nil, true
	}
	survivors, _ := jobPIDs(job)
	return survivors, true
}

// signalGroup has no process-group semantics on Windows: taskkill the tree
// (the fallback for a process without a job).
func signalGroup(pid int, kill bool) {
	args := []string{"/PID", strconv.Itoa(pid), "/T"}
	if kill {
		args = append(args, "/F")
	}
	_ = exec.Command("taskkill", args...).Run()
}

func signalPID(pid int, kill bool) {
	if !kill {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// processGroupOf is unsupported: a dev command is never adopted on Windows.
func processGroupOf(pid int) (int, error) { return 0, errors.New("no process groups on Windows") }

// groupAlive cannot be told without process groups: assume it is.
func groupAlive(pgid int) bool { return true }
