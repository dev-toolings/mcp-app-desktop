package ax

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dev-toolings/mcp-app-desktop/internal/driver"
	"github.com/dev-toolings/mcp-app-desktop/internal/engine"
)

// Window is one window of an App. Coordinates given to it are points from
// the window's top-left corner, title bar included, as in its screenshot.
type Window struct {
	app   *App
	wid   int
	index int
}

func (w *Window) Index() int { return w.index }

func (w *Window) call(ctx context.Context, cmd string, args map[string]any, out any) error {
	full := map[string]any{"wid": w.wid}
	for k, v := range args {
		full[k] = v
	}
	return w.app.call(ctx, cmd, full, out)
}

func (w *Window) Info(ctx context.Context) (string, string, error) {
	list, err := w.app.windows(ctx)
	if err != nil {
		return "", "", err
	}
	for _, r := range list {
		if r.WID == w.wid {
			w.app.mu.Lock()
			defer w.app.mu.Unlock()
			return w.app.urls[w.wid], r.Title, nil
		}
	}
	return "", "", fmt.Errorf("window %d is closed", w.index)
}

// ---------------------------------------------------------------- snapshot

func (w *Window) Snapshot(ctx context.Context, level engine.ExtractLevel, selector string) (*engine.ExtractionResult, error) {
	if err := engine.ValidateExtractLevel(level); err != nil {
		return nil, err
	}
	t, err := w.app.read(ctx, w.wid)
	if err != nil {
		return nil, err
	}
	root := 0
	var warnings []string
	if selector != "" {
		tg, err := w.parse(selector)
		if err != nil {
			return nil, err
		}
		if found := t.find(tg); len(found) > 0 {
			root = found[0]
		} else {
			warnings = append(warnings, fmt.Sprintf("selector %q matched nothing: whole window", selector))
		}
	}
	if len(t.nodes) == 0 {
		return nil, fmt.Errorf("the window exposes no accessibility tree")
	}
	res := t.extract(level, root, w.app.ref)
	if t.truncated {
		warnings = append(warnings, "very large window: the end of the tree is missing")
	}
	if w.app.web && t.document() == nil {
		warnings = append(warnings, "the page did not expose its content (still loading?): only the window frame is shown")
	}
	res.Warnings = warnings
	w.app.mu.Lock()
	w.app.tables[w.wid] = engine.RefSnapshotsOf(res)
	w.app.mu.Unlock()
	return res, nil
}

func (w *Window) Refs() map[string]engine.RefSnapshot {
	w.app.mu.Lock()
	defer w.app.mu.Unlock()
	return w.app.tables[w.wid]
}

// An action shows its effect in several steps: the URL or the focus first,
// the new view a moment later. Mutation reads until the window holds still, so
// it neither reports « unchanged » nor returns a view on its way out.
const (
	mutationQuiet = 120 * time.Millisecond // without a change: the window is still
	mutationIdle  = 350 * time.Millisecond // nothing at all happened by then: nothing will
	mutationMax   = 1200 * time.Millisecond
)

func (w *Window) Mutation(ctx context.Context, prev map[string]engine.RefSnapshot) (engine.SnapshotDiff, *engine.ExtractionResult, error) {
	start := time.Now()
	signature := func() uint64 {
		w.app.mu.Lock()
		defer w.app.mu.Unlock()
		return w.app.last[w.wid]
	}
	last, since, moved := signature(), start, false
	for {
		res, err := w.Snapshot(ctx, engine.LevelSkeleton, "")
		if err != nil {
			return engine.SnapshotDiff{Unchanged: true}, nil, err
		}
		if now := signature(); now != last {
			last, since, moved = now, time.Now(), true
		}
		diff := engine.DiffRefs(prev, w.Refs())
		quiet := time.Since(since) >= mutationQuiet
		if elapsed := time.Since(start); (quiet && moved && (!diff.Unchanged || elapsed >= mutationIdle)) || (!moved && elapsed >= mutationIdle) || elapsed >= mutationMax || ctx.Err() != nil {
			return diff, res, nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(40 * time.Millisecond):
		}
	}
}

