package ax

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dev-toolings/mcp-app-desktop/internal/driver"
	"github.com/dev-toolings/mcp-app-desktop/internal/engine"
)

// fake answers the helper's commands from a scripted window.
type fake struct {
	snap   string // JSON of the nodes
	calls  []string
	answer map[string]string // command → JSON result
	fail   map[string]error
}

func (f *fake) close() {}

func (f *fake) call(_ context.Context, cmd string, args map[string]any, out any) error {
	line := cmd
	for _, k := range []string{"el", "action", "text", "code", "char", "mods", "count", "x", "y"} {
		if v, ok := args[k]; ok {
			line += fmt.Sprintf(" %s=%v", k, v)
		}
	}
	if cmd != "snapshot" && cmd != "windows" {
		f.calls = append(f.calls, line)
	}
	if err := f.fail[cmd]; err != nil {
		return err
	}
	const win = `{"wid":7,"title":"Demo","frame":{"x":100,"y":50,"w":800,"h":600}}`
	res := f.answer[cmd]
	switch {
	case cmd == "windows":
		res = "[" + win + "]"
	case cmd == "snapshot":
		res = `{"window":` + win + `,"nodes":` + f.snap + `}`
	case res == "":
		res = map[string]string{"press": `{"done":true}`, "focus": `{"focused":true}`}[cmd]
	}
	if out == nil || res == "" {
		return nil
	}
	return json.Unmarshal([]byte(res), out)
}

const demo = `[
 {"el":1,"p":-1,"r":"AXWindow","t":"Demo"},
 {"el":2,"p":0,"r":"AXWebArea","u":"t3code://app/home"},
 {"el":3,"p":1,"r":"AXHeading","num":2,"t":"Threads","b":{"x":110,"y":80,"w":90,"h":20}},
 {"el":4,"p":2,"r":"AXStaticText","v":"Threads","b":{"x":110,"y":80,"w":90,"h":20}},
 {"el":5,"p":1,"r":"AXButton","t":"New thread","dom":"new","b":{"x":110,"y":110,"w":90,"h":20}},
 {"el":6,"p":1,"r":"AXButton","t":"Delete","off":true,"b":{"x":110,"y":140,"w":90,"h":20}},
 {"el":7,"p":1,"r":"AXPopUpButton","t":"Options","b":{"x":110,"y":170,"w":90,"h":20}},
 {"el":8,"p":1,"r":"AXPopUpButton","t":"Colour","v":"Red","b":{"x":110,"y":200,"w":90,"h":20}},
 {"el":9,"p":1,"r":"AXCheckBox","sr":"AXToggleButton","num":1,"t":"Pin","b":{"x":110,"y":230,"w":90,"h":20}},
 {"el":10,"p":1,"r":"AXTextArea","t":"Message","v":"hello","b":{"x":110,"y":260,"w":90,"h":20}},
 {"el":11,"p":1,"r":"AXList","t":"Models"},
 {"el":12,"p":10,"r":"AXStaticText","v":"Recent","b":{"x":110,"y":290,"w":90,"h":20}},
 {"el":13,"p":10,"r":"AXStaticText","v":"Opus","opt":true,"b":{"x":110,"y":320,"w":90,"h":20}},
 {"el":14,"p":1,"r":"AXButton","t":"Row","b":{"x":110,"y":350,"w":90,"h":20}},
 {"el":15,"p":1,"r":"AXButton","t":"Row","b":{"x":110,"y":380,"w":90,"h":20}},
 {"el":16,"p":1,"r":"AXButton","t":"Ghost","b":{"x":110,"y":380,"w":0,"h":0}},
 {"el":17,"p":0,"r":"AXButton","sr":"AXCloseButton"}
]`

