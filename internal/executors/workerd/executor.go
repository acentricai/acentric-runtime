// Package workerd supervises a Cloudflare workerd process and executes Bundle Protocol v1
// operations inside isolated V8 workers over a multiplexed WebSocket.
package workerd

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

//go:embed sandbox/host.js sandbox/shim.js
var sandboxFS embed.FS

const (
	wsChunkSize            = 256 * 1024
	maxWorkerdMessageBytes = 32 << 20
	maxNeedCodeRetries     = 2
	defaultCompatDate      = "2026-01-01"
)

// Options configures the workerd Executor supervisor.
type Options struct {
	Binary            string        // Path to workerd binary (defaults to "workerd" on PATH)
	Network           NetworkPolicy // Outbound network policy for agent isolates
	CompatibilityDate string
	LoadConcurrency   int
	StartTimeout      time.Duration
	// Processes is how many workerd processes agents' code runs in, each with all of its
	// isolates on one thread: 2 by default ([SRV-038]).
	Processes int
	// Log is told each line workerd writes. Without it, they are kept only to say why a
	// process did not start.
	Log func(line string)
}

// lines tells log of each line written to it.
type lines struct {
	mu   sync.Mutex
	log  func(string)
	part []byte
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.part = append(l.part, p...)
	for {
		i := bytes.IndexByte(l.part, '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimRight(string(l.part[:i]), "\r"); strings.TrimSpace(line) != "" {
			l.log(line)
		}
		l.part = l.part[i+1:]
	}
	// Reuse the backing slice when completely drained.
	if len(l.part) == 0 {
		l.part = l.part[:0]
	} else if len(l.part) > 16*1024 {
		// A line longer than this is told in parts.
		l.log(string(l.part))
		l.part = l.part[:0]
	}
	return len(p), nil
}

// Executor implements executors.Executor backed by supervised workerd processes. Each key goes to
// one of a fixed number of slots, the one with the fewest keys when it is first seen, and stays
// there. A slot's process that died is started again when it is next needed.
type Executor struct {
	opts Options

	mu     sync.Mutex
	slots  []*slot
	keys   map[string]int
	counts []int
	closed atomic.Bool
}

// slot is one of the processes: started again, under its own lock, when it died.
type slot struct {
	mu   sync.Mutex
	proc *process
}

func (s *slot) live() *process {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc != nil && !s.proc.isDead() {
		return s.proc
	}
	return nil
}

var _ executors.Executor = (*Executor)(nil)

// New constructs a workerd Executor (processes start lazily or via Start).
func New(opts Options) (*Executor, error) {
	if opts.Binary == "" {
		opts.Binary = "workerd"
	}
	if opts.CompatibilityDate == "" {
		opts.CompatibilityDate = defaultCompatDate
	}
	if opts.LoadConcurrency <= 0 {
		opts.LoadConcurrency = 2
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = 15 * time.Second
	}
	if opts.Processes <= 0 {
		opts.Processes = 2
	}
	slots := make([]*slot, opts.Processes)
	for i := range slots {
		slots[i] = &slot{}
	}
	return &Executor{
		opts:   opts,
		slots:  slots,
		keys:   map[string]int{},
		counts: make([]int, opts.Processes),
	}, nil
}

// Start starts every process, and fails when workerd does not start on this machine.
func (e *Executor) Start(ctx context.Context) error {
	for slot := range e.opts.Processes {
		if _, err := e.ensureProcess(ctx, slot); err != nil {
			return err
		}
	}
	return nil
}

// Live is how many of the processes run now.
func (e *Executor) Live() int {
	live := 0
	for _, s := range e.slots {
		if s.live() != nil {
			live++
		}
	}
	return live
}

// slotOf is the slot key goes to.
func (e *Executor) slotOf(key string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if slot, ok := e.keys[key]; ok {
		return slot
	}
	best := 0
	for slot, n := range e.counts {
		if n < e.counts[best] {
			best = slot
		}
	}
	e.keys[key] = best
	e.counts[best]++
	return best
}

