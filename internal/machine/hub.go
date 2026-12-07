// Package machine implements the Engine <-> acentric-machine multiplexed WebSocket hub.
package machine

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

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Hub implements core.MachineTransport by holding authenticated WebSocket connections from daemons.
type Hub struct {
	mu       sync.RWMutex
	conns    map[string]*daemonConn
	waiters  map[string][]chan struct{}
	auth     DaemonAuthenticator
	toolHost core.ToolProxyHandler
	// silence is how long a connection its daemon says nothing on is kept. A daemon pings well
	// within it; one that stopped, as a sandbox that slept, is given up, so that the machine is
	// seen offline and woken again.
	silence time.Duration
}

// DefaultSilenceTimeout is how long the hub keeps a connection its daemon is silent on.
const DefaultSilenceTimeout = 45 * time.Second

// DaemonAuthenticator verifies Ed25519 handshakes and records online/offline state.
type DaemonAuthenticator interface {
	VerifyDaemonAuth(ctx context.Context, idOrName, nonce, sigB64 string) (*core.MachineRecord, error)
	MarkDaemonOnline(ctx context.Context, machineID string, info protocol.DaemonInfo) error
	MarkDaemonOffline(ctx context.Context, machineID string)
}

var _ core.MachineTransport = (*Hub)(nil)

// NewHub constructs a Machine WebSocket Hub.
func NewHub() *Hub {
	return &Hub{
		conns:   make(map[string]*daemonConn),
		waiters: make(map[string][]chan struct{}),
		silence: DefaultSilenceTimeout,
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
func (h *Hub) Bind(auth DaemonAuthenticator, toolHost core.ToolProxyHandler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.auth = auth
	h.toolHost = toolHost
}

type daemonConn struct {
	machineID string
	ws        *websocket.Conn
	// since is when it connected; heard is when its daemon last said anything, in Unix nanoseconds.
	since   time.Time
	heard   atomic.Int64
	writeMu sync.Mutex
	pendMu  sync.Mutex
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

	dc := &daemonConn{
		machineID: machineID,
		ws:        ws,
		pending:   make(map[string]chan protocol.DaemonFrame),
		done:      make(chan struct{}),
	}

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

	if err := dc.send(handshakeCtx, protocol.DaemonFrame{Type: "ready", ID: rec.ID}); err != nil {
		_ = ws.Close(websocket.StatusInternalError, "ready failed")
		return
	}

	info := protocol.DaemonInfo{}
	if authFrame.Info != nil {
		info = *authFrame.Info
	}
	_ = auth.MarkDaemonOnline(context.Background(), rec.ID, info)

	// Register active connection and wake any WaitOnline waiters.
	dc.since = time.Now()
	dc.heard.Store(dc.since.UnixNano())
	h.mu.Lock()
	old := h.conns[rec.ID]
	h.conns[rec.ID] = dc
	waiters := h.waiters[rec.ID]
	delete(h.waiters, rec.ID)
	h.mu.Unlock()

	for _, ch := range waiters {
		close(ch)
	}
	// Closed without waiting on it: a daemon that went away, or froze, answers no close.
	if old != nil {
		_ = old.ws.CloseNow()
	}

	defer func() {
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
		case "exec_result", "file_read_result", "file_write_result", "upgrade_result":
			dc.deliver(f)
		case "tool_proxy":
			go h.handleToolProxy(dc, f)
		case "ping":
			_ = dc.send(context.Background(), protocol.DaemonFrame{Type: "pong", ID: f.ID})
		}
	}
}

func (h *Hub) handleToolProxy(dc *daemonConn, f protocol.DaemonFrame) {
	h.mu.RLock()
	th := h.toolHost
	h.mu.RUnlock()

	resp := protocol.DaemonFrame{Type: "tool_proxy_result", ID: f.ID}
	if th == nil || f.ToolReq == nil {
		resp.Error = "tool proxy unavailable"
	} else {
		out, err := th.HandleToolProxy(context.Background(), *f.ToolReq)
		if err != nil {
			resp.Error = err.Error()
		} else {
			resp.ToolResp = out
		}
	}
	_ = dc.send(context.Background(), resp)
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

func (c *daemonConn) failAllPending(msg string) {
	c.pendMu.Lock()
	pend := c.pending
	c.pending = make(map[string]chan protocol.DaemonFrame)
	c.pendMu.Unlock()
	for id, ch := range pend {
		ch <- protocol.DaemonFrame{ID: id, Error: msg}
	}
}

func (c *daemonConn) roundTrip(ctx context.Context, req protocol.DaemonFrame) (protocol.DaemonFrame, error) {
	if req.ID == "" {
		req.ID = fmt.Sprintf("r%d", c.nextID.Add(1))
	}
	ch := make(chan protocol.DaemonFrame, 1)
	c.pendMu.Lock()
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
		return nil, fmt.Errorf("%w: machine %q is offline", core.ErrMachineOffline, machineID)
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

func (h *Hub) RunCommand(ctx context.Context, machineID string, req core.MachineExecRequest) (core.MachineExecResult, error) {
	dc, err := h.getConn(machineID)
	if err != nil {
		return core.MachineExecResult{}, err
	}
	resp, err := dc.roundTrip(ctx, protocol.DaemonFrame{
		Type:      "exec",
		ID:        req.CmdID,
		Command:   req.Command,
		Cwd:       req.Cwd,
		Env:       req.Env,
		ActorID:   req.ActorID,
		HasTools:  req.HasTools,
		TimeoutMs: req.TimeoutMs,
	})
	if err != nil {
		return core.MachineExecResult{}, err
	}
	exit := 0
	if resp.Exit != nil {
		exit = *resp.Exit
	}
	return core.MachineExecResult{
		Exit:   exit,
		RanMs:  resp.RanMs,
		Bytes:  resp.Bytes,
		Lines:  resp.Lines,
		Tail:   resp.Tail,
		Stdout: resp.Stdout,
		Stderr: resp.Stderr,
		Log:    resp.Log,
		Images: resp.Images,
	}, nil
}

func (h *Hub) StopCommand(ctx context.Context, machineID, cmdID string) error {
	dc, err := h.getConn(machineID)
	if err != nil {
		return err
	}
	return dc.send(ctx, protocol.DaemonFrame{Type: "stop_cmd", ID: cmdID})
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
		return nil, 0, fmt.Errorf("%w: %v", core.ErrMachineRefused, err)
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
		return 0, fmt.Errorf("%w: %v", core.ErrMachineRefused, err)
	}
	return resp.Size, nil
}

func (h *Hub) Upgrade(ctx context.Context, machineID, targetVersion, downloadURL, sha256Hex string) (string, error) {
	dc, err := h.getConn(machineID)
	if err != nil {
		return "", err
	}
	resp, err := dc.roundTrip(ctx, protocol.DaemonFrame{
		Type:    "upgrade",
		Version: targetVersion,
		URL:     downloadURL,
		SHA256:  sha256Hex,
	})
	if err != nil {
		return "", err
	}
	if resp.Version != "" {
		return resp.Version, nil
	}
	return targetVersion, nil
}
