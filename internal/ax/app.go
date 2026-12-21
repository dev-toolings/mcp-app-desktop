package ax

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dev-toolings/mcp-app-desktop/internal/driver"
	"github.com/dev-toolings/mcp-app-desktop/internal/engine"
)

// Process is a running application, as macOS lists it.
type Process struct {
	PID      int    `json:"pid"`
	Name     string `json:"name"`
	BundleID string `json:"bundle_id"`
	Path     string `json:"path"` // the .app, or the executable
	Regular  bool   `json:"regular"`
}

// Electron and Web tell what the app's frameworks say: Electron, or any
// Chromium (which builds the tree of its pages only when asked).
func (p Process) Electron() bool { return p.hasFramework("Electron Framework.framework") }

func (p Process) Web() bool {
	return p.hasFramework("Electron Framework.framework") || p.hasFramework("*Chromium Framework.framework") || p.hasFramework("*Chrome Framework.framework")
}

func (p Process) hasFramework(pattern string) bool {
	found, _ := filepath.Glob(filepath.Join(globEscape(p.Path), "Contents", "Frameworks", pattern))
	return len(found) > 0
}

// globEscape protects a path used as the literal part of a glob.
func globEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(s)
}

// FindProcess resolves an application by pid, or by name or bundle id.
func FindProcess(ctx context.Context, pid int, name string) (Process, error) {
	c, err := newClient(ctx)
	if err != nil {
		return Process{}, err
	}
	defer c.close()
	var all []Process
	if err := c.call(ctx, "apps", nil, &all); err != nil {
		return Process{}, fmt.Errorf("list the running applications: %w", err)
	}
	return pick(all, pid, name)
}

// pick prefers an exact name or bundle id over a partial one, and never
// chooses between several applications.
func pick(all []Process, pid int, name string) (Process, error) {
	if pid > 0 {
		for _, p := range all {
			if p.PID == pid {
				return p, nil
			}
		}
		return Process{}, fmt.Errorf("pid %d is not a running application (give the main process, not one of its helpers; the app argument finds it by name)", pid)
	}
	want := strings.ToLower(strings.TrimSpace(name))
	var exact, partial []Process
	for _, p := range all {
		n, id := strings.ToLower(p.Name), strings.ToLower(p.BundleID)
		switch {
		case n == want || id == want || strings.ToLower(strings.TrimSuffix(filepath.Base(p.Path), ".app")) == want:
			exact = append(exact, p)
		case p.Regular && (strings.Contains(n, want) || strings.Contains(id, want)):
			partial = append(partial, p)
		}
	}
	found := exact
	if len(found) == 0 {
		found = partial
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		var names []string
		for _, p := range all {
			if p.Regular {
				names = append(names, p.Name)
			}
		}
		sort.Strings(names)
		return Process{}, fmt.Errorf("no running application is called %q (running: %s)", name, strings.Join(names, ", "))
	}
	var list []string
	for _, p := range found {
		list = append(list, fmt.Sprintf("%s pid %d", p.Name, p.PID))
	}
	return Process{}, fmt.Errorf("%d running applications match %q: pass pid (%s)", len(found), name, strings.Join(list, ", "))
}

// App is a driver.App over the Accessibility API.
type App struct {
	Process
	c   caller
	web bool

	mu      sync.Mutex
	indices map[int]int // window number → index, stable while the session lives
	refs    map[int]string
	byRef   map[string]int
	tables  map[int]map[string]engine.RefSnapshot // window number → last snapshot's refs
	last    map[int]uint64                        // window number → signature last read
	urls    map[int]string
}

func newApp(p Process, c caller) *App {
	return &App{Process: p, c: c, web: p.Web(), indices: map[int]int{}, refs: map[int]string{}, byRef: map[string]int{},
		tables: map[int]map[string]engine.RefSnapshot{}, last: map[int]uint64{}, urls: map[int]string{}}
}

// Attach opens the application's windows to the caller. It changes nothing
// in the app but, for a web one, makes it build its accessibility tree.
func Attach(ctx context.Context, p Process) (*App, error) {
	c, err := newClient(ctx)
	if err != nil {
		return nil, err
	}
	a := newApp(p, c)
	if err := a.expose(ctx, true); err != nil {
		c.close()
		return nil, err
	}
	if _, err := a.Windows(ctx); err != nil {
		c.close()
		return nil, err
	}
	return a, nil
}

func (a *App) expose(ctx context.Context, on bool) error {
	if !a.web {
		return nil
	}
	return a.call(ctx, "expose", map[string]any{"on": on}, nil)
}