// Inspect loads the bundle in workerd and extracts its validated AgentDefinition.
func (e *Executor) Inspect(ctx context.Context, key, code string) (protocol.AgentDefinition, error) {
	proc, err := e.ensureProcess(ctx, e.slotOf(key))
	if err != nil {
		return protocol.AgentDefinition{}, err
	}
	raw, err := proc.inspect(ctx, key, code)
	if err != nil {
		return protocol.AgentDefinition{}, err
	}
	var res struct {
		Protocol   int                       `json:"protocol"`
		Definition *protocol.AgentDefinition `json:"definition"`
		Error      string                    `json:"error"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return protocol.AgentDefinition{}, fmt.Errorf("decode inspect result: %w", err)
	}
	if res.Error != "" {
		return protocol.AgentDefinition{}, fmt.Errorf("%w: %s", kit.ErrInvalidRequest, res.Error)
	}
	if res.Protocol != protocol.BundleProtocolVersion {
		return protocol.AgentDefinition{}, fmt.Errorf("%w: unsupported bundle protocol %d (expected %d)", kit.ErrInvalidRequest, res.Protocol, protocol.BundleProtocolVersion)
	}
	if res.Definition == nil {
		return protocol.AgentDefinition{}, fmt.Errorf("%w: bundle describe() returned no definition", kit.ErrInvalidRequest)
	}
	return *res.Definition, nil
}

// Call invokes one tagged BundleOp inside workerd with GuardedHost and real AbortSignal cancellation.
func (e *Executor) Call(ctx context.Context, params executors.BundleCallParams) (protocol.CallOutcome, error) {
	proc, err := e.ensureProcess(ctx, e.slotOf(params.Key))
	if err != nil {
		return protocol.CallOutcome{}, err
	}
	guarded := executors.NewGuardedHost(params.Host, params.AllowedSecrets, params.Context.Machine != nil)
	raw, err := proc.call(ctx, params.Key, params.Code, params.Op, params.Context, guarded)
	if err != nil {
		return protocol.CallOutcome{}, err
	}
	var outcome protocol.CallOutcome
	if err := json.Unmarshal(raw, &outcome); err != nil {
		return protocol.CallOutcome{}, fmt.Errorf("decode call outcome: %w", err)
	}
	return outcome, nil
}

// Ping checks every process's isolates and returns their loaded/loading/queued counts, summed.
func (e *Executor) Ping(ctx context.Context) (executors.ExecutorTelemetry, error) {
	var sum executors.ExecutorTelemetry
	for slot := range e.opts.Processes {
		proc, err := e.ensureProcess(ctx, slot)
		if err != nil {
			return executors.ExecutorTelemetry{}, err
		}
		tel, err := proc.ping(ctx)
		if err != nil {
			return executors.ExecutorTelemetry{}, err
		}
		sum.Loaded += tel.Loaded
		sum.Loading += tel.Loading
		sum.Queued += tel.Queued
	}
	return sum, nil
}

// PID returns the OS process ID of the first process that runs (0 if none). Useful for
// resilience tests.
func (e *Executor) PID() int {
	for _, s := range e.slots {
		if p := s.live(); p != nil {
			return p.cmd.Process.Pid
		}
	}
	return 0
}

// Close shuts down the supervised workerd processes and removes temporary config files.
func (e *Executor) Close() error {
	e.closed.Store(true)
	for _, s := range e.slots {
		s.mu.Lock()
		if s.proc != nil {
			s.proc.stop()
			s.proc = nil
		}
		s.mu.Unlock()
	}
	return nil
}

func (e *Executor) ensureProcess(ctx context.Context, i int) (*process, error) {
	s := e.slots[i]
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.closed.Load() {
		return nil, errors.New("executor is closed")
	}
	if s.proc != nil && !s.proc.isDead() {
		return s.proc, nil
	}
	if s.proc != nil {
		s.proc.stop()
		s.proc = nil
	}
	p, err := startProcess(ctx, e.opts)
	if err != nil {
		return nil, err
	}
	s.proc = p
	return p, nil
}

type pendingCall struct {
	ctx   context.Context
	done  chan callResp
	host  executors.BundleHost
	retry func() // called when host replies with needCode
}

type callResp struct {
	result json.RawMessage
	err    error
}

type process struct {
	cmd    *exec.Cmd
	dir    string
	conn   *websocket.Conn
	exited chan struct{}

	writeMu sync.Mutex
	stateMu sync.Mutex
	dead    bool
	loaded  map[string]bool
	pending map[int64]*pendingCall
	pings   map[int64]chan executors.ExecutorTelemetry
	nextID  atomic.Int64
	doneCh  chan struct{}
}

type boundedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.max {
		rem := b.max - b.buf.Len()
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startProcess(ctx context.Context, opts Options) (*process, error) {
	dir, err := os.MkdirTemp("", "acentric-workerd-*")
	if err != nil {
		return nil, fmt.Errorf("create workerd temp dir: %w", err)
	}
	cleanupDir := true
	defer func() {
		if cleanupDir {
			_ = os.RemoveAll(dir)
		}
	}()

	hostJS, err := sandboxFS.ReadFile("sandbox/host.js")
	if err != nil {
		return nil, err
	}
	shimJS, err := sandboxFS.ReadFile("sandbox/shim.js")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "host.js"), hostJS, 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "shim.js"), shimJS, 0o600); err != nil {
		return nil, err
	}

	token, err := kit.RandomHex(24)
	if err != nil {
		return nil, err
	}

	capnp, err := renderCapnpConfig(opts.Network, token, opts.CompatibilityDate, opts.LoadConcurrency)
	if err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(dir, "config.capnp")
	if err := os.WriteFile(cfgPath, []byte(capnp), 0o600); err != nil {
		return nil, err
	}

	ctrlR, ctrlW, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	stderrBuf := &boundedBuffer{max: 16 * 1024}
	cmd := exec.Command(opts.Binary, "serve", cfgPath, "--experimental", "--control-fd=3")
	cmd.ExtraFiles = []*os.File{ctrlW}
	cmd.Stderr = stderrBuf
	if opts.Log != nil {
		cmd.Stderr = io.MultiWriter(stderrBuf, &lines{log: opts.Log})
	}

	if err := cmd.Start(); err != nil {
		_ = ctrlR.Close()
		_ = ctrlW.Close()
		return nil, fmt.Errorf("start workerd (%s): %w", opts.Binary, err)
	}
	_ = ctrlW.Close()

	port, err := waitForListenPort(ctx, ctrlR, opts.StartTimeout)
	_ = ctrlR.Close()
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if s := strings.TrimSpace(stderrBuf.String()); s != "" {
			return nil, fmt.Errorf("%w (stderr: %s)", err, s)
		}
		return nil, err
	}

	dialCtx, cancel := context.WithTimeout(ctx, opts.StartTimeout)
	defer cancel()

	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/?token=%s", port, token)
	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: &http.Client{Timeout: opts.StartTimeout},
	})
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("dial workerd ws: %w", err)
	}
	conn.SetReadLimit(maxWorkerdMessageBytes)

	cleanupDir = false
	p := &process{
		cmd:     cmd,
		dir:     dir,
		conn:    conn,
		exited:  make(chan struct{}),
		loaded:  make(map[string]bool),
		pending: make(map[int64]*pendingCall),
		pings:   make(map[int64]chan executors.ExecutorTelemetry),
		doneCh:  make(chan struct{}),
	}

	go p.readLoop()
	go func() {
		defer close(p.exited)
		_ = cmd.Wait()
		p.markDead(errors.New("workerd process exited"))
	}()

	return p, nil
}

func waitForListenPort(ctx context.Context, ctrlR *os.File, timeout time.Duration) (int, error) {
	type res struct {
		port int
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		scanner := bufio.NewScanner(ctrlR)
		for scanner.Scan() {
			var ev struct {
				Event  string `json:"event"`
				Socket string `json:"socket"`
				Port   int    `json:"port"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
				continue
			}
			if ev.Event == "listen" && ev.Port > 0 {
				ch <- res{port: ev.Port}
				return
			}
		}
		if err := scanner.Err(); err != nil {
			ch <- res{err: err}
			return
		}
		ch <- res{err: errors.New("workerd closed control-fd before listening")}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.port, r.err
	case <-timer.C:
		return 0, errors.New("timed out waiting for workerd to listen")
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (p *process) isDead() bool {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	return p.dead
}