// ---------------------------------------------------------------- targets

func (w *Window) parse(text string) (*target, error) {
	s := strings.TrimSpace(text)
	if s == "" {
		return nil, fmt.Errorf("target is required (@ref from snapshot, #id, or getByRole/getByText/getByLabel)")
	}
	if r := engine.InternalRef(s); strings.HasPrefix(r, "@") {
		w.app.mu.Lock()
		el, ok := w.app.byRef[r]
		w.app.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("%s: no snapshot of this session gave that ref", r)
		}
		return &target{text: r, el: el}, nil
	}
	if err := engine.ChainedTargetError(s); err != nil {
		return nil, err
	}
	l, isLocator, err := engine.ParseLocator(s)
	if err != nil {
		return nil, err
	}
	if isLocator {
		return &target{text: s, loc: &l}, nil
	}
	if id, ok := strings.CutPrefix(s, "#"); ok && !strings.ContainsAny(id, " .>[:#,+~") {
		return &target{text: s, id: id}, nil
	}
	return nil, fmt.Errorf("%q: this app is driven through macOS Accessibility, which has no CSS selectors beyond #id. Use @ref from snapshot, getByRole, getByText or getByLabel", s)
}

// waiting is an error worth retrying until the timeout.
type waiting struct{ msg string }

func (e *waiting) Error() string { return e.msg }

func isWaiting(err error) bool {
	var e *waiting
	return errors.As(err, &e)
}

func poll(ctx context.Context, timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	interval := 60 * time.Millisecond
	for {
		err := fn()
		if err == nil || !isWaiting(err) {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w (waited %s)", err, timeout.Round(time.Millisecond))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (%v)", err, ctx.Err())
		case <-time.After(interval):
		}
		interval = min(interval*2, 400*time.Millisecond)
	}
}

func orDefault(d time.Duration) time.Duration {
	if d <= 0 {
		return 10 * time.Second
	}
	return d
}

// one returns the single visible element of a target.
func (t *tree) one(tg *target) (*node, error) {
	found := t.find(tg)
	if len(found) == 0 {
		if tg.el != 0 {
			return nil, fmt.Errorf("%s: %w", tg.text, errStale)
		}
		return nil, &waiting{tg.text + " matches nothing in the window"}
	}
	var visible []*node
	for _, i := range found {
		if n := &t.nodes[i]; n.visible() {
			visible = append(visible, n)
		}
	}
	switch len(visible) {
	case 0:
		return nil, &waiting{tg.text + " is hidden"}
	case 1:
		return visible[0], nil
	}
	return nil, fmt.Errorf("%s matches %d visible elements: make it unique (name, exact: true) or use a @ref from snapshot", tg.text, len(visible))
}

// resolve waits for the target to be there, visible and enabled.
func (w *Window) resolve(ctx context.Context, text string, timeout time.Duration) (*node, *tree, error) {
	tg, err := w.parse(text)
	if err != nil {
		return nil, nil, err
	}
	var n *node
	var t *tree
	err = poll(ctx, orDefault(timeout), func() error {
		var err error
		if t, err = w.app.read(ctx, w.wid); err != nil {
			return err
		}
		if n, err = t.one(tg); err != nil {
			return err
		}
		if n.Off {
			return &waiting{tg.text + " is disabled"}
		}
		return nil
	})
	return n, t, err
}

// ---------------------------------------------------------------- actions

var editable = map[string]bool{"textbox": true, "searchbox": true, "combobox": true, "spinbutton": true}

const pointerNote = " (with the real pointer, put back after)"

