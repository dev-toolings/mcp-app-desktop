package ax

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"
)

// Error is a failure the helper reported. Codes: not_trusted, no_app,
// no_window, stale, covered, focus_lost, unsupported, cannot_complete,
// ax_error, bad_request, internal.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e.Code == "not_trusted" {
		return "macOS refuses the Accessibility API to this server: in System Settings › Privacy & Security › Accessibility, enable the application that runs it (the terminal, IDE or MCP host), then restart that application"
	}
	return e.Message
}

func codeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// caller sends one request to the helper; tests answer it with a fake.
type caller interface {
	call(ctx context.Context, cmd string, args map[string]any, out any) error
	close()
}

// client owns one helper process. Requests take turns. One that times out
// kills the helper, which may be stuck on a hung application; the next call
// starts another, and refs from before then answer stale.
type client struct {
	bin string

	mu     sync.Mutex
	cmd    *exec.Cmd
	in     io.WriteCloser
	lines  chan []byte
	seq    int64
	closed bool
}

func newClient(ctx context.Context) (*client, error) {
	bin, err := helperPath(ctx)
	if err != nil {
		return nil, err
	}
	return &client{bin: bin}, nil
}

func (c *client) startLocked() error {
	cmd := exec.Command(c.bin)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the Accessibility helper: %w", err)
	}
	lines := make(chan []byte, 4)
	go func() {
		defer func() { _ = cmd.Wait() }()
		defer close(lines)
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64<<10), 64<<20)
		for sc.Scan() {
			lines <- append([]byte(nil), sc.Bytes()...)
		}
		_ = cmd.Process.Kill()
	}()
	c.cmd, c.in, c.lines = cmd, in, lines
	return nil
}

func (c *client) stopLocked() {
	if c.cmd == nil {
		return
	}
	_ = c.in.Close()
	_ = c.cmd.Process.Kill()
	go func(lines chan []byte) { // lets the reader finish and reap the process
		for range lines {
		}
	}(c.lines)
	c.cmd = nil
}

// defaultTimeout is generous for typing and wheel steps, which take their time.
func defaultTimeout(cmd string) time.Duration {
	switch cmd {
	case "snapshot", "drag", "wheel":
		return 30 * time.Second
	case "type_text":
		return 2 * time.Minute
	}
	return 10 * time.Second
}

func (c *client) call(ctx context.Context, cmd string, args map[string]any, out any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("the session is closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, defaultTimeout(cmd))
	defer cancel()
	if c.cmd == nil {
		if err := c.startLocked(); err != nil {
			return err
		}
	}
	c.seq++
	req := map[string]any{"id": c.seq, "cmd": cmd}
	for k, v := range args {
		req[k] = v
	}
	line, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err := c.in.Write(append(line, '\n')); err != nil {
		c.stopLocked()
		return fmt.Errorf("the Accessibility helper stopped before %s: %w", cmd, err)
	}
	for {
		select {
		case raw, ok := <-c.lines:
			if !ok {
				c.stopLocked()
				return fmt.Errorf("the Accessibility helper stopped during %s", cmd)
			}
			var res struct {
				ID     int64           `json:"id"`
				OK     bool            `json:"ok"`
				Result json.RawMessage `json:"result"`
				Error  *Error          `json:"error"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				c.stopLocked()
				return fmt.Errorf("%s: unreadable answer from the Accessibility helper: %w", cmd, err)
			}
			if res.ID != c.seq {
				continue
			}
			if !res.OK {
				if res.Error == nil {
					return fmt.Errorf("%s failed", cmd)
				}
				return res.Error
			}
			if out == nil {
				return nil
			}
			return json.Unmarshal(res.Result, out)
		case <-ctx.Done():
			c.stopLocked()
			return fmt.Errorf("%s: the application did not answer in time: %w", cmd, ctx.Err())
		}
	}
}

func (c *client) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.stopLocked()
}
