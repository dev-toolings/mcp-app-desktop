//go:build windows

package desktop

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The process tree of TestTerminateStopsTheWholeTreeWindows, played by the
// test binary itself:
//
//	root ─┬─ mid-stay ── leaf
//	      └─ mid-exit ── leaf   (mid-exit returns at once: its leaf is orphaned)
const (
	treeRoleEnv = "MCP_APP_DESKTOP_TEST_TREE_ROLE"
	treeDirEnv  = "MCP_APP_DESKTOP_TEST_TREE_DIR"
)

func TestProcTreeHelper(t *testing.T) {
	role := os.Getenv(treeRoleEnv)
	if role == "" {
		t.Skip("helper process of TestTerminateStopsTheWholeTreeWindows")
	}
	dir := os.Getenv(treeDirEnv)
	spawn := func(child string) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestProcTreeHelper$")
		cmd.Env = append(os.Environ(), treeRoleEnv+"="+child)
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	switch role {
	case "root":
		spawn("mid-stay")
		spawn("mid-exit")
	case "mid-stay", "mid-exit":
		spawn("leaf")
	}
	name := filepath.Join(dir, fmt.Sprintf("%s-%d", role, os.Getpid()))
	if err := os.WriteFile(name, nil, 0o600); err != nil {
		os.Exit(2)
	}
	if role == "mid-exit" {
		os.Exit(0)
	}
	time.Sleep(10 * time.Minute)
	os.Exit(0)
}

// Rights the test holds on each member of the tree.
const treeAccess = 0x0001 | 0x1000 | 0x00100000 // TERMINATE | QUERY_LIMITED_INFORMATION | SYNCHRONIZE

func TestTerminateStopsTheWholeTreeWindows(t *testing.T) {
	dir := t.TempDir()
	env := append(os.Environ(), treeRoleEnv+"=root", treeDirEnv+"="+dir)
	p, err := startOwned(os.Args[0], []string{"-test.run=^TestProcTreeHelper$"}, env, "", NewRing(100), "")
	if err != nil {
		t.Fatal(err)
	}
	// Every member found is held by a handle: its pid cannot be recycled
	// before the check, and a survivor is ended by the test, not left behind.
	handles := map[string]syscall.Handle{}
	t.Cleanup(func() {
		for _, h := range handles {
			_ = syscall.TerminateProcess(h, 1)
			_ = syscall.CloseHandle(h)
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if _, ok := handles[e.Name()]; ok {
				continue
			}
			pid, _ := strconv.Atoi(e.Name()[strings.LastIndexByte(e.Name(), '-')+1:])
			h, err := syscall.OpenProcess(treeAccess, false, uint32(pid))
			if err == nil {
				handles[e.Name()] = h
			}
		}
		if len(entries) == 5 && len(handles) >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the tree did not start: %v", entries)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Wait for mid-exit to be gone: its leaf's parent is then dead.
	for name, h := range handles {
		if strings.HasPrefix(name, "mid-exit-") {
			if ev, _ := syscall.WaitForSingleObject(h, 10000); ev != syscall.WAIT_OBJECT_0 {
				t.Fatal("mid-exit did not exit")
			}
			_ = syscall.CloseHandle(h)
			delete(handles, name)
		}
	}
	if n := len(handles); n != 4 {
		t.Fatalf("expected root, mid-stay and two leaves alive, got %d", n)
	}
	start := time.Now()
	survivors := p.terminate()
	if survivors != nil {
		t.Fatalf("survivors reported: %v", survivors)
	}
	for name, h := range handles {
		if ev, _ := syscall.WaitForSingleObject(h, 5000); ev != syscall.WAIT_OBJECT_0 {
			t.Errorf("%s still running after terminate", name)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("terminate took %s for windowless processes", d)
	}
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Error("the root is not seen as exited")
	}
}
