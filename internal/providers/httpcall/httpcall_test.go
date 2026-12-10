package httpcall

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

func TestEventsParsingCRLFMultiLineAndErrors(t *testing.T) {
	stream := "event: msg\r\ndata: {\"a\":1}\r\n\r\n" +
		"data: {\"multi\":\n" +
		"data: \"ok\"}\n\n" +
		"data: [DONE]\n\n" +
		"data: 123\n\n" +
		"data:{\"trailing\":true}"

	evs, err := Events([]byte(stream), "Test")
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(evs) != 3 {
		t.Fatalf("got %d events, want 3: %+v", len(evs), evs)
	}
	if evs[0]["a"] != float64(1) || evs[1]["multi"] != "ok" || evs[2]["trailing"] != true {
		t.Fatalf("unexpected events: %+v", evs)
	}

	// Non-JSON data line returns retryable ProviderError.
	_, err = Events([]byte("data: {broken\n\n"), "Test")
	var pErr *providers.ProviderError
	if !errors.As(err, &pErr) || !pErr.Retryable {
		t.Fatalf("expected retryable ProviderError, got %v", err)
	}
}

func TestRetryAfterShownAndStreamIdleTimeout(t *testing.T) {
	h := http.Header{}
	h.Set("retry-after-ms", "250.6")
	if got := RetryAfter(h); got != 251 {
		t.Fatalf("RetryAfter(ms) = %d, want 251", got)
	}
	h = http.Header{}
	h.Set("retry-after", "3")
	if got := RetryAfter(h); got != 3000 {
		t.Fatalf("RetryAfter(sec) = %d, want 3000", got)
	}

	// Shown preserves valid UTF-8 when truncating around byte 500.
	longUTF8 := strings.Repeat("界", 200) // 600 bytes
	shown := Shown([]byte(longUTF8))
	if len(shown) > 500 || !utf8.ValidString(shown) {
		t.Fatalf("Shown produced invalid or oversized string (len=%d, valid=%v)", len(shown), utf8.ValidString(shown))
	}

	// StreamIdle cancels a quiet stream cleanly with FailureNetwork.
	prev := SetStreamIdle(40 * time.Millisecond)
	defer SetStreamIdle(prev)

	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			_, _ = w.Write([]byte("data: {\"ok\":1}\n\n"))
			f.Flush()
		}
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(block)
		srv.Close()
	}()

	_, err := Post(context.Background(), srv.Client(), Request{
		Label: "Test", URL: srv.URL, Body: map[string]any{}, Streamed: true,
	})
	var pErr *providers.ProviderError
	if !errors.As(err, &pErr) || pErr.Kind != protocol.FailureNetwork || !pErr.Retryable {
		t.Fatalf("expected retryable network ProviderError on quiet stream, got %v", err)
	}

	// readLimited rejects payloads above limit with errTooLarge.
	if _, err := readLimited(strings.NewReader("0123456789"), 5); !errors.Is(err, errTooLarge) {
		t.Fatalf("readLimited err = %v, want errTooLarge", err)
	}
}
