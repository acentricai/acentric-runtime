package antigravity

// The CLI's ACP server, `agy acp`, as one process: JSON-RPC 2.0, a message to a line, over its
// stdin and stdout. The provider asks it to start, load and prompt a conversation; it tells the
// provider what the conversation does, and asks it whether a tool may be called.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// rpcError is an error the CLI answered a request with.
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("%s (%d): %s", e.Message, e.Code, string(e.Data))
	}
	return fmt.Sprintf("%s (%d)", e.Message, e.Code)
}

const (
	codeAuthRequired   = -32000
	codeUnknownSession = -32002
	codeInvalidParams  = -32602
)

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// acpProcess is one `agy acp` process.
type acpProcess struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int64
	waiting map[int64]chan rpcMessage
	stderr  []string
	done    chan struct{}
	err     error

	// update is told each session/update notification's params.
	update func(params json.RawMessage)
	// permit says whether a tool the CLI asks about may be called.
	permit func(toolCall map[string]any) bool
}

// startACP starts the process and initializes it.
func startACP(ctx context.Context, cmd *exec.Cmd, update func(json.RawMessage), permit func(map[string]any) bool) (*acpProcess, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	p := &acpProcess{cmd: cmd, stdin: stdin, waiting: map[int64]chan rpcMessage{}, done: make(chan struct{}), update: update, permit: permit}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go p.readErr(stderr)
	go p.read(stdout)
	var init struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if err := p.call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		// No files or terminal of the client's: the agent has none of its own tools anyway.
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]any{"name": "acentric", "version": "1"},
	}, &init); err != nil {
		p.kill()
		return nil, err
	}
	return p, nil
}

func (p *acpProcess) readErr(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		p.mu.Lock()
		p.stderr = append(p.stderr, line)
		if len(p.stderr) > 20 {
			p.stderr = p.stderr[1:]
		}
		p.mu.Unlock()
	}
}

// said is the end of what the process wrote to stderr.
func (p *acpProcess) said() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.stderr, "\n")
}

func (p *acpProcess) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var m rpcMessage
			if json.Unmarshal(line, &m) == nil {
				p.handle(m)
			}
		}
		if err != nil {
			break
		}
	}
	werr := p.cmd.Wait()
	p.mu.Lock()
	if werr == nil {
		werr = errors.New("the Antigravity CLI ended")
	}
	p.err = werr
	waiting := p.waiting
	p.waiting = map[int64]chan rpcMessage{}
	p.mu.Unlock()
	for _, ch := range waiting {
		close(ch)
	}
	close(p.done)
}

func (p *acpProcess) handle(m rpcMessage) {
	switch {
	case m.Method != "" && len(m.ID) > 0:
		go p.answer(m)
	case m.Method != "":
		if m.Method == "session/update" && p.update != nil {
			p.update(m.Params)
		}
	case len(m.ID) > 0:
		var id int64
		if json.Unmarshal(m.ID, &id) != nil {
			return
		}
		p.mu.Lock()
		ch := p.waiting[id]
		delete(p.waiting, id)
		p.mu.Unlock()
		if ch != nil {
			ch <- m
			close(ch)
		}
	}
}

// answer answers a request of the CLI's: a tool's permission, or what it asks that the client
// does not do.
func (p *acpProcess) answer(m rpcMessage) {
	if m.Method != "session/request_permission" {
		_ = p.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "not supported by this client"}})
		return
	}
	var req struct {
		ToolCall map[string]any `json:"toolCall"`
		Options  []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(m.Params, &req)
	want := []string{"reject_once", "reject_always"}
	if p.permit != nil && p.permit(req.ToolCall) {
		want = []string{"allow_once", "allow_always"}
	}
	outcome := map[string]any{"outcome": "cancelled"}
	for _, kind := range want {
		for _, o := range req.Options {
			if o.Kind == kind {
				outcome = map[string]any{"outcome": "selected", "optionId": o.OptionID}
				goto found
			}
		}
	}
found:
	_ = p.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"outcome": outcome}})
}

func (p *acpProcess) write(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = p.stdin.Write(append(raw, '\n'))
	return err
}

// start sends a request, and returns where its answer comes.
func (p *acpProcess) start(method string, params any) (chan rpcMessage, error) {
	p.mu.Lock()
	if p.err != nil {
		err := p.err
		p.mu.Unlock()
		return nil, err
	}
	p.nextID++
	id := p.nextID
	ch := make(chan rpcMessage, 1)
	p.waiting[id] = ch
	p.mu.Unlock()
	if err := p.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		p.mu.Lock()
		delete(p.waiting, id)
		p.mu.Unlock()
		return nil, err
	}
	return ch, nil
}

// wait is the answer to a request, read into out.
func (p *acpProcess) wait(ctx context.Context, ch chan rpcMessage, out any) error {
	select {
	case m, ok := <-ch:
		if !ok {
			return p.ended()
		}
		if m.Error != nil {
			return m.Error
		}
		if out != nil && len(m.Result) > 0 {
			return json.Unmarshal(m.Result, out)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *acpProcess) call(ctx context.Context, method string, params, out any) error {
	ch, err := p.start(method, params)
	if err != nil {
		return err
	}
	return p.wait(ctx, ch, out)
}

func (p *acpProcess) notify(method string, params any) error {
	return p.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// ended is why the process is gone.
func (p *acpProcess) ended() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return &processEnded{err: p.err, said: strings.Join(p.stderr, "\n")}
	}
	return &processEnded{err: errors.New("the Antigravity CLI stopped answering")}
}

type processEnded struct {
	err  error
	said string
}

func (e *processEnded) Error() string {
	if e.said != "" {
		return e.err.Error() + ": " + lastLine(e.said)
	}
	return e.err.Error()
}

func (p *acpProcess) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// stop ends the process: its stdin is closed, and it is killed if it does not end.
func (p *acpProcess) stop() {
	_ = p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		p.kill()
	}
}

func (p *acpProcess) kill() {
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