func (p *process) markDead(reason error) {
	p.stateMu.Lock()
	if p.dead {
		p.stateMu.Unlock()
		return
	}
	p.dead = true
	pending := p.pending
	p.pending = make(map[int64]*pendingCall)
	pings := p.pings
	p.pings = make(map[int64]chan executors.ExecutorTelemetry)
	close(p.doneCh)
	p.stateMu.Unlock()

	_ = p.conn.Close(websocket.StatusGoingAway, "shutdown")
	for _, pc := range pending {
		select {
		case pc.done <- callResp{err: reason}:
		default:
		}
	}
	for _, ch := range pings {
		close(ch)
	}
}

func (p *process) stop() {
	p.markDead(errors.New("executor stopped"))
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		if p.exited != nil {
			select {
			case <-p.exited:
			case <-time.After(2 * time.Second):
			}
		}
	}
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
}

type chunkFrame struct {
	T string `json:"t"`
	D string `json:"d"`
}

func (p *process) sendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if len(raw) <= wsChunkSize {
		return p.conn.Write(ctx, websocket.MessageText, raw)
	}
	for at := 0; at < len(raw); {
		end := min(at+wsChunkSize, len(raw))
		if end < len(raw) {
			// Back up to a valid UTF-8 rune boundary so json.Marshal never corrupts
			// a split multi-byte rune into U+FFFD.
			for end > at && !utf8.RuneStart(raw[end]) {
				end--
			}
			if end == at {
				end = min(at+wsChunkSize, len(raw))
			}
		}
		t := "part"
		if end >= len(raw) {
			t = "last"
		}
		frame, err := json.Marshal(chunkFrame{T: t, D: string(raw[at:end])})
		if err != nil {
			return err
		}
		if err := p.conn.Write(ctx, websocket.MessageText, frame); err != nil {
			return err
		}
		at = end
	}
	return nil
}

