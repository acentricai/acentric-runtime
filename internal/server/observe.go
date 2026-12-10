package server

// What the API tells of each request it answers ([SRV-038]): every answer says its request's ID
// in X-Request-Id, as a failure's body does in requestId; one who is to wait is told for how
// long in Retry-After; and once a request is answered, Answered is told of it, by its route and
// whose it was, and Report of what the server itself failed at.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Answered is a request the API answered.
type Answered struct {
	Method string
	// Route is the API's route, such as "GET /v1/actors/{actor}"; "health" for what asks
	// whether the server is up, and "other" for what is no route of the API's.
	Route     string
	Status    int
	Duration  time.Duration
	RequestID string
	// By is whose it was: a key's ID, "owner" for the owner's session, or "" for nobody's.
	By string
}

// answer is the ResponseWriter each request is answered through: it keeps what is told of it.
type answer struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	requestID   string
	by          string
	failed      error
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// answerOf is the answer w writes, or nil when it is no request's of this server.
func answerOf(w http.ResponseWriter) *answer {
	for {
		switch got := w.(type) {
		case *answer:
			return got
		case interface{ Unwrap() http.ResponseWriter }:
			w = got.Unwrap()
		default:
			return nil
		}
	}
}

func (a *answer) WriteHeader(code int) {
	if a.wroteHeader {
		return
	}
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		a.ResponseWriter.WriteHeader(code)
		return
	}
	a.status = code
	a.wroteHeader = true
	a.ResponseWriter.WriteHeader(code)
}

func (a *answer) Write(p []byte) (int, error) {
	if !a.wroteHeader {
		a.wroteHeader = true
	}
	return a.ResponseWriter.Write(p)
}

func (a *answer) Flush() {
	if f, ok := a.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (a *answer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := a.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking not supported")
	}
	conn, rw, err := h.Hijack()
	if err == nil && !a.wroteHeader {
		a.status = http.StatusSwitchingProtocols
		a.wroteHeader = true
	}
	return conn, rw, err
}

func (a *answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	a := &answer{ResponseWriter: w, status: http.StatusOK, requestID: newRequestID()}
	w.Header().Set("X-Request-Id", a.requestID)
	defer func() {
		if rec := recover(); rec != nil {
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			a.failed = fmt.Errorf("panic: %v", rec)
			if !a.wroteHeader {
				writeError(a, http.StatusInternalServerError, protocol.ErrInternal, "internal server error", nil)
			}
		}
		if a.failed != nil && s.deps.Report != nil {
			s.deps.Report(a.failed, a.requestID)
		}
		if s.deps.Answered == nil {
			return
		}
		route := r.Pattern
		switch route {
		case "GET /health", "GET /health/live", "GET /v1/health":
			route = "health"
		case "", "/":
			route = "other"
		}
		s.deps.Answered(Answered{
			Method:    r.Method,
			Route:     route,
			Status:    a.status,
			Duration:  time.Since(start),
			RequestID: a.requestID,
			By:        a.by,
		})
	}()
	s.mux.ServeHTTP(a, r)
}

// whose notes whose a request was, for what is told of it.
func whose(w http.ResponseWriter, p protocol.Principal) {
	a := answerOf(w)
	if a == nil {
		return
	}
	switch {
	case p.IsOwner():
		a.by = "owner"
	case p.ID != "":
		a.by = p.ID
	default:
		a.by = string(p.Kind)
	}
}

// waitOf sets Retry-After from what err says to wait, in whole seconds rounded up.
func waitOf(w http.ResponseWriter, err error) {
	var waiter kit.Waiter
	if !errors.As(err, &waiter) {
		return
	}
	if wait := waiter.RetryAfter(); wait > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(math.Ceil(wait.Seconds())), 10))
	}
}

// failedOf notes what the server itself failed at, for Report.
func failedOf(w http.ResponseWriter, err error) {
	if a := answerOf(w); a != nil {
		a.failed = err
	}
}

// requestIDOf is the ID of the request w answers, or "".
func requestIDOf(w http.ResponseWriter) string {
	if a := answerOf(w); a != nil {
		return a.requestID
	}
	return ""
}

// handleReady is whether the server takes requests now: 503, with what keeps it from that,
// while anything does ([SRV-038]).
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	var problems []string
	if s.deps.Ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		problems = s.deps.Ready(ctx)
		cancel()
	}
	if len(problems) > 0 {
		writeJSON(w, http.StatusServiceUnavailable, protocol.Readiness{OK: false, Version: protocol.Version, Problems: problems})
		return
	}
	writeJSON(w, http.StatusOK, protocol.Readiness{OK: true, Version: protocol.Version})
}

// handleLive is whether the process is there, as while it drains or upgrades: what restarts a
// server that died asks this, and what sends it requests asks /health.
func (s *Server) handleLive(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, protocol.Readiness{OK: true, Version: protocol.Version})
}
