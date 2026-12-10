// Package machine implements the Engine <-> acentric-machine multiplexed WebSocket hub.
package hub

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Hub implements machines.MachineTransport by holding authenticated WebSocket connections from daemons.
//
// A command is waited for by its machine, not by a connection: a connection that is lost loses
// nothing. On every connection the daemon says what runs and what ended; a command the hub
// waits for that the machine never had is asked for again, and one it had and no longer has is
// lost. An ending is acknowledged once it was handed over, and the daemon sends it again until
// it is (machines/daemon.md).
type Hub struct {
	mu       sync.RWMutex
	conns    map[string]*daemonConn
	waiters  map[string][]chan struct{}
	cmdMu    sync.Mutex
	commands map[string]map[string]*commandWait
	// stopsAhead are stops asked for a command before the engine began waiting for it (its
	// exec not yet on its way), by machine and command: the wait begins with its stop wanted.
	stopsAhead map[string]map[string]bool
	auth       DaemonAuthenticator
	toolHost   machines.ToolProxyHandler
	// silence is how long a connection its daemon says nothing on is kept. A daemon pings well
	// within it; one that stopped, as a sandbox that slept, is given up, so that the machine is
	// seen offline and woken again.
	silence time.Duration
}

// DefaultSilenceTimeout is how long the hub keeps a connection its daemon is silent on.
const DefaultSilenceTimeout = 45 * time.Second

// DaemonAuthenticator verifies Ed25519 handshakes and records online/offline state.
type DaemonAuthenticator interface {
	VerifyDaemonAuth(ctx context.Context, idOrName, nonce, sigB64 string) (*machines.MachineRecord, error)
	MarkDaemonOnline(ctx context.Context, machineID string, info protocol.DaemonInfo) error
	MarkDaemonOffline(ctx context.Context, machineID string)
}

var _ machines.MachineTransport = (*Hub)(nil)

// NewHub constructs a Machine WebSocket Hub.
func NewHub() *Hub {
	return &Hub{
		conns:      make(map[string]*daemonConn),
		waiters:    make(map[string][]chan struct{}),
		commands:   make(map[string]map[string]*commandWait),
		stopsAhead: make(map[string]map[string]bool),
		silence:    DefaultSilenceTimeout,
	}
}

// SetSilenceTimeout changes how long a silent connection is kept, for tests.
func (h *Hub) SetSilenceTimeout(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if d > 0 {
		h.silence = d
	}
}

// Bind wires the MachineService authenticator and Harness ToolProxyHandler onto the Hub.
func (h *Hub) Bind(auth DaemonAuthenticator, toolHost machines.ToolProxyHandler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.auth = auth
	h.toolHost = toolHost
}

type daemonConn struct {
	machineID string
	ws        *websocket.Conn
	ctx       context.Context
	cancel    context.CancelFunc
	// info is what its daemon said of its machine when it connected.
	info protocol.DaemonInfo
	// since is when it connected; heard is when its daemon last said anything, in Unix nanoseconds.
	since   time.Time
	heard   atomic.Int64
	writeMu sync.Mutex
	pendMu  sync.Mutex
	closed  bool
	pending map[string]chan protocol.DaemonFrame
	nextID  atomic.Int64
	done    chan struct{}
}

func (c *daemonConn) send(ctx context.Context, frame protocol.DaemonFrame) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.Write(ctx, websocket.MessageText, raw)
}