func (p *process) readLoop() {
	var (
		parts     []string
		partBytes int
	)
	for {
		_, data, err := p.conn.Read(context.Background())
		if err != nil {
			p.markDead(fmt.Errorf("workerd websocket closed: %w", err))
			return
		}
		var envelope struct {
			T string `json:"t"`
			D string `json:"d"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			continue
		}
		switch envelope.T {
		case "part":
			partBytes += len(envelope.D)
			if partBytes > protocol.MediaEnvelopeBytes {
				p.markDead(fmt.Errorf("workerd chunked message exceeded %d bytes", protocol.MediaEnvelopeBytes))
				return
			}
			parts = append(parts, envelope.D)
			continue
		case "last":
			partBytes += len(envelope.D)
			if partBytes > protocol.MediaEnvelopeBytes {
				p.markDead(fmt.Errorf("workerd chunked message exceeded %d bytes", protocol.MediaEnvelopeBytes))
				return
			}
			parts = append(parts, envelope.D)
			data = []byte(strings.Join(parts, ""))
			parts = nil
			partBytes = 0
		}
		p.handleMessage(data)
	}
}

func (p *process) handleMessage(data []byte) {
	var msg struct {
		T       string                      `json:"t"`
		ID      int64                       `json:"id"`
		SID     int64                       `json:"sid"`
		N       int64                       `json:"n"`
		Name    string                      `json:"name"`
		Request protocol.MachineFileRequest `json:"request"`
		Result  json.RawMessage             `json:"result"`
		Message string                      `json:"message"`
		Loaded  int                         `json:"loaded"`
		Loading int                         `json:"loading"`
		Queued  int                         `json:"queued"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}

	switch msg.T {
	case "pong":
		p.stateMu.Lock()
		ch := p.pings[msg.N]
		delete(p.pings, msg.N)
		p.stateMu.Unlock()
		if ch != nil {
			ch <- executors.ExecutorTelemetry{Loaded: msg.Loaded, Loading: msg.Loading, Queued: msg.Queued}
		}
	case "result":
		p.stateMu.Lock()
		pc := p.pending[msg.ID]
		delete(p.pending, msg.ID)
		p.stateMu.Unlock()
		if pc != nil {
			pc.done <- callResp{result: msg.Result}
		}
	case "needCode":
		p.stateMu.Lock()
		pc := p.pending[msg.ID]
		p.stateMu.Unlock()
		if pc != nil && pc.retry != nil {
			go pc.retry()
		}
	case "failed":
		p.stateMu.Lock()
		pc := p.pending[msg.ID]
		delete(p.pending, msg.ID)
		p.stateMu.Unlock()
		if pc != nil {
			pc.done <- callResp{err: fmt.Errorf("%w: %s", kit.ErrInvalidRequest, msg.Message)}
		}
	case "secret":
		p.stateMu.Lock()
		pc := p.pending[msg.ID]
		p.stateMu.Unlock()
		if pc == nil {
			return
		}
		go p.serveSecret(pc.ctx, msg.ID, msg.SID, msg.Name, pc.host)
	case "file":
		p.stateMu.Lock()
		pc := p.pending[msg.ID]
		p.stateMu.Unlock()
		if pc == nil {
			return
		}
		go p.serveFile(pc.ctx, msg.ID, msg.SID, msg.Request, pc.host)
	}
}

func (p *process) serveSecret(ctx context.Context, id, sid int64, name string, host executors.BundleHost) {
	if ctx == nil {
		ctx = context.Background()
	}
	val, ok, err := host.Secret(ctx, name)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		_ = p.sendJSON(map[string]any{
			"t": "secret", "id": id, "sid": sid,
			"error": map[string]string{"name": "Error", "message": err.Error()},
		})
		return
	}
	if !ok {
		_ = p.sendJSON(map[string]any{"t": "secret", "id": id, "sid": sid})
		return
	}
	_ = p.sendJSON(map[string]any{"t": "secret", "id": id, "sid": sid, "value": val})
}