func window(t *testing.T, f *fake) *Window {
	t.Helper()
	a := newApp(Process{PID: 42, Name: "Demo"}, f)
	w, err := a.Window(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	return w.(*Window)
}

func TestSnapshotSpeaksTheVocabularyOfTheOtherBackends(t *testing.T) {
	f := &fake{snap: demo}
	w := window(t, f)
	res, err := w.Snapshot(context.Background(), engine.LevelContent, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	var walk func([]engine.ExtractedNode)
	walk = func(ns []engine.ExtractedNode) {
		for _, n := range ns {
			got = append(got, strings.TrimSpace(n.Ref+" "+n.Role+" "+n.Name))
			walk(n.Children)
		}
	}
	walk(res.Nodes)
	// The heading's own text is not repeated, the window's close button is not
	// offered, a pop-up button with a value is a combobox and one without a button.
	want := []string{"heading Threads", "@1 button New thread", "@2 button Delete", "@3 button Options", "@4 combobox Colour",
		"@5 button Pin", "@6 textbox Message", "StaticText Recent", "@7 option Opus", "@8 button Row", "@9 button Row", "@10 button Ghost"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n := res.Refs["@5"]; n.Checked == nil || !*n.Checked {
		t.Error("a pressed toggle button must read checked")
	}
	if url, title, err := w.Info(context.Background()); err != nil || url != "t3code://app/home" || title != "Demo" {
		t.Errorf("info = %q %q %v", url, title, err)
	}

	// A re-render drops an element above and adds one: the others keep their ref.
	f.snap = strings.Replace(demo, `{"el":5,"p":1,"r":"AXButton","t":"New thread"`, `{"el":50,"p":1,"r":"AXButton","t":"New chat"`, 1)
	prev := w.Refs()
	if _, err := w.Snapshot(context.Background(), engine.LevelContent, ""); err != nil {
		t.Fatal(err)
	}
	diff := engine.DiffRefs(prev, w.Refs())
	if len(diff.Added) != 1 || diff.Added[0].Name != "New chat" || len(diff.Removed) != 1 || diff.Removed[0] != "@1" || len(diff.Changed) != 0 {
		t.Errorf("diff = %+v", diff)
	}
}

func TestTargets(t *testing.T) {
	f := &fake{snap: demo}
	w := window(t, f)
	ctx := context.Background()
	if _, err := w.Snapshot(ctx, engine.LevelSkeleton, ""); err != nil {
		t.Fatal(err)
	}
	for target, el := range map[string]int{
		`@1`: 5, `#new`: 5, `getByRole("button", { name: "new" })`: 5, `getByRole("button", { name: /^Opt/ })`: 7,
		`getByText("Threads")`: 4, `getByText("New thread")`: 5, `getByLabel("Message")`: 10, `getByRole("option", { name: "Opus" })`: 13,
	} {
		n, _, err := w.resolve(ctx, target, 50*time.Millisecond)
		if err != nil || n.El != el {
			t.Errorf("%s → %+v %v, want element %d", target, n, err, el)
		}
	}
	for target, want := range map[string]string{
		`getByRole("button", { name: "Row" })`:    "matches 2 visible",
		`getByRole("button", { name: "Delete" })`: "is disabled",
		`getByRole("button", { name: "Ghost" })`:  "is hidden",
		`getByRole("button", { name: "Nope" })`:   "matches nothing",
		`getByRole("button", { name: "close" })`:  "matches nothing", // the window's own button
		`.sidebar > button`:                       "no CSS selectors",
		`@99`:                                     "no snapshot",
	} {
		if _, _, err := w.resolve(ctx, target, 50*time.Millisecond); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", target, want, err)
		}
	}
	f.snap = `[{"el":1,"p":-1,"r":"AXWindow","t":"Demo"}]`
	if _, _, err := w.resolve(ctx, "@1", time.Second); err == nil || !strings.Contains(err.Error(), "Take a new snapshot") {
		t.Errorf("a ref whose element left must say so at once, got %v", err)
	}
	if err := w.Find(ctx, "@1", engine.StateHidden, time.Second); err != nil {
		t.Errorf("a removed element is hidden: %v", err)
	}
}

func TestClickStaysInTheBackgroundWhenItCan(t *testing.T) {
	ctx := context.Background()
	f := &fake{snap: demo}
	w := window(t, f)
	if note, err := w.Click(ctx, "#new", driver.ClickOptions{}); err != nil || note != "" {
		t.Fatalf("%q %v", note, err)
	}
	if got := strings.Join(f.calls, "; "); got != "press el=5 action=AXPress" {
		t.Errorf("a plain click must only be an accessibility action, got %s", got)
	}
	f.calls = nil
	note, err := w.Click(ctx, "#new", driver.ClickOptions{Count: 2})
	if err != nil || note != pointerNote {
		t.Fatalf("%q %v", note, err)
	}
	if got := f.calls[len(f.calls)-1]; !strings.HasPrefix(got, "click ") || !strings.HasSuffix(got, "count=2 x=155 y=120") {
		t.Errorf("a double click goes to the middle of the element, got %s", got)
	}
	f.fail = map[string]error{"click": &Error{Code: "covered", Message: "a window of Safari covers that point"}}
	if _, err := w.Click(ctx, "#new", driver.ClickOptions{Count: 2}); err == nil || !strings.Contains(err.Error(), "Safari") || !strings.Contains(err.Error(), "background") {
		t.Errorf("a covered window must be refused with a way out, got %v", err)
	}
}

func TestTypeReportsAnAppThatIgnoresTheKeys(t *testing.T) {
	ctx := context.Background()
	f := &fake{snap: demo, answer: map[string]string{"read_value": `{"value":"\n\n"}`}}
	w := window(t, f)
	message := `getByLabel("Message")`
	// T3 Code's composer kept its empty paragraphs and lost the text: « changed »
	// is not « holds the text » (2026-12-21).
	err := w.Type(ctx, message, "bye", driver.TypeOptions{Submit: true})
	if err == nil || !strings.Contains(err.Error(), `reads "\n\n"`) || !strings.Contains(err.Error(), "Enter was not pressed") {
		t.Fatalf("got %v", err)
	}
	if got := strings.Join(f.calls, "; "); strings.Contains(got, "code=36") {
		t.Fatalf("Enter must not follow a text the field did not take: %s", got)
	}

	// Existing text that cannot be selected would be mixed with the new one.
	f.answer["read_value"], f.calls = `{"value":"abc\ndef","selected":0}`, nil
	if err := w.Type(ctx, message, "bye", driver.TypeOptions{}); err == nil || !strings.Contains(err.Error(), "nothing was typed") {
		t.Fatalf("got %v", err)
	}
	if got := strings.Join(f.calls, "; "); strings.Contains(got, "type_text") || !strings.Contains(got, "code=126 mods=[Shift Meta]") {
		t.Fatalf("several paragraphs are selected with the keyboard, and typed over only once selected: %s", got)
	}

	f.answer["focus"], f.calls = `{"focused":false}`, nil
	if err := w.Type(ctx, message, "bye", driver.TypeOptions{}); err == nil || !strings.Contains(err.Error(), "nothing was typed") {
		t.Fatalf("want a focus error, got %v", err)
	}
	if got := strings.Join(f.calls, "; "); strings.Contains(got, "type_text") {
		t.Fatalf("keys must never go to a field without the focus: %s", got)
	}
	if err := w.Type(ctx, "#new", "x", driver.TypeOptions{}); err == nil || !strings.Contains(err.Error(), "not a text field") {
		t.Fatalf("got %v", err)
	}
}

func TestPruneHelpersKeepsTheOnesInUse(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	for name, age := range map[string]time.Duration{"helper-new": 0, "helper-other-version": 24 * time.Hour, "helper-forgotten": 40 * 24 * time.Hour} {
		f := filepath.Join(root, name)
		if err := os.WriteFile(f, nil, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	pruneHelpers(root, now.Add(-helperKept))
	left, _ := filepath.Glob(filepath.Join(root, "*"))
	if len(left) != 2 || filepath.Base(left[0]) != "helper-new" || filepath.Base(left[1]) != "helper-other-version" {
		t.Fatalf("left: %v", left)
	}
}

func TestHolds(t *testing.T) {
	for _, tc := range []struct {
		before, typed, now string
		appended, want     bool
	}{
		{"", "Où ça ?\nligne 2", "Où ça\u00a0?\n\nligne 2", false, true}, // as an editor renders it
		{"old", "new", "oldnew", false, false},                           // not replaced
		{"\n", "text", "\n\n", false, false},                             // swallowed
		{"abc", " def", "abc def", true, true}, {"abc", "def", "abc", true, false}, {"aa", "a", "aa", true, false},
		{"abc", "", "\n", false, true}, {"abc", "", "abc", false, false},
		{"", "🎉", "🎉", false, true}, {"", "...", "", false, false},
	} {
		if got := holds(tc.before, tc.typed, tc.now, tc.appended); got != tc.want {
			t.Errorf("%+v: got %t", tc, got)
		}
	}
}

func TestDevToolsOnlyToolsSayHowToGetThem(t *testing.T) {
	a := newApp(Process{PID: 1, Name: "Notes"}, &fake{snap: demo})
	if err := a.noDevTools("eval"); !strings.Contains(err.Error(), "native app") {
		t.Error(err)
	}
	a.web = true
	if err := a.noDevTools("eval"); !strings.Contains(err.Error(), "--remote-debugging-port") || !strings.Contains(err.Error(), "ask the user") {
		t.Error(err)
	}
}

func TestPickNeverGuessesTheApplication(t *testing.T) {
	all := []Process{
		{PID: 1, Name: "T3 Code (Beta)", BundleID: "com.t3.code.beta", Path: "/Applications/T3 Code (Beta).app", Regular: true},
		{PID: 2, Name: "Code", BundleID: "com.microsoft.VSCode", Path: "/Applications/Visual Studio Code.app", Regular: true},
		{PID: 3, Name: "Electron", Path: "/a/Electron.app", Regular: true}, {PID: 4, Name: "Electron", Path: "/b/Electron.app", Regular: true},
		{PID: 5, Name: "Code Helper", Path: "/x/Code Helper.app"},
	}
	for _, tc := range []struct {
		pid  int
		name string
		want int
		err  string
	}{
		{name: "t3 code", want: 1}, {name: "T3 Code (Beta)", want: 1}, {name: "com.t3.code.beta", want: 1},
		{name: "code", want: 2}, // the exact name wins over the partial ones
		{name: "visual studio code", want: 2}, {pid: 4, want: 4},
		{name: "electron", err: "pass pid"}, {name: "zed", err: "running: "}, {pid: 99, err: "not a running application"},
	} {
		p, err := pick(all, tc.pid, tc.name)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%+v: got %+v %v", tc, p, err)
			}
			continue
		}
		if err != nil || p.PID != tc.want {
			t.Errorf("%+v: got %+v %v", tc, p, err)
		}
	}
}