// HandleConnect upgrades an outbound daemon HTTP request to WebSocket, runs Ed25519 challenge-response,
// and serves multiplexed frames until disconnect.
func (h *Hub) HandleConnect(w http.ResponseWriter, r *http.Request, machineID string) {
	h.mu.RLock()
	auth := h.auth
	h.mu.RUnlock()
	if auth == nil {
		http.Error(w, "machine auth unavailable", http.StatusInternalServerError)
		return
	}

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	ws.SetReadLimit(32 << 20)

	connCtx, connCancel := context.WithCancel(context.Background())
	dc := &daemonConn{
		machineID: machineID,
		ws:        ws,
		ctx:       connCtx,
		cancel:    connCancel,
		pending:   make(map[string]chan protocol.DaemonFrame),
		done:      make(chan struct{}),
	}
	defer connCancel()

	// Step 1: Send random challenge nonce.
	nonceBytes := make([]byte, 32)
	_, _ = rand.Read(nonceBytes)
	nonce := hex.EncodeToString(nonceBytes)

	handshakeCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := dc.send(handshakeCtx, protocol.DaemonFrame{Type: "challenge", Nonce: nonce}); err != nil {
		_ = ws.Close(websocket.StatusInternalError, "challenge failed")
		return
	}

	// Step 2: Receive Ed25519 signed auth frame.
	_, raw, err := ws.Read(handshakeCtx)
	if err != nil {
		_ = ws.Close(websocket.StatusPolicyViolation, "auth read failed")
		return
	}
	var authFrame protocol.DaemonFrame
	if err := json.Unmarshal(raw, &authFrame); err != nil || authFrame.Type != "auth" {
		_ = ws.Close(websocket.StatusPolicyViolation, "expected auth frame")
		return
	}
	rec, err := auth.VerifyDaemonAuth(handshakeCtx, machineID, nonce, authFrame.Signature)
	if err != nil {
		_ = dc.send(handshakeCtx, protocol.DaemonFrame{Type: "error", Error: err.Error()})
		_ = ws.Close(websocket.StatusPolicyViolation, "unauthorized")
		return
	}
	dc.machineID = rec.ID

	info := protocol.DaemonInfo{}
	if authFrame.Info != nil {
		info = *authFrame.Info
	}
	dc.info = info
	_ = auth.MarkDaemonOnline(context.Background(), rec.ID, info)
	ready, err := json.Marshal(protocol.DaemonFrame{Type: "ready", ID: rec.ID})
	if err != nil {
		_ = ws.Close(websocket.StatusInternalError, "ready failed")
		return
	}

	// Registered as the machine's connection before the daemon is told it is ready, so that what
	// it does once it is (a command asked for as soon as it says it is connected) finds it
	// online. Its writer is held meanwhile: nothing is sent on it before "ready" is.
	dc.writeMu.Lock()
	dc.since = time.Now()
	dc.heard.Store(dc.since.UnixNano())
	h.mu.Lock()
	old := h.conns[rec.ID]
	h.conns[rec.ID] = dc
	waiters := h.waiters[rec.ID]
	delete(h.waiters, rec.ID)
	h.mu.Unlock()

	defer func() {
		connCancel()
		close(dc.done)
		dc.failAllPending("daemon disconnected")
		h.mu.Lock()
		current := h.conns[rec.ID] == dc
		if current {
			delete(h.conns, rec.ID)
		}
		h.mu.Unlock()
		// A connection replaced by a newer one leaves the machine online.
		if current {
			auth.MarkDaemonOffline(context.Background(), rec.ID)
		}
		_ = ws.Close(websocket.StatusNormalClosure, "bye")
	}()

	err = ws.Write(handshakeCtx, websocket.MessageText, ready)
	dc.writeMu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
	// Closed without waiting on it: a daemon that went away, or froze, answers no close.
	if old != nil {
		_ = old.ws.CloseNow()
	}
	if err != nil {
		return
	}
	go dc.watchSilence(h)

	// Step 3: Multiplexed read loop.
	for {
		_, data, err := ws.Read(context.Background())
		if err != nil {
			return
		}
		dc.heard.Store(time.Now().UnixNano())
		var f protocol.DaemonFrame
		if err := json.Unmarshal(data, &f); err != nil {
			continue
		}
		switch f.Type {
		case "exec_started", "file_read_result", "file_write_result", "upgrade_result":
			dc.deliver(f)
		case "hello":
			h.settle(dc, f)
		case "ended":
			h.ended(dc, f)
		case "tool_proxy":
			go h.handleToolProxy(dc, f)
		case "ping":
			_ = dc.send(dc.ctx, protocol.DaemonFrame{Type: "pong", ID: f.ID})
		}
	}
}

func (h *Hub) handleToolProxy(dc *daemonConn, f protocol.DaemonFrame) {
	h.mu.RLock()
	th := h.toolHost
	h.mu.RUnlock()

	ctx := dc.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	resp := protocol.DaemonFrame{Type: "tool_proxy_result", ID: f.ID}
	if th == nil || f.ToolReq == nil {
		resp.Error = "tool proxy unavailable"
	} else {
		out, err := th.HandleToolProxy(ctx, dc.machineID, *f.ToolReq)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			resp.Error = err.Error()
		} else {
			resp.ToolResp = out
		}
	}
	_ = dc.send(ctx, resp)
}