func (p *process) serveFile(ctx context.Context, id, sid int64, req protocol.MachineFileRequest, host executors.BundleHost) {
	if ctx == nil {
		ctx = context.Background()
	}
	part, err := host.File(ctx, req)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		_ = p.sendJSON(map[string]any{
			"t": "file", "id": id, "sid": sid,
			"error": map[string]string{"name": "Error", "message": err.Error()},
		})
		return
	}
	_ = p.sendJSON(map[string]any{"t": "file", "id": id, "sid": sid, "value": part})
}

func (p *process) inspect(ctx context.Context, key, code string) (json.RawMessage, error) {
	id := p.nextID.Add(1)
	pc := &pendingCall{done: make(chan callResp, 1)}

	p.stateMu.Lock()
	if p.dead {
		p.stateMu.Unlock()
		return nil, errors.New("workerd process is dead")
	}
	p.pending[id] = pc
	p.stateMu.Unlock()

	if err := p.sendJSON(map[string]any{"t": "inspect", "id": id, "key": key, "code": code}); err != nil {
		p.removePending(id)
		return nil, err
	}

	select {
	case resp := <-pc.done:
		if resp.err == nil {
			p.stateMu.Lock()
			p.loaded[key] = true
			p.stateMu.Unlock()
		}
		return resp.result, resp.err
	case <-ctx.Done():
		p.removePending(id)
		_ = p.sendJSON(map[string]any{"t": "cancel", "id": id})
		return nil, ctx.Err()
	}
}