func (w *Window) press(ctx context.Context, n *node, action string, climb bool) (done, late bool, err error) {
	var res struct{ Done, Late bool }
	err = w.call(ctx, "press", map[string]any{"el": n.El, "action": action, "climb": climb}, &res)
	return res.Done, res.Late, err
}

func (w *Window) Click(ctx context.Context, text string, o driver.ClickOptions) (string, error) {
	n, _, err := w.resolve(ctx, text, o.Timeout)
	if err != nil {
		return "", err
	}
	plain := max(o.Count, 1) == 1 && len(o.Modifiers) == 0
	if plain && (o.Button == "" || o.Button == "left") {
		if editable[n.role] {
			if err := w.focus(ctx, n, text); err != nil {
				return "", err
			}
		}
		done, late, err := w.press(ctx, n, "AXPress", true)
		if err != nil {
			return "", fmt.Errorf("%s: %w", text, err)
		}
		if late {
			return " (the app is still handling it: a native menu or dialog may be open)", nil
		}
		if done || editable[n.role] {
			return "", nil
		}
	}
	if plain && o.Button == "right" {
		if done, _, err := w.press(ctx, n, "AXShowMenu", false); err != nil || done {
			return "", err
		}
	}
	p, err := w.spot(ctx, n, text)
	if err != nil {
		return "", err
	}
	args := map[string]any{"x": p[0], "y": p[1], "count": max(o.Count, 1), "button": o.Button, "mods": o.Modifiers}
	if err := w.pointer(ctx, "click", args); err != nil {
		return "", fmt.Errorf("%s: %w", text, err)
	}
	return pointerNote, nil
}

// spot scrolls the element into view and returns the middle of what shows of
// it, on screen.
func (w *Window) spot(ctx context.Context, n *node, text string) ([2]float64, error) {
	_ = w.call(ctx, "reveal", map[string]any{"el": n.El}, nil) // native elements may not scroll: the box tells
	time.Sleep(80 * time.Millisecond)
	t, err := w.app.read(ctx, w.wid)
	if err != nil {
		return [2]float64{}, err
	}
	i, ok := t.byElement(n.El)
	if !ok {
		return [2]float64{}, fmt.Errorf("%s: %w", text, errStale)
	}
	box, win := t.nodes[i].Box, t.origin()
	if box == nil {
		return [2]float64{}, fmt.Errorf("%s has no place on screen", text)
	}
	x0, y0 := math.Max(box.X, win.X), math.Max(box.Y, win.Y)
	x1, y1 := math.Min(box.X+box.W, win.X+win.W), math.Min(box.Y+box.H, win.Y+win.H)
	if x1 <= x0 || y1 <= y0 {
		return [2]float64{}, fmt.Errorf("%s is outside the visible part of the window: scroll to it first", text)
	}
	return [2]float64{(x0 + x1) / 2, (y0 + y1) / 2}, nil
}

func (w *Window) pointer(ctx context.Context, cmd string, args map[string]any) error {
	err := w.call(ctx, cmd, args, nil)
	if codeOf(err) == "covered" {
		return fmt.Errorf("%w. This action needs the real pointer: the window must be on top at that spot (a plain click, typing and keys work in the background)", err)
	}
	return err
}