// watchSilence closes the connection once its daemon has said nothing for the hub's silence timeout.
func (c *daemonConn) watchSilence(h *Hub) {
	for {
		h.mu.RLock()
		silence := h.silence
		h.mu.RUnlock()
		timer := time.NewTimer(min(max(silence/3, 10*time.Millisecond), time.Second))
		select {
		case <-c.done:
			timer.Stop()
			return
		case now := <-timer.C:
			if now.Sub(time.Unix(0, c.heard.Load())) > silence {
				// Its daemon would not answer a close.
				_ = c.ws.CloseNow()
				return
			}
		}
	}
}

func (c *daemonConn) deliver(f protocol.DaemonFrame) {
	c.pendMu.Lock()
	ch := c.pending[f.ID]
	delete(c.pending, f.ID)
	c.pendMu.Unlock()
	if ch != nil {
		ch <- f
	}
}

// frameLost is the answer a request gets when its connection is lost first: none of the daemon's.
const frameLost = "lost"

func (c *daemonConn) failAllPending(msg string) {
	c.pendMu.Lock()
	c.closed = true
	pend := c.pending
	c.pending = make(map[string]chan protocol.DaemonFrame)
	c.pendMu.Unlock()
	for id, ch := range pend {
		ch <- protocol.DaemonFrame{Type: frameLost, ID: id, Error: msg}
	}
}

func (c *daemonConn) roundTrip(ctx context.Context, req protocol.DaemonFrame) (protocol.DaemonFrame, error) {
	if req.ID == "" {
		req.ID = fmt.Sprintf("r%d", c.nextID.Add(1))
	}
	ch := make(chan protocol.DaemonFrame, 1)
	c.pendMu.Lock()
	if c.closed {
		c.pendMu.Unlock()
		return protocol.DaemonFrame{Type: frameLost, ID: req.ID, Error: "daemon disconnected"}, errors.New("daemon disconnected")
	}
	c.pending[req.ID] = ch
	c.pendMu.Unlock()

	if err := c.send(ctx, req); err != nil {
		c.pendMu.Lock()
		delete(c.pending, req.ID)
		c.pendMu.Unlock()
		return protocol.DaemonFrame{}, err
	}

	select {
	case resp := <-ch:
		if resp.Error != "" {
			return resp, errors.New(resp.Error)
		}
		return resp, nil
	case <-c.done:
		c.pendMu.Lock()
		delete(c.pending, req.ID)
		c.pendMu.Unlock()
		return protocol.DaemonFrame{Type: frameLost, ID: req.ID, Error: "daemon disconnected"}, errors.New("daemon disconnected")
	case <-ctx.Done():
		c.pendMu.Lock()
		delete(c.pending, req.ID)
		c.pendMu.Unlock()
		return protocol.DaemonFrame{}, ctx.Err()
	}
}

func (h *Hub) getConn(machineID string) (*daemonConn, error) {
	h.mu.RLock()
	dc := h.conns[machineID]
	h.mu.RUnlock()
	if dc == nil {
		return nil, fmt.Errorf("%w: machine %q is offline", kit.ErrMachineOffline, machineID)
	}
	return dc, nil
}

func (h *Hub) IsOnline(machineID string) bool {
	h.mu.RLock()
	_, ok := h.conns[machineID]
	h.mu.RUnlock()
	return ok
}

// OnlineSince is when the machine's current connection was made, false when it has none.
func (h *Hub) OnlineSince(machineID string) (time.Time, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if dc, ok := h.conns[machineID]; ok {
		return dc.since, true
	}
	return time.Time{}, false
}

// WaitOnline waits for the machine to have a connection made at since or later: a connection
// from before a sandbox slept can look live for a while, and only one made since counts.
func (h *Hub) WaitOnline(ctx context.Context, machineID string, since time.Time) error {
	for {
		h.mu.Lock()
		if dc, ok := h.conns[machineID]; ok && !dc.since.Before(since) {
			h.mu.Unlock()
			return nil
		}
		ch := make(chan struct{})
		h.waiters[machineID] = append(h.waiters[machineID], ch)
		h.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			h.mu.Lock()
			if ws := h.waiters[machineID]; len(ws) > 0 {
				for i, w := range ws {
					if w == ch {
						ws[i] = ws[len(ws)-1]
						ws[len(ws)-1] = nil
						ws = ws[:len(ws)-1]
						break
					}
				}
				if len(ws) == 0 {
					delete(h.waiters, machineID)
				} else {
					h.waiters[machineID] = ws
				}
			}
			h.mu.Unlock()
			return ctx.Err()
		}
	}
}