func (p *process) call(ctx context.Context, key, code string, op protocol.BundleOp, bctx protocol.BundleContext, host executors.BundleHost) (json.RawMessage, error) {
	id := p.nextID.Add(1)
	sendFrame := func(forceCode bool) error {
		msg := map[string]any{
			"t":       "call",
			"id":      id,
			"key":     key,
			"op":      op,
			"context": bctx,
		}
		p.stateMu.Lock()
		isLoaded := p.loaded[key]
		p.stateMu.Unlock()
		if forceCode || !isLoaded {
			if code == "" {
				return errors.New("bundle code required on cold load")
			}
			msg["code"] = code
		}
		return p.sendJSON(msg)
	}

	callCtx, cancelCall := context.WithCancel(ctx)
	defer cancelCall()

	pc := &pendingCall{
		ctx:  callCtx,
		done: make(chan callResp, 1),
		host: host,
	}
	var retries atomic.Int32
	pc.retry = func() {
		if callCtx.Err() != nil {
			return
		}
		if retries.Add(1) > maxNeedCodeRetries {
			p.removePending(id)
			select {
			case pc.done <- callResp{err: errors.New("workerd repeatedly requested bundle code")}:
			default:
			}
			return
		}
		p.stateMu.Lock()
		_, stillPending := p.pending[id]
		delete(p.loaded, key)
		p.stateMu.Unlock()
		if !stillPending {
			return
		}
		if err := sendFrame(true); err != nil {
			p.removePending(id)
			select {
			case pc.done <- callResp{err: err}:
			default:
			}
		}
	}

	p.stateMu.Lock()
	if p.dead {
		p.stateMu.Unlock()
		return nil, errors.New("workerd process is dead")
	}
	p.pending[id] = pc
	p.stateMu.Unlock()

	if err := sendFrame(false); err != nil {
		p.removePending(id)
		return nil, err
	}

	select {
	case resp := <-pc.done:
		if resp.err == nil {
			p.stateMu.Lock()
			p.loaded[key] = true
			p.stateMu.Unlock()
		}
		return resp.result, resp.err
	case <-ctx.Done():
		p.removePending(id)
		_ = p.sendJSON(map[string]any{"t": "cancel", "id": id})
		return nil, ctx.Err()
	}
}

func (p *process) ping(ctx context.Context) (executors.ExecutorTelemetry, error) {
	n := p.nextID.Add(1)
	ch := make(chan executors.ExecutorTelemetry, 1)

	p.stateMu.Lock()
	if p.dead {
		p.stateMu.Unlock()
		return executors.ExecutorTelemetry{}, errors.New("workerd process is dead")
	}
	p.pings[n] = ch
	p.stateMu.Unlock()

	if err := p.sendJSON(map[string]any{"t": "ping", "n": n}); err != nil {
		p.stateMu.Lock()
		delete(p.pings, n)
		p.stateMu.Unlock()
		return executors.ExecutorTelemetry{}, err
	}

	select {
	case tel, ok := <-ch:
		if !ok {
			return executors.ExecutorTelemetry{}, errors.New("workerd disconnected during ping")
		}
		return tel, nil
	case <-ctx.Done():
		p.stateMu.Lock()
		delete(p.pings, n)
		p.stateMu.Unlock()
		return executors.ExecutorTelemetry{}, ctx.Err()
	}
}

func (p *process) removePending(id int64) {
	p.stateMu.Lock()
	delete(p.pending, id)
	p.stateMu.Unlock()
}
