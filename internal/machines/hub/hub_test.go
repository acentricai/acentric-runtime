package hub

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type blockingToolHost struct {
	started   chan struct{}
	cancelled chan struct{}
}

func (b *blockingToolHost) HandleToolProxy(ctx context.Context, _ string, _ protocol.DaemonToolProxyRequest) (json.RawMessage, error) {
	close(b.started)
	<-ctx.Done()
	close(b.cancelled)
	return nil, ctx.Err()
}

func TestWaitOnlineCleanupRoundTripDisconnectAndToolProxyCancel(t *testing.T) {
	h := NewHub()

	// 1. Cancelled WaitOnline removes its channel from h.waiters (no leak).
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := h.WaitOnline(ctx, "mch_offline", time.Time{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitOnline err = %v, want DeadlineExceeded", err)
	}
	h.mu.RLock()
	nWaiters := len(h.waiters["mch_offline"])
	h.mu.RUnlock()
	if nWaiters != 0 {
		t.Fatalf("leaked %d WaitOnline channels after cancel", nWaiters)
	}

	// 2. roundTrip on an already-closed daemonConn returns immediately instead of hanging.
	dc := &daemonConn{
		machineID: "mch_dead",
		pending:   make(map[string]chan protocol.DaemonFrame),
		done:      make(chan struct{}),
	}
	close(dc.done)
	dc.failAllPending("daemon disconnected")
	if _, err := dc.roundTrip(context.Background(), protocol.DaemonFrame{Type: "file_read"}); err == nil {
		t.Fatal("expected error from roundTrip on closed daemonConn")
	}

	// 3. handleToolProxy cancels its ToolProxyHandler when dc.ctx is cancelled on disconnect.
	th := &blockingToolHost{started: make(chan struct{}), cancelled: make(chan struct{})}
	h.Bind(nil, th)
	connCtx, connCancel := context.WithCancel(context.Background())
	dc2 := &daemonConn{machineID: "mch_2", ctx: connCtx, cancel: connCancel}
	go h.handleToolProxy(dc2, protocol.DaemonFrame{
		Type:    "tool_proxy",
		ID:      "tp_1",
		ToolReq: &protocol.DaemonToolProxyRequest{Op: "servers"},
	})
	<-th.started
	connCancel()
	select {
	case <-th.cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("handleToolProxy did not cancel ToolProxyHandler on disconnect")
	}
}