// at turns window points into screen points.
func (w *Window) at(ctx context.Context, x, y float64) (float64, float64, error) {
	list, err := w.app.windows(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, r := range list {
		if r.WID == w.wid && r.Frame != nil {
			return r.Frame.X + x, r.Frame.Y + y, nil
		}
	}
	return 0, 0, fmt.Errorf("window %d is closed", w.index)
}

func (w *Window) ClickAt(ctx context.Context, x, y float64, count int) error {
	sx, sy, err := w.at(ctx, x, y)
	if err != nil {
		return err
	}
	return w.pointer(ctx, "click", map[string]any{"x": sx, "y": sy, "count": max(count, 1)})
}

func (w *Window) focus(ctx context.Context, n *node, text string) error {
	var res struct{ Focused bool }
	if err := w.call(ctx, "focus", map[string]any{"el": n.El}, &res); err != nil {
		return fmt.Errorf("%s: %w", text, err)
	}
	if !res.Focused {
		return fmt.Errorf("%s did not take the focus: nothing was typed", text)
	}
	return nil
}

type fieldState struct {
	El       int
	Value    string
	Selected int
}

// asField adds to args what recognises a field once the app replaced it.
func (n *node) asField(args map[string]any) map[string]any {
	out := map[string]any{"el": n.El, "role": n.Role, "label": firstNonEmpty(n.Title, n.Desc, n.Placeholder)}
	for k, v := range args {
		out[k] = v
	}
	return out
}

func (w *Window) field(ctx context.Context, n *node) (fieldState, error) {
	var f fieldState
	err := w.call(ctx, "read_value", n.asField(nil), &f)
	if err == nil && f.El != 0 {
		n.El = f.El // the app replaced the field: go on with the new one
	}
	return f, err
}

// selectAll selects the whole text of a field that holds before, or puts the
// caret at its end. Setting the range is silent but, in a rich text editor,
// lands at the end when the text spans several paragraphs; the keyboard way
// works there, while cmd+A does not reach an app in the background.
func (w *Window) selectAll(ctx context.Context, n *node, before string, all bool) error {
	multiline := strings.Contains(strings.Trim(before, "\n"), "\n")
	want := len([]rune(strings.ReplaceAll(before, "\n", "")))
	selected := func() error {
		return poll(ctx, 250*time.Millisecond, func() error {
			f, err := w.field(ctx, n)
			if err == nil && all && f.Selected < want {
				return &waiting{"its text could not be selected, nothing was typed"}
			}
			return err
		})
	}
	if !multiline {
		err := w.call(ctx, "caret", map[string]any{"el": n.El, "all": all}, nil)
		if err != nil && codeOf(err) != "unsupported" {
			return err
		}
		if err == nil && selected() == nil {
			return nil
		}
	}
	if err := w.key(ctx, []string{"Meta"}, "ArrowDown"); err != nil || !all {
		return err
	}
	if err := w.key(ctx, []string{"Shift", "Meta"}, "ArrowUp"); err != nil {
		return err
	}
	return selected()
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// letters is what survives an editor's own rendering of a text (paragraphs,
// non-breaking spaces, typographic quotes).
func letters(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return r
		}
		return -1
	}, s)
}

// holds tells whether a field reads as it should after typing.
func holds(before, typed, now string, appended bool) bool {
	want := letters(typed)
	switch {
	case typed == "":
		return appended || strings.TrimSpace(now) == ""
	case want == "": // punctuation or emoji only
		return strings.Contains(normal(now), normal(typed))
	case appended:
		return strings.HasPrefix(letters(now), letters(before)) && strings.Contains(letters(now)[len(letters(before)):], want)
	}
	return letters(now) == want
}

func (w *Window) key(ctx context.Context, mods []string, key string) error {
	args := map[string]any{"mods": mods}
	if code, ok := keyCodes[key]; ok {
		args["code"] = code
	} else {
		args["char"] = key
	}
	return w.call(ctx, "key", args, nil)
}