func (h *Hub) Disconnect(machineID string) {
	h.mu.Lock()
	dc := h.conns[machineID]
	delete(h.conns, machineID)
	h.mu.Unlock()
	if dc != nil {
		// Not waited on: a sandbox that was stopped answers no close.
		go func() { _ = dc.ws.Close(websocket.StatusNormalClosure, "disconnected by server") }()
	}
}

// commandWait is a command the hub waits for the ending of.
type commandWait struct {
	actorID, task string
	// exec is what asks for it, sent again on a connection that does not say it has it.
	exec protocol.DaemonFrame
	// started is the machine having said it has it.
	started    bool
	stopWanted bool
	// onStarted is told once the machine has said that it has it.
	onStarted func(log string)
	done      chan struct{}
	ending    protocol.DaemonFrame
	err       error
}

func commandKey(actorID, task string) string {
	if actorID == "" {
		actorID = protocol.DaemonOwnActor
	}
	return actorID + "/" + task
}

// wait is the command's wait: the one there is, or a new one.
func (h *Hub) wait(machineID, actorID, task string, exec protocol.DaemonFrame, started bool, onStarted func(string)) (*commandWait, bool) {
	if actorID == "" {
		actorID = protocol.DaemonOwnActor
	}
	h.cmdMu.Lock()
	defer h.cmdMu.Unlock()
	waits := h.commands[machineID]
	if waits == nil {
		waits = make(map[string]*commandWait)
		h.commands[machineID] = waits
	}
	key := commandKey(actorID, task)
	if w, ok := waits[key]; ok {
		return w, false
	}
	w := &commandWait{actorID: actorID, task: task, exec: exec, started: started, onStarted: onStarted, done: make(chan struct{})}
	if ahead := h.stopsAhead[machineID]; ahead[key] {
		w.stopWanted = true
		delete(ahead, key)
		if len(ahead) == 0 {
			delete(h.stopsAhead, machineID)
		}
	}
	waits[key] = w
	return w, true
}

// settleWait gives a wait its end, once. Under cmdMu.
func (h *Hub) settleWait(machineID string, w *commandWait, ending protocol.DaemonFrame, err error) {
	select {
	case <-w.done:
		return
	default:
	}
	w.ending, w.err = ending, err
	close(w.done)
	if waits := h.commands[machineID]; waits != nil && waits[commandKey(w.actorID, w.task)] == w {
		delete(waits, commandKey(w.actorID, w.task))
		if len(waits) == 0 {
			delete(h.commands, machineID)
		}
	}
}

// sendExec asks a connection for a command. A refusal ends the command; a connection that is
// lost first leaves it to the next connection's hello.
func (h *Hub) sendExec(ctx context.Context, dc *daemonConn, machineID string, w *commandWait) {
	frame := w.exec
	frame.ID = ""
	resp, err := dc.roundTrip(ctx, frame)
	h.cmdMu.Lock()
	var told func(string)
	stop := false
	switch {
	case err == nil:
		if !w.started {
			told = w.onStarted
		}
		w.started = true
		// A stop asked for before, or while the exec was on its way, may have reached the
		// machine first, which had no such command to stop: it is sent again now that the
		// machine has it.
		stop = w.stopWanted
	case resp.Type == "exec_started":
		h.settleWait(machineID, w, protocol.DaemonFrame{}, fmt.Errorf("%w: %s", kit.ErrMachineRefused, resp.Error))
	}
	h.cmdMu.Unlock()
	if told != nil {
		told(resp.Log)
	}
	if stop {
		_ = dc.send(ctx, protocol.DaemonFrame{Type: "stop_cmd", ActorID: frame.ActorID, Task: frame.Task})
	}
}

