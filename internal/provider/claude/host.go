package claude

// The Node process that runs the Claude Agent SDK's sessions (host.mjs), as the server speaks to
// it: lines of JSON each way. One runs for the provider, started when a session is first opened
// and again after it ended.

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed host.mjs
var hostScript []byte

// hostStartWait is how long the host is given to load the SDK.
const hostStartWait = 30 * time.Second

// hostEvent is one line the host writes.
type hostEvent struct {
	Ev      string          `json:"ev"`
	Handle  *int64          `json:"handle"`
	Event   json.RawMessage `json:"event,omitempty"`
	ID      int64           `json:"id,omitempty"`
	Op      string          `json:"op,omitempty"`
	Key     *sessionKey     `json:"key,omitempty"`
	Entries json.RawMessage `json:"entries,omitempty"`
	Text    string          `json:"text,omitempty"`
	Error   *string         `json:"error,omitempty"`
	Message string          `json:"message,omitempty"`
}

// sessionKey is where a session's transcript is kept, as the SDK names it.
type sessionKey struct {
	ProjectKey string  `json:"projectKey"`
	SessionID  string  `json:"sessionId"`
	Subpath    *string `json:"subpath,omitempty"`
}

// hostSink is told what the host says of its sessions.
type hostSink interface {
	// event is one of a session's events, or its end (ev "end"), or what it wrote to its error
	// output (ev "stderr"), or a request of its session store's (ev "store").
	hostEvent(h *host, ev hostEvent)
	// hostEnded is the host's process ending: each session it had is gone.
	hostEnded(h *host, err error)
}

type host struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	sink  hostSink

	writeMu sync.Mutex
	done    chan struct{}
	err     error
}

// startHost starts the host's process, and answers once it loaded the SDK.
func startHost(nodeBinary, sdkDir, scriptDir string, sink hostSink) (*host, error) {
	if err := os.MkdirAll(scriptDir, 0o700); err != nil {
		return nil, err
	}
	script := filepath.Join(scriptDir, "host.mjs")
	if existing, err := os.ReadFile(script); err != nil || string(existing) != string(hostScript) {
		tmp := script + ".tmp"
		if err := os.WriteFile(tmp, hostScript, 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, script); err != nil {
			return nil, err
		}
	}
	cmd := exec.Command(nodeBinary, script, sdkDir)
	cmd.Dir = scriptDir
	cmd.Env = os.Environ()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr strings.Builder
	cmd.Stderr = &limitedWriter{b: &stderr, n: 8000}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("node could not be run: %w", err)
	}
	h := &host{cmd: cmd, stdin: stdin, sink: sink, done: make(chan struct{})}
	ready := make(chan error, 1)
	go h.read(bufio.NewReaderSize(stdout, 1<<16), ready, &stderr)
	select {
	case err := <-ready:
		if err != nil {
			h.kill()
			return nil, err
		}
		return h, nil
	case <-time.After(hostStartWait):
		h.kill()
		return nil, errors.New("the Claude Agent SDK did not load")
	}
}

func (h *host) read(r *bufio.Reader, ready chan<- error, stderr *strings.Builder) {
	started, loaded := false, false
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			var ev hostEvent
			if json.Unmarshal(line, &ev) == nil {
				switch {
				case ev.Ev == "ready" && !started:
					started, loaded = true, true
					ready <- nil
				case ev.Ev == "fatal" && !started:
					started = true
					ready <- errors.New(ev.Message)
				case loaded:
					h.sink.hostEvent(h, ev)
				}
			}
		}
		if err != nil {
			break
		}
	}
	waitErr := h.cmd.Wait()
	if waitErr != nil {
		if said := strings.TrimSpace(stderr.String()); said != "" {
			waitErr = fmt.Errorf("%v: %s", waitErr, lastChars(said, 2000))
		}
	}
	if !started {
		if waitErr == nil {
			waitErr = errors.New("the Claude Agent SDK's process ended before it loaded")
		}
		ready <- waitErr
	}
	h.err = waitErr
	close(h.done)
	if loaded {
		h.sink.hostEnded(h, waitErr)
	}
}

// send writes one command.
func (h *host) send(command any) error {
	line, err := json.Marshal(command)
	if err != nil {
		return err
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	select {
	case <-h.done:
		return errors.New("Claude Code stopped")
	default:
	}
	_, err = h.stdin.Write(append(line, '\n'))
	return err
}

func (h *host) alive() bool {
	select {
	case <-h.done:
		return false
	default:
		return true
	}
}

// stop ends the host's input, which stops each of its sessions, and kills it if it has not
// ended after a while.
func (h *host) stop(ctx context.Context) {
	h.writeMu.Lock()
	_ = h.stdin.Close()
	h.writeMu.Unlock()
	select {
	case <-h.done:
	case <-ctx.Done():
		h.kill()
	case <-time.After(3 * time.Second):
		h.kill()
	}
}

func (h *host) kill() {
	if h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
	}
}

type limitedWriter struct {
	mu sync.Mutex
	b  *strings.Builder
	n  int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.b.Len() < w.n {
		rest := w.n - w.b.Len()
		if len(p) < rest {
			rest = len(p)
		}
		w.b.Write(p[:rest])
	}
	return len(p), nil
}