// Type replaces (or appends to) a field's text with real keystrokes, which
// rich text editors and frameworks handle like the user's own.
func (w *Window) Type(ctx context.Context, text, content string, o driver.TypeOptions) error {
	var n *node
	if text == "" {
		t, err := w.app.read(ctx, w.wid)
		if err != nil {
			return err
		}
		for i := range t.nodes {
			if t.nodes[i].Focused && editable[t.nodes[i].role] {
				n = &t.nodes[i]
			}
		}
		if n == nil {
			return fmt.Errorf("no text field has the focus in this window: give a target")
		}
		text = "the focused field"
		o.Append = true
	} else {
		var err error
		if n, _, err = w.resolve(ctx, text, o.Timeout); err != nil {
			return err
		}
		if !editable[n.role] {
			return fmt.Errorf("%s is a %s, not a text field", text, n.role)
		}
		if err := w.focus(ctx, n, text); err != nil {
			return err
		}
	}
	f, err := w.field(ctx, n)
	if err != nil {
		return fmt.Errorf("%s: %w", text, err)
	}
	before := f.Value
	if before != "" {
		if err := w.selectAll(ctx, n, before, !o.Append); err != nil {
			return fmt.Errorf("%s: %w", text, err)
		}
	}
	switch {
	case content != "":
		if err := w.call(ctx, "type_text", n.asField(map[string]any{"text": content}), nil); err != nil {
			return fmt.Errorf("%s: %w", text, err)
		}
	case !o.Append && before != "":
		if err := w.key(ctx, nil, "Backspace"); err != nil {
			return err
		}
	}
	// The keys were sent, which does not say what the field made of them. A
	// background app may report its text late, hence the wait; a masked field
	// never does.
	if n.Subrole != "AXSecureTextField" {
		var now string
		err := poll(ctx, 3*time.Second, func() error {
			f, err := w.field(ctx, n)
			if err != nil && codeOf(err) != "stale" {
				return err
			}
			if now = f.Value; err == nil && holds(before, content, now, o.Append) {
				return nil
			}
			return &waiting{"not yet"}
		})
		if isWaiting(err) {
			undone := ""
			if o.Submit {
				undone = " Enter was not pressed."
			}
			return fmt.Errorf("%s does not hold the text typed, it reads %q: the app ignored or transformed it.%s Check it with snapshot or screenshot", text, clip(now, 200), undone)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", text, err)
		}
	}
	if !o.Submit {
		return nil
	}
	time.Sleep(60 * time.Millisecond) // the framework renders the text before Enter reads it
	return w.key(ctx, nil, "Enter")
}

func (w *Window) Select(ctx context.Context, text string, values []string, timeout time.Duration) error {
	if len(values) != 1 {
		return fmt.Errorf("one value at a time: a multiple selection is not available through Accessibility")
	}
	want := values[0]
	n, t, err := w.resolve(ctx, text, timeout)
	if err != nil {
		return err
	}
	i, _ := t.byElement(n.El)
	native := n.Role == "AXPopUpButton" && len(t.nodes[i].children) > 0 && t.nodes[t.nodes[i].children[0]].Role == "AXMenuItem"
	if native && w.app.web {
		// A <select>: opening it would hand the app to a modal native menu, so
		// its option is picked by typing its label, as with a keyboard.
		if err := w.focus(ctx, n, text); err != nil {
			return err
		}
		if err := w.call(ctx, "type_text", map[string]any{"text": want}, nil); err != nil {
			return fmt.Errorf("%s: %w", text, err)
		}
		return poll(ctx, 1500*time.Millisecond, func() error {
			f, err := w.field(ctx, n)
			if err != nil {
				return err
			}
			if normal(f.Value) != normal(want) {
				return &waiting{fmt.Sprintf("%s shows %q after typing %q: give the option's exact label", text, f.Value, want)}
			}
			return nil
		})
	}
	if _, err := w.Click(ctx, text, driver.ClickOptions{Timeout: timeout}); err != nil {
		return err
	}
	var option *node
	err = poll(ctx, min(orDefault(timeout), 5*time.Second), func() error {
		t, err := w.app.read(ctx, w.wid)
		if err != nil {
			return err
		}
		var names []string
		for i := range t.nodes {
			if o := &t.nodes[i]; (o.role == "option" || o.role == "menuitem") && o.visible() {
				if normal(o.name) == normal(want) {
					option = o
					return nil
				}
				names = append(names, o.name)
			}
		}
		return &waiting{fmt.Sprintf("%s offers no option %q (shown: %s)", text, want, strings.Join(names, ", "))}
	})
	if err != nil {
		return err
	}
	done, _, err := w.press(ctx, option, "AXPress", true)
	if err == nil && !done {
		err = fmt.Errorf("the option %q cannot be pressed", want)
	}
	return err
}

