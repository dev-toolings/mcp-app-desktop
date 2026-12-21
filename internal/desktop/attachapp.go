package desktop

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/dev-toolings/mcp-app-desktop/internal/ax"
	"github.com/dev-toolings/mcp-app-desktop/internal/driver"
	"github.com/dev-toolings/mcp-app-desktop/internal/engine"
)

// Attaching to an application by name or pid, however it was started. Its
// DevTools port is used when it has one. Otherwise nothing can open one in a
// running process: a packaged Electron app usually ignores SIGUSR1 too (the
// EnableNodeCliInspectArguments fuse), and a process that does not handle that
// signal dies of it, so it is never sent. The app is then driven through
// macOS Accessibility, as it is.

// FrameworkNative is an app driven through Accessibility that is not
// recognised as an Electron one.
const FrameworkNative = "native"

var remotePortArg = regexp.MustCompile(`(?:^|\s)--remote-debugging-port=(\d+)(?:\s|$)`)

// locateApp finds the application spec names. With a DevTools port it fills
// spec.Endpoint and returns nil: the attach goes on as with any endpoint.
func locateApp(ctx context.Context, spec *AttachSpec) (*ax.Process, error) {
	p, err := ax.FindProcess(ctx, spec.PID, spec.App)
	if err != nil {
		return nil, err
	}
	if m := remotePortArg.FindStringSubmatch(rootCommand(p.PID)); m != nil {
		port, _ := strconv.Atoi(m[1])
		if _, ok := probeCDP(ctx, loopbackEndpoint(port)); ok {
			spec.Endpoint, spec.Name = loopbackEndpoint(port), firstNonEmpty(spec.Name, p.Name)
			return nil, nil
		}
	}
	spec.Endpoint = "pid:" + strconv.Itoa(p.PID)
	return &p, nil
}

func attachAX(ctx context.Context, p ax.Process, spec AttachSpec) (*Session, error) {
	app, err := ax.Attach(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("%s (pid %d) has no DevTools port, and Accessibility failed: %w", p.Name, p.PID, err)
	}
	app.WaitReady(ctx, 8*time.Second)
	framework, note := FrameworkNative, "driven through macOS Accessibility, in the background: no eval, logs or navigation"
	if p.Electron() {
		framework = FrameworkElectron
		note = "started without a DevTools port, so driven through macOS Accessibility, in the background: no eval, logs, navigate or reload"
	}
	return &Session{
		Info: Info{Name: firstNonEmpty(spec.Name, p.Name), Framework: framework, Backend: driver.BackendAX, Mode: "attach", Endpoint: spec.Endpoint, PID: p.PID, Note: note},
		ax:   app, axCmd: rootCommand(p.PID), generation: 1, dialogs: &engine.DialogAutoPolicy{Accept: true},
	}, nil
}

// axApp returns the Accessibility connection while its application runs.
func (s *Session) axApp(ctx context.Context) (*ax.App, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil, fmt.Errorf("session %s is stopped", s.ID)
	}
	s.tickLocked(ctx)
	if s.ax != nil {
		return s.ax, nil
	}
	return nil, s.unavailableLocked()
}

// tickAXLocked ends the session with its application. Relaunched, the app has
// another pid, and perhaps a DevTools port: that is a new attach.
func (s *Session) tickAXLocked() {
	if s.ax == nil || rootCommand(s.PID) == s.axCmd {
		return
	}
	s.setStateLocked(StateExited)
	s.lastErr = "the application quit; if it was started again, attach again"
	s.detachLocked()
}