// Close detaches: the app stops maintaining the tree and goes on as before.
func (a *App) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = a.expose(ctx, false)
	a.c.close()
}

func (a *App) call(ctx context.Context, cmd string, args map[string]any, out any) error {
	full := map[string]any{"pid": a.PID}
	for k, v := range args {
		full[k] = v
	}
	return a.c.call(ctx, cmd, full, out)
}

func (a *App) Backend() string { return driver.BackendAX }

func (a *App) windows(ctx context.Context) ([]rawWindow, error) {
	var all, out []rawWindow
	if err := a.call(ctx, "windows", nil, &all); err != nil {
		return nil, fmt.Errorf("list windows: %w", err)
	}
	for _, w := range all {
		if w.WID != 0 {
			out = append(out, w)
		}
	}
	return out, nil
}

func (a *App) Windows(ctx context.Context) ([]driver.WindowInfo, error) {
	list, err := a.windows(ctx)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]driver.WindowInfo, 0, len(list))
	for _, w := range list {
		i, ok := a.indices[w.WID]
		if !ok {
			i = len(a.indices)
			a.indices[w.WID] = i
		}
		info := driver.WindowInfo{Index: i, Type: "page", Title: w.Title, URL: a.urls[w.WID]}
		if w.Minimized {
			info.Label = "minimised"
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	return out, nil
}

func (a *App) Window(ctx context.Context, index int) (driver.Window, error) {
	wins, err := a.Windows(ctx)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	open := make([]string, 0, len(wins))
	for _, w := range wins {
		if w.Index == index {
			for wid, i := range a.indices {
				if i == index {
					return &Window{app: a, wid: wid, index: index}, nil
				}
			}
		}
		open = append(open, strconv.Itoa(w.Index))
	}
	if len(open) == 0 {
		return nil, fmt.Errorf("window %d does not exist: %s shows no window here (closed, or on another Space)", index, a.Name)
	}
	return nil, fmt.Errorf("window %d does not exist (open: %s)", index, strings.Join(open, ", "))
}

// ref names an element for as long as the session lives: a snapshot taken
// later gives the same element the same ref.
func (a *App) ref(el int) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r, ok := a.refs[el]; ok {
		return r
	}
	r := "@" + strconv.Itoa(len(a.refs)+1)
	a.refs[el], a.byRef[r] = r, el
	return r
}

// webTreeWait bounds the wait for a page's tree: Chromium builds it after
// the first request, in about a second on a large page.
const webTreeWait = 6 * time.Second

// read takes the window's tree. A web app whose page is not in it yet is
// asked again: another assistive tool may have switched the tree off.
func (a *App) read(ctx context.Context, wid int) (*tree, error) {
	deadline := time.Now().Add(webTreeWait)
	asked := false
	for {
		var raw rawSnapshot
		if err := a.call(ctx, "snapshot", map[string]any{"wid": wid}, &raw); err != nil {
			return nil, err
		}
		t := newTree(&raw)
		doc := t.document()
		if !a.web || (doc != nil && len(doc.children) > 0) || time.Now().After(deadline) {
			a.mu.Lock()
			a.last[wid] = t.signature()
			if doc != nil {
				a.urls[wid] = doc.URL
			}
			a.mu.Unlock()
			return t, nil
		}
		if !asked {
			asked = true
			if err := a.expose(ctx, true); err != nil {
				return nil, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
}

// WaitReady gives the window at hand a bounded moment to show its content.
func (a *App) WaitReady(ctx context.Context, d time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	w, err := a.Window(ctx, 0)
	if err != nil {
		return
	}
	size := -1
	for ctx.Err() == nil {
		t, err := a.read(ctx, w.(*Window).wid)
		if err != nil || len(t.nodes) == size {
			return
		}
		size = len(t.nodes)
		time.Sleep(150 * time.Millisecond)
	}
}

// ErrNoDevTools explains what only the DevTools port gives, and how to get it.
func (a *App) noDevTools(what string) error {
	how := "start it again with --remote-debugging-port=9222"
	if a.Electron() && strings.HasSuffix(a.Path, ".app") {
		how = fmt.Sprintf("quit it, run: open -a %q --args --remote-debugging-port=9222", a.Path)
	} else if !a.web {
		return fmt.Errorf("%s is not available: %s is a native app driven through macOS Accessibility, it has no page and no JavaScript", what, a.Name)
	}
	return fmt.Errorf("%s needs the DevTools port, and %s was started without one (it is driven through macOS Accessibility). To get it, ask the user before restarting their app, then %s, and attach with endpoint 9222", what, a.Name, how)
}

var errStale = errors.New("this ref is gone: the element was removed or the page changed. Take a new snapshot")