// keyCodes are macOS virtual keycodes of the keys that no character names.
var keyCodes = map[string]int{
	"Enter": 36, "Tab": 48, "Escape": 53, "Backspace": 51, "Delete": 117, " ": 49, "Insert": 114,
	"ArrowLeft": 123, "ArrowRight": 124, "ArrowDown": 125, "ArrowUp": 126,
	"Home": 115, "End": 119, "PageUp": 116, "PageDown": 121,
	"F1": 122, "F2": 120, "F3": 99, "F4": 118, "F5": 96, "F6": 97, "F7": 98, "F8": 100, "F9": 101, "F10": 109, "F11": 103, "F12": 111,
}

func (w *Window) Press(ctx context.Context, text, combo string, timeout time.Duration) error {
	c, err := driver.ParseCombo(combo)
	if err != nil {
		return err
	}
	if text != "" {
		n, _, err := w.resolve(ctx, text, timeout)
		if err != nil {
			return err
		}
		if err := w.focus(ctx, n, text); err != nil {
			return err
		}
	}
	return w.key(ctx, c.Mods, c.Key)
}

func (w *Window) Hover(ctx context.Context, text string, timeout time.Duration) error {
	n, _, err := w.resolve(ctx, text, timeout)
	if err != nil {
		return err
	}
	p, err := w.spot(ctx, n, text)
	if err != nil {
		return err
	}
	return w.pointer(ctx, "hover", map[string]any{"x": p[0], "y": p[1]})
}

func (w *Window) Drag(ctx context.Context, from, to string, steps int, timeout time.Duration) error {
	a, _, err := w.resolve(ctx, from, timeout)
	if err != nil {
		return fmt.Errorf("from: %w", err)
	}
	b, _, err := w.resolve(ctx, to, timeout)
	if err != nil {
		return fmt.Errorf("to: %w", err)
	}
	pb, err := w.spot(ctx, b, to)
	if err != nil {
		return err
	}
	pa, err := w.spot(ctx, a, from)
	if err != nil {
		return err
	}
	return w.pointer(ctx, "drag", map[string]any{"x": pa[0], "y": pa[1], "tx": pb[0], "ty": pb[1], "steps": steps})
}

func (w *Window) ScrollIntoView(ctx context.Context, text string, timeout time.Duration) error {
	n, _, err := w.resolve(ctx, text, timeout)
	if err != nil {
		return err
	}
	if err := w.call(ctx, "reveal", map[string]any{"el": n.El}, nil); err != nil {
		return fmt.Errorf("%s: %w", text, err)
	}
	return nil
}

// ScrollBy turns the wheel in the middle of the window. The position it
// returns only serves to see whether something still moves.
func (w *Window) ScrollBy(ctx context.Context, dx, dy int) (float64, error) {
	vw, vh, err := w.Viewport(ctx)
	if err != nil {
		return 0, err
	}
	x, y, err := w.at(ctx, vw/2, vh/2)
	if err != nil {
		return 0, err
	}
	if err := w.pointer(ctx, "wheel", map[string]any{"x": x, "y": y, "dx": dx, "dy": dy}); err != nil {
		return 0, err
	}
	t, err := w.app.read(ctx, w.wid)
	if err != nil {
		return 0, err
	}
	var pos float64
	for i := range t.nodes {
		if b := t.nodes[i].Box; b != nil {
			pos -= b.Y - t.origin().Y
		}
	}
	return pos, nil
}

