//go:build darwin

package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Opt-in: MCP_APP_DESKTOP_E2E_ELECTRON is an Electron executable. The app is
// started as a user starts one, without any debugging port, in a window that
// never has the focus; the process running the tests needs the Accessibility
// and Screen Recording permissions.
func TestE2EAttachToAnAppWithoutADebuggingPort(t *testing.T) {
	bin := os.Getenv("MCP_APP_DESKTOP_E2E_ELECTRON")
	if bin == "" {
		t.Skip("set MCP_APP_DESKTOP_E2E_ELECTRON to an Electron executable")
	}
	fixture, err := filepath.Abs("testdata/axapp")
	if err != nil {
		t.Fatal(err)
	}
	app := exec.Command(bin, fixture, "--user-data-dir="+t.TempDir())
	if err := app.Start(); err != nil {
		t.Fatal(err)
	}
	quit := func() { _ = app.Process.Kill(); _ = app.Wait() }
	defer quit()

	s, err := New(Options{ArtifactsRoot: t.TempDir(), Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c := toolCaller{t: t, s: s, ctx: ctx}
	front := func() string {
		out, _ := exec.Command("lsappinfo", "front").Output()
		return strings.TrimSpace(string(out))
	}
	before := front()
	has := func(out string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
	}
	shows := func(text string) {
		t.Helper()
		c.ok("wait_for", map[string]any{"text": text, "timeout_ms": 3000})
	}

	var out string
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		var failed bool
		if out, failed = c.do("attach", map[string]any{"pid": app.Process.Pid}); !failed && strings.Contains(out, "Save") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not attached: %s", out)
		}
		if !failed { // attached before the window opened
			c.ok("stop", nil)
		}
	}
	has(out, "electron app", "ax pid:", "b Save", "Home", "t Email", "Model", "New thread", "index.html")
	for _, noise := range []string{"close window", "m Red"} {
		if strings.Contains(out, noise) {
			t.Errorf("%q must not be offered: a title bar button, or the inside of a <select>", noise)
		}
	}
	has(c.ok("attach", map[string]any{"pid": app.Process.Pid}), "Already attached")
	has(c.ok("status", nil), "ax=pid:", "state=running")

	// Clicks: click handlers, pointerdown handlers (Radix menus), the right
	// button, an element with no role, one out of view.
	c.ok("click", map[string]any{"target": "#save"})
	shows("saved")
	has(c.ok("click", map[string]any{"target": `getByRole("button", { name: "Open menu" })`}), "Rename", "Archive")
	c.ok("click", map[string]any{"target": `getByRole("menuitem", { name: "Archive" })`})
	shows("menu Archive")
	c.ok("click", map[string]any{"target": "#save", "button": "right"})
	shows("context menu")
	c.ok("click", map[string]any{"target": `getByText("Clickable card")`})
	shows("card clicked")
	c.ok("click", map[string]any{"target": `getByRole("button", { name: "Far button" })`})
	shows("far clicked")
	// The view comes 200 ms after the URL: the diff must hold it.
	has(c.ok("click", map[string]any{"target": "#settings"}), "Settings action")
	if out, failed := c.do("click", map[string]any{"target": `getByRole("button", { name: "Twin" })`}); !failed {
		t.Errorf("an ambiguous target was clicked: %s", out)
	}
	if out, failed := c.do("click", map[string]any{"target": "#off", "timeout_ms": 300}); !failed || !strings.Contains(out, "disabled") {
		t.Errorf("a disabled button was clicked: %s", out)
	}

	// Typing: an input, a rich text composer where Enter sends, its line
	// breaks, replacing, appending, a long text, a masked field.
	c.ok("type", map[string]any{"target": `getByLabel("Email")`, "text": "ada@example.org"})
	shows("email=ada@example.org")
	c.ok("type", map[string]any{"target": `getByLabel("Folder")`, "text": "~/Documents/a rather long path/to a folder"})
	shows("path=~/Documents/a rather long path/to a folder")
	editor := `getByLabel("Message")`
	c.ok("type", map[string]any{"target": editor, "text": "Où ça ? 你好\nligne 2"})
	shows(`message="Où ça ? 你好\nligne 2" via insertText,insertLineBreak`)
	c.ok("type", map[string]any{"target": editor, "text": "remplacé"})
	shows(`message="remplacé"`)
	c.ok("type", map[string]any{"target": editor, "text": " puis envoyé", "append": true, "submit": true})
	shows(`sent "remplacé puis envoyé"`)
	long := strings.TrimSpace(strings.Repeat("Un paragraphe assez long, éàç. ", 40))
	// The composer takes one character at a time: a long text must not go in runs.
	c.ok("type", map[string]any{"target": editor, "text": long})
	c.ok("wait_for", map[string]any{"text": long, "timeout_ms": 1000})
	c.ok("type", map[string]any{"target": editor, "text": "", "snapshot": "none"})
	start := time.Now()
	c.ok("type", map[string]any{"target": `getByLabel("Notes")`, "text": long})
	if d := time.Since(start); d > 6*time.Second {
		t.Errorf("typing %d characters took %s", len(long), d)
	}
	shows(long)
	c.ok("type", map[string]any{"target": `getByLabel("Notes")`, "text": ""})
	shows(`notes=""`)
	c.ok("type", map[string]any{"target": `getByLabel("Secret")`, "text": "hunter2"})
	shows("secret length 7")
	c.ok("press", map[string]any{"key": "cmd+k"})
	shows("cmd+k")

	c.ok("select", map[string]any{"target": `getByLabel("Colour")`, "values": []any{"Blue"}})
	shows("colour Blue")
	c.ok("select", map[string]any{"target": `getByLabel("Model")`, "values": []any{"Large"}})
	shows("model Large")
	c.ok("scroll", map[string]any{"target": "#far"})
	c.ok("wait_for", map[string]any{"target": "#menu-list", "state": "hidden"})

	has(c.ok("screenshot", nil), "[image image/jpeg")
	has(c.ok("screenshot", map[string]any{"target": "#save", "format": "png"}), "[image image/png")
	for tool, args := range map[string]map[string]any{"eval": {"expression": "1"}, "reload": nil, "navigate": {"url": "https://example.org"}} {
		if out, failed := c.do(tool, args); !failed || !strings.Contains(out, "--remote-debugging-port") {
			t.Errorf("%s must say what it needs: %s", tool, out)
		}
	}
	if after := front(); after != before {
		t.Errorf("the application in front changed: %s → %s", before, after)
	}

	// The app quits: the next call says so instead of hanging.
	quit()
	if out, failed := c.do("snapshot", nil); !failed || !strings.Contains(out, "quit") {
		t.Errorf("after the app quit: %s", out)
	}
	has(c.ok("stop", nil), "closed")
}