// settle hears what a machine has, and settles every command waited for on it against that.
func (h *Hub) settle(dc *daemonConn, hello protocol.DaemonFrame) {
	running := make(map[string]string, len(hello.Running))
	for _, r := range hello.Running {
		running[commandKey(r.ActorID, r.Task)] = r.Log
	}
	type told struct {
		tell func(string)
		log  string
	}
	var started []told
	ending := make(map[string]bool, len(hello.Ended))
	for _, e := range hello.Ended {
		ending[commandKey(e.ActorID, e.Task)] = true
	}
	var again []*commandWait
	var stops []*commandWait
	h.cmdMu.Lock()
	for key, w := range h.commands[dc.machineID] {
		log, isRunning := running[key]
		switch {
		case isRunning:
			if !w.started && w.onStarted != nil {
				started = append(started, told{w.onStarted, log})
			}
			w.started = true
			if w.stopWanted {
				stops = append(stops, w)
			}
		case ending[key]:
			// Its ending follows on this connection.
		case !w.started && w.stopWanted:
			// It was stopped before the machine ever had it.
			h.settleWait(dc.machineID, w, protocol.DaemonFrame{Status: protocol.CommandStopped, StoppedBy: "stop"}, nil)
		case !w.started:
			again = append(again, w)
		default:
			h.settleWait(dc.machineID, w, protocol.DaemonFrame{}, fmt.Errorf("%w: its machine no longer has it: the machine restarted, or its folder was removed", kit.ErrCommandLost))
		}
	}
	h.cmdMu.Unlock()
	for _, t := range started {
		t.tell(t.log)
	}
	for _, w := range again {
		go h.sendExec(context.Background(), dc, dc.machineID, w)
	}
	for _, w := range stops {
		_ = dc.send(context.Background(), protocol.DaemonFrame{Type: "stop_cmd", ActorID: w.actorID, Task: w.task})
	}
}

// ended hands an ending to whoever waits for it, and only then acknowledges it.
func (h *Hub) ended(dc *daemonConn, f protocol.DaemonFrame) {
	h.cmdMu.Lock()
	if w := h.commands[dc.machineID][commandKey(f.ActorID, f.Task)]; w != nil {
		var err error
		if f.Status == protocol.CommandLost {
			err = fmt.Errorf("%w: it is gone and left no exit status: its machine restarted, or it was killed from outside", kit.ErrCommandLost)
		}
		h.settleWait(dc.machineID, w, f, err)
	}
	h.cmdMu.Unlock()
	// Not a command waited for, or one that has its ending: the machine can forget it.
	_ = dc.send(context.Background(), protocol.DaemonFrame{Type: "ack", ActorID: f.ActorID, Task: f.Task})
}

// outcome waits for a command's end, or for ctx: a wait that is given up is forgotten.
func (h *Hub) outcome(ctx context.Context, machineID string, w *commandWait) (machines.MachineExecResult, error) {
	select {
	case <-w.done:
	case <-ctx.Done():
		h.cmdMu.Lock()
		if waits := h.commands[machineID]; waits != nil && waits[commandKey(w.actorID, w.task)] == w {
			select {
			case <-w.done:
			default:
				delete(waits, commandKey(w.actorID, w.task))
			}
		}
		h.cmdMu.Unlock()
		select {
		case <-w.done:
		default:
			return machines.MachineExecResult{}, ctx.Err()
		}
	}
	if w.err != nil {
		return machines.MachineExecResult{}, w.err
	}
	f := w.ending
	exit := 0
	if f.Exit != nil {
		exit = *f.Exit
	}
	return machines.MachineExecResult{
		Status:    f.Status,
		StoppedBy: f.StoppedBy,
		Exit:      exit,
		RanMs:     f.RanMs,
		Bytes:     f.Bytes,
		Lines:     f.Lines,
		Tail:      f.Tail,
		Stdout:    f.Stdout,
		Log:       f.Log,
		Images:    f.Images,
	}, nil
}

func (h *Hub) RunCommand(ctx context.Context, machineID string, req machines.MachineExecRequest) (machines.MachineExecResult, error) {
	dc, err := h.getConn(machineID)
	if err != nil {
		return machines.MachineExecResult{}, err
	}
	actorID := req.ActorID
	if actorID == "" {
		actorID = protocol.DaemonOwnActor
	}
	w, fresh := h.wait(machineID, actorID, req.CmdID, protocol.DaemonFrame{
		Type:       "exec",
		Task:       req.CmdID,
		Command:    req.Command,
		Cwd:        req.Cwd,
		Env:        req.Env,
		ActorID:    actorID,
		HasTools:   req.HasTools,
		TimeoutMs:  req.TimeoutMs,
		WantStdout: req.WantStdout,
	}, false, req.OnStarted)
	if fresh {
		h.cmdMu.Lock()
		stopped := w.stopWanted
		if stopped {
			// It was stopped before the machine ever had it.
			h.settleWait(machineID, w, protocol.DaemonFrame{Status: protocol.CommandStopped, StoppedBy: "stop"}, nil)
		}
		h.cmdMu.Unlock()
		if !stopped {
			go h.sendExec(context.WithoutCancel(ctx), dc, machineID, w)
		}
	}
	return h.outcome(ctx, machineID, w)
}

