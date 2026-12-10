package workerd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestConfigNormalizeCIDRAndRender(t *testing.T) {
	cfg, err := renderCapnpConfig(NetworkPolicy{
		AllowCIDRs: []string{"10.0.0.5/24", "::ffff:192.168.1.9"},
	}, "tok", "2026-01-01", 2)
	if err != nil {
		t.Fatalf("renderCapnpConfig: %v", err)
	}
	if !strings.Contains(cfg, `"10.0.0.0/24"`) || !strings.Contains(cfg, `"192.168.1.9/32"`) {
		t.Fatalf("expected canonical masked CIDRs in config:\n%s", cfg)
	}
	if _, err := renderCapnpConfig(NetworkPolicy{AllowCIDRs: []string{"not-an-ip"}}, "tok", "2026-01-01", 2); err == nil {
		t.Fatal("expected invalid CIDR error")
	}
}

func TestLinesWriterReusesBufferAndFlushesLongLines(t *testing.T) {
	var got []string
	w := &lines{log: func(s string) { got = append(got, s) }}
	_, _ = w.Write([]byte("first\r\nsec"))
	_, _ = w.Write([]byte("ond\n\n"))
	if len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("got lines %q, want [first second]", got)
	}
	_, _ = w.Write([]byte(strings.Repeat("a", 17*1024)))
	if len(got) != 3 || len(got[2]) != 17*1024 {
		t.Fatalf("expected long line flush, got %d lines", len(got))
	}
}

func dialMockProcess(t *testing.T, handler func(ctx context.Context, conn *websocket.Conn)) *process {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(maxWorkerdMessageBytes)
		handler(r.Context(), c)
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock ws: %v", err)
	}
	conn.SetReadLimit(maxWorkerdMessageBytes)

	p := &process{
		conn:    conn,
		loaded:  make(map[string]bool),
		pending: make(map[int64]*pendingCall),
		pings:   make(map[int64]chan executors.ExecutorTelemetry),
		doneCh:  make(chan struct{}),
	}
	go p.readLoop()
	t.Cleanup(func() { p.stop() })
	return p
}

func TestProcessChunkingPreservesUTF8Boundaries(t *testing.T) {
	// Place a 4-byte emoji repeatedly so multiple runes straddle 256 KiB boundaries.
	payload := strings.Repeat("🔥界a", (wsChunkSize/7)+200)
	var reassembled string

	p := dialMockProcess(t, func(ctx context.Context, conn *websocket.Conn) {
		var parts []string
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var env struct {
				T  string `json:"t"`
				D  string `json:"d"`
				ID int64  `json:"id"`
			}
			if err := json.Unmarshal(raw, &env); err != nil {
				return
			}
			if env.T == "part" {
				if !utf8.ValidString(env.D) || strings.ContainsRune(env.D, utf8.RuneError) {
					t.Errorf("corrupted UTF-8 in chunk")
				}
				parts = append(parts, env.D)
				continue
			}
			if env.T == "last" {
				parts = append(parts, env.D)
				raw = []byte(strings.Join(parts, ""))
				parts = nil
			}
			var msg struct {
				ID   int64  `json:"id"`
				Code string `json:"code"`
			}
			_ = json.Unmarshal(raw, &msg)
			reassembled = msg.Code
			// Send a large chunked result back to verify O(N) reassembly on readLoop too.
			res, _ := json.Marshal(map[string]any{"t": "result", "id": msg.ID, "result": map[string]string{"echo": msg.Code}})
			half := len(res) / 2
			for half > 0 && !utf8.RuneStart(res[half]) {
				half--
			}
			p1, _ := json.Marshal(chunkFrame{T: "part", D: string(res[:half])})
			p2, _ := json.Marshal(chunkFrame{T: "last", D: string(res[half:])})
			_ = conn.Write(ctx, websocket.MessageText, p1)
			_ = conn.Write(ctx, websocket.MessageText, p2)
			return
		}
	})

	out, err := p.inspect(context.Background(), "k1", payload)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if reassembled != payload {
		t.Fatalf("UTF-8 payload corrupted across chunk boundary (len %d vs %d)", len(reassembled), len(payload))
	}
	var res struct {
		Echo string `json:"echo"`
	}
	if err := json.Unmarshal(out, &res); err != nil || res.Echo != payload {
		t.Fatalf("chunked response mismatch: err=%v, len=%d", err, len(res.Echo))
	}
}

type blockingFileHost struct {
	started   chan struct{}
	cancelled chan struct{}
}

func (h *blockingFileHost) Secret(context.Context, string) (string, bool, error) {
	return "", false, nil
}

func (h *blockingFileHost) File(ctx context.Context, _ protocol.MachineFileRequest) (*protocol.MachineFilePart, error) {
	close(h.started)
	<-ctx.Done()
	close(h.cancelled)
	return nil, ctx.Err()
}

func TestProcessCallCancelPropagatesToHostRPCAndCapsNeedCode(t *testing.T) {
	// 1. Cancelling call(ctx) cancels an in-flight host.File RPC.
	host := &blockingFileHost{started: make(chan struct{}), cancelled: make(chan struct{})}
	p1 := dialMockProcess(t, func(ctx context.Context, conn *websocket.Conn) {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var msg struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(raw, &msg)
		req, _ := json.Marshal(map[string]any{
			"t": "file", "id": msg.ID, "sid": 1,
			"request": protocol.MachineFileRequest{Path: "/tmp/x"},
		})
		_ = conn.Write(ctx, websocket.MessageText, req)
		// Wait until connection closes.
		_, _, _ = conn.Read(ctx)
	})

	callCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := p1.call(callCtx, "k1", "code", protocol.BundleOp{}, protocol.BundleContext{}, host)
		errCh <- err
	}()
	<-host.started
	cancel()
	select {
	case <-host.cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelling call(ctx) did not cancel in-flight host.File RPC")
	}
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("call err = %v, want context.Canceled", err)
	}

	// 2. Repeated needCode replies terminate instead of looping forever.
	p2 := dialMockProcess(t, func(ctx context.Context, conn *websocket.Conn) {
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var msg struct {
				ID int64 `json:"id"`
			}
			_ = json.Unmarshal(raw, &msg)
			reply, _ := json.Marshal(map[string]any{"t": "needCode", "id": msg.ID})
			if err := conn.Write(ctx, websocket.MessageText, reply); err != nil {
				return
			}
		}
	})
	if _, err := p2.call(context.Background(), "k2", "code", protocol.BundleOp{}, protocol.BundleContext{}, nil); err == nil {
		t.Fatal("expected error after exceeding maxNeedCodeRetries")
	}
}
