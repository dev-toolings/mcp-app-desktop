//go:build windows

package desktop

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestProfileRemoveDoesNotFollowJunctionsWindows removes a profile under
// %LOCALAPPDATA%, which a packaged (MSIX) host redirects to its private
// LocalCache: os.RemoveAll refuses that redirection as a reparse
// ("openfdat …: too many levels of symbolic links"). The profile holds a
// junction (and, when the account may create one, a symbolic link) to a
// directory outside it: the links go, their target stays whole.
func TestProfileRemoveDoesNotFollowJunctionsWindows(t *testing.T) {
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		t.Skip("LOCALAPPDATA not set")
	}
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	root := filepath.Join(local, "mcp-app-desktop-test-"+hex.EncodeToString(buf))
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := removeTree(root); err != nil {
			t.Errorf("cleanup of %s: %v", root, err)
		}
	})
	// The identifier data sits directly under %LOCALAPPDATA%, as a Tauri
	// app's does: only an entry named after this test's random id matches.
	prev := identifierDataRoots
	identifierDataRoots = func() []string { return []string{local} }
	t.Cleanup(func() { identifierDataRoots = prev })

	outside := t.TempDir()
	keep := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(keep, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := newProfile(filepath.Join(root, "profiles"))
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(local, "com.example.mcp-app-desktop-test."+p.ID)
	t.Cleanup(func() {
		if _, err := os.Lstat(data); err == nil {
			_ = removeTree(data)
		}
	})
	for _, d := range []string{p.Dir, data} {
		if err := os.MkdirAll(filepath.Join(d, "EBWebView", "Default"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "EBWebView", "Default", "Cookies"), []byte("x"), 0o400); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(d, "EBWebView", "junction"), outside).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J: %v %s", err, out)
		}
		if err := os.Symlink(outside, filepath.Join(d, "symlink")); err != nil {
			t.Logf("no symbolic link (needs the privilege or developer mode): %v", err)
		}
	}
	removed, err := p.remove()
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("removed %v, want the profile dir and the identifier data", removed)
	}
	for _, d := range []string{p.Dir, data} {
		if _, err := os.Lstat(d); !os.IsNotExist(err) {
			t.Errorf("%s still there: %v", d, err)
		}
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "outside" {
		t.Fatalf("the junction target was touched: %q %v", b, err)
	}
}
