// Package ax drives an application that is already running and offers no
// other way in, through the macOS Accessibility API: an Electron app started
// without --remote-debugging-port (its port cannot be opened afterwards), or
// any native app. Nothing is restarted, injected or signalled.
//
// The calls live in a small Swift helper (helper.swift) kept running beside
// the server, which stays pure Go.
//
// Input, from what a user never notices to what they do:
//   - a click is the element's own accessibility action, typed text and keys
//     are posted to the process: the app stays in the background, the pointer
//     does not move;
//   - what has no such equivalent (double, middle or modified clicks, hover,
//     drag, wheel) uses the real pointer, and is refused when another app's
//     window covers the spot.
//
// There is no JavaScript, console, network or navigation here: those need the
// DevTools port.
package ax

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed helper.swift
var helperSource []byte

// compileTimeout bounds one swiftc run (about 2 s, 10 with a cold cache).
const compileTimeout = 3 * time.Minute

var buildMu sync.Mutex

// ErrPlatform is returned everywhere but on macOS.
var ErrPlatform = errors.New("driving an app that has no debugging port needs the macOS Accessibility API: on this system, start the app with --remote-debugging-port and attach to that endpoint")

// helperPath returns the compiled helper, building it on first use. It is
// cached by source digest and published with a rename, so several servers may
// build at once and an interrupted build leaves nothing behind.
func helperPath(ctx context.Context) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", ErrPlatform
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate the cache directory: %w", err)
	}
	sum := sha256.Sum256(helperSource)
	root := filepath.Join(cache, "mcp-app-desktop", "ax")
	bin := filepath.Join(root, "helper-"+hex.EncodeToString(sum[:6]))

	buildMu.Lock()
	defer buildMu.Unlock()
	if st, err := os.Stat(bin); err == nil && st.Mode().IsRegular() && st.Mode()&0o100 != 0 {
		now := time.Now()
		_ = os.Chtimes(bin, now, now) // in use: see pruneHelpers
		return bin, nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(root, "build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	src, out := filepath.Join(tmp, "helper.swift"), filepath.Join(tmp, "helper")
	if err := os.WriteFile(src, helperSource, 0o600); err != nil {
		return "", err
	}
	cctx, cancel := context.WithTimeout(ctx, compileTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "xcrun", "swiftc", "-O", "-swift-version", "5", "-module-cache-path", filepath.Join(tmp, "modules"), src, "-o", out)
	if msg, err := cmd.CombinedOutput(); err != nil {
		if errors.Is(err, exec.ErrNotFound) || strings.Contains(string(msg), "xcode-select") {
			return "", fmt.Errorf("the Accessibility helper is compiled on first use and needs the Xcode Command Line Tools: run xcode-select --install, then attach again")
		}
		return "", fmt.Errorf("compile the Accessibility helper: %w\n%s", err, msg)
	}
	if err := os.Rename(out, bin); err != nil {
		return "", err
	}
	pruneHelpers(root, time.Now().Add(-helperKept))
	return bin, nil
}

// helperKept is how long a helper nobody attached with stays on disk.
const helperKept = 30 * 24 * time.Hour

// pruneHelpers removes the helpers of versions not used since cutoff. Never
// one that may be running: another version of this server has its own, and
// macOS takes Screen Recording away from a process whose executable is gone
// (every capture of an open session was refused, 2026-12-21).
func pruneHelpers(root string, cutoff time.Time) {
	old, _ := filepath.Glob(filepath.Join(globEscape(root), "helper-*"))
	for _, f := range old {
		if st, err := os.Stat(f); err == nil && st.ModTime().Before(cutoff) {
			_ = os.Remove(f)
		}
	}
}