func (h *Hub) AwaitCommand(ctx context.Context, machineID, actorID, cmdID string) (machines.MachineExecResult, error) {
	w, _ := h.wait(machineID, actorID, cmdID, protocol.DaemonFrame{}, true, nil)
	return h.outcome(ctx, machineID, w)
}

func (h *Hub) StopCommand(ctx context.Context, machineID, actorID, cmdID string) error {
	if actorID == "" {
		actorID = protocol.DaemonOwnActor
	}
	h.cmdMu.Lock()
	key := commandKey(actorID, cmdID)
	if w := h.commands[machineID][key]; w != nil {
		w.stopWanted = true
	} else {
		// Asked for before the engine began waiting for it: kept for when it does.
		if h.stopsAhead[machineID] == nil {
			h.stopsAhead[machineID] = make(map[string]bool)
		}
		h.stopsAhead[machineID][key] = true
	}
	h.cmdMu.Unlock()
	dc, err := h.getConn(machineID)
	if err != nil {
		return err
	}
	return dc.send(ctx, protocol.DaemonFrame{Type: "stop_cmd", ActorID: actorID, Task: cmdID})
}

func (h *Hub) Forget(machineID string) {
	h.cmdMu.Lock()
	defer h.cmdMu.Unlock()
	for _, w := range h.commands[machineID] {
		h.settleWait(machineID, w, protocol.DaemonFrame{}, fmt.Errorf("%w: its machine was removed", kit.ErrCommandLost))
	}
	delete(h.commands, machineID)
	delete(h.stopsAhead, machineID)
}

func (h *Hub) ReadFile(ctx context.Context, machineID, path string, from, max int64) ([]byte, int64, error) {
	dc, err := h.getConn(machineID)
	if err != nil {
		return nil, 0, err
	}
	resp, err := dc.roundTrip(ctx, protocol.DaemonFrame{
		Type: "file_read",
		Path: path,
		From: from,
		Max:  max,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", kit.ErrMachineRefused, err)
	}
	data, err := base64.StdEncoding.DecodeString(resp.Data)
	if err != nil {
		return nil, 0, err
	}
	return data, resp.Size, nil
}

func (h *Hub) WriteFile(ctx context.Context, machineID, path string, from int64, data []byte) (int64, error) {
	dc, err := h.getConn(machineID)
	if err != nil {
		return 0, err
	}
	resp, err := dc.roundTrip(ctx, protocol.DaemonFrame{
		Type: "file_write",
		Path: path,
		From: from,
		Data: base64.StdEncoding.EncodeToString(data),
	})
	if err != nil {
		return 0, fmt.Errorf("%w: %v", kit.ErrMachineRefused, err)
	}
	return resp.Size, nil
}

// upgradeReturn is how long a daemon that replaced its program has to connect again as it.
const upgradeReturn = 60 * time.Second

// Upgrade has a machine's daemon take the build the engine hands out, and waits for the daemon
// to be back as that build: it says the version it is back with (machines/daemon.md).
func (h *Hub) Upgrade(ctx context.Context, machineID, targetVersion, downloadURL, sha256Hex string) (string, error) {
	dc, err := h.getConn(machineID)
	if err != nil {
		return "", err
	}
	asked := time.Now()
	resp, err := dc.roundTrip(ctx, protocol.DaemonFrame{
		Type:    "upgrade",
		Version: targetVersion,
		URL:     downloadURL,
		SHA256:  sha256Hex,
	})
	if err != nil {
		return "", err
	}
	if !resp.Updated {
		return dc.info.Version, nil
	}
	back, cancel := context.WithTimeout(ctx, upgradeReturn)
	defer cancel()
	if err := h.WaitOnline(back, machineID, asked); err != nil {
		return "", fmt.Errorf("the machine took the new program and did not connect again within %s", upgradeReturn)
	}
	now, err := h.getConn(machineID)
	if err != nil {
		return "", err
	}
	return now.info.Version, nil
}