func (w *Window) Viewport(ctx context.Context) (float64, float64, error) {
	list, err := w.app.windows(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, r := range list {
		if r.WID == w.wid && r.Frame != nil {
			return r.Frame.W, r.Frame.H, nil
		}
	}
	return 0, 0, fmt.Errorf("window %d is closed", w.index)
}

func (w *Window) Wheel(ctx context.Context, text string, x, y, dy float64, steps int, interval, timeout time.Duration) error {
	if text != "" {
		n, _, err := w.resolve(ctx, text, timeout)
		if err != nil {
			return err
		}
		p, err := w.spot(ctx, n, text)
		if err != nil {
			return err
		}
		x, y = p[0], p[1]
	} else {
		var err error
		if x, y, err = w.at(ctx, x, y); err != nil {
			return err
		}
	}
	return w.pointer(ctx, "wheel", map[string]any{"x": x, "y": y, "dy": dy, "steps": steps, "interval_ms": interval.Milliseconds()})
}

func (w *Window) Upload(context.Context, string, []string, time.Duration) error {
	return w.app.noDevTools("upload")
}

// ---------------------------------------------------------------- waits

func (w *Window) Find(ctx context.Context, text string, state engine.ElementState, timeout time.Duration) error {
	tg, err := w.parse(text)
	if err != nil {
		return err
	}
	var box *rect
	return poll(ctx, timeout, func() error {
		t, err := w.app.read(ctx, w.wid)
		if err != nil {
			return err
		}
		found := t.find(tg)
		switch state {
		case engine.StateAttached:
			if len(found) == 0 {
				return &waiting{text + " matches nothing in the window"}
			}
			return nil
		case engine.StateHidden:
			for _, i := range found {
				if t.nodes[i].visible() {
					return &waiting{text + " is still visible"}
				}
			}
			return nil
		}
		n, err := t.one(tg)
		if err != nil {
			return err
		}
		if state == engine.StateEnabled && n.Off {
			return &waiting{text + " is disabled"}
		}
		if state == engine.StateStable && (box == nil || *box != *n.Box) {
			box = n.Box
			return &waiting{text + " is still moving"}
		}
		return nil
	})
}

// Settle waits at most d for the window to differ from what was last read.
func (w *Window) Settle(ctx context.Context, d time.Duration) {
	w.app.mu.Lock()
	before := w.app.last[w.wid]
	w.app.mu.Unlock()
	_ = poll(ctx, d, func() error {
		if t, err := w.app.read(ctx, w.wid); err == nil && t.signature() == before {
			return &waiting{"unchanged"}
		}
		return nil
	})
}

func (w *Window) WaitLoad(ctx context.Context, state string) error {
	switch state {
	case "none":
		return nil
	case "", "load", "domcontentloaded":
		return poll(ctx, 30*time.Second, func() error {
			t, err := w.app.read(ctx, w.wid)
			if err != nil {
				return err
			}
			if w.app.web && t.document() == nil {
				return &waiting{"the page is not loaded"}
			}
			return nil
		})
	case "stable", "idle", "networkidle":
		// Best effort, as elsewhere: a window that never stops changing (a
		// spinner, a clock) is not waited on forever.
		var last uint64
		_ = poll(ctx, 5*time.Second, func() error {
			t, err := w.app.read(ctx, w.wid)
			if err != nil {
				return err
			}
			if s := t.signature(); s != last {
				last = s
				time.Sleep(250 * time.Millisecond)
				return &waiting{"still changing"}
			}
			return nil
		})
		return ctx.Err()
	}
	return fmt.Errorf("unknown load state %q: use load, domcontentloaded, stable or idle", state)
}

func (w *Window) Wait(ctx context.Context, spec engine.WaitSpec) error {
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if spec.Load != "" {
		if err := w.WaitLoad(ctx, spec.Load); err != nil {
			return fmt.Errorf("wait load %q: %w", spec.Load, err)
		}
	}
	text := firstNonEmpty(strings.TrimSpace(spec.Ref), strings.TrimSpace(spec.Selector))
	if spec.URL != "" {
		err := poll(ctx, timeout, func() error {
			t, err := w.app.read(ctx, w.wid)
			if err != nil {
				return err
			}
			if d := t.document(); d == nil || !strings.Contains(d.URL, spec.URL) {
				return &waiting{fmt.Sprintf("the URL does not contain %q", spec.URL)}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if spec.Text != "" {
		gone := text == "" && strings.EqualFold(strings.TrimSpace(spec.State), string(engine.StateHidden))
		err := poll(ctx, timeout, func() error {
			t, err := w.app.read(ctx, w.wid)
			if err != nil {
				return err
			}
			if t.contains(spec.Text) == gone {
				return &waiting{fmt.Sprintf("text %q is %s", spec.Text, map[bool]string{true: "still shown", false: "not shown"}[gone])}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if text != "" {
		state := engine.StateVisible
		if spec.State != "" {
			var err error
			if state, err = engine.ParseElementState(spec.State); err != nil {
				return err
			}
		}
		if err := w.Find(ctx, text, state, timeout); err != nil {
			return err
		}
	}
	if spec.MS > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(spec.MS) * time.Millisecond):
		}
	}
	return nil
}

// ---------------------------------------------------------------- screenshot

// capture photographs this window alone, even behind others.
func (w *Window) capture(ctx context.Context) (image.Image, error) {
	var ok struct {
		Screen bool `json:"screen_recording"`
	}
	if err := w.app.call(ctx, "trusted", nil, &ok); err != nil {
		return nil, err
	}
	if !ok.Screen {
		return nil, fmt.Errorf("macOS refuses the capture: in System Settings › Privacy & Security › Screen & System Audio Recording, enable the application that runs this server (the terminal, IDE or MCP host), then restart it")
	}
	dir, err := os.MkdirTemp("", "mcp-ax-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "window.png")
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// -x no sound, -o no shadow, -l this window.
	if msg, err := exec.CommandContext(cctx, "/usr/sbin/screencapture", "-x", "-o", "-l", strconv.Itoa(w.wid), file).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("screencapture: %w %s", err, bytes.TrimSpace(msg))
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("the window could not be captured (closed or minimised)")
	}
	return png.Decode(bytes.NewReader(data))
}

func (w *Window) Screenshot(ctx context.Context, o driver.ShotOptions) (driver.Shot, error) {
	if o.FullPage {
		return driver.Shot{}, w.app.noDevTools("full_page")
	}
	var box *rect
	var win rect
	if o.Target != "" {
		n, t, err := w.resolve(ctx, o.Target, 5*time.Second)
		if err != nil {
			return driver.Shot{}, err
		}
		box, win = n.Box, t.origin()
	}
	img, err := w.capture(ctx)
	if err != nil {
		return driver.Shot{}, err
	}
	var crop *image.Rectangle
	if box != nil && win.W > 0 {
		s := float64(img.Bounds().Dx()) / win.W
		r := image.Rect(int(math.Floor((box.X-win.X)*s)), int(math.Floor((box.Y-win.Y)*s)), int(math.Ceil((box.X-win.X+box.W)*s)), int(math.Ceil((box.Y-win.Y+box.H)*s))).Intersect(img.Bounds())
		if r.Empty() {
			return driver.Shot{}, fmt.Errorf("%s is outside the visible part of the window: scroll to it first", o.Target)
		}
		crop = &r
	}
	return driver.EncodeShot(img, crop, o)
}

// ---------------------------------------------------------------- DevTools only

func (w *Window) Eval(context.Context, string, string, time.Duration) (string, error) {
	return "", w.app.noDevTools("JavaScript")
}

func (w *Window) Navigate(context.Context, string, string) error {
	return w.app.noDevTools("navigate")
}

func (w *Window) History(context.Context, int, string) error { return w.app.noDevTools("history") }

func (w *Window) Reload(context.Context, bool) error { return w.app.noDevTools("reload") }
