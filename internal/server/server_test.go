package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type stubAuth struct {
	AuthService
	principal protocol.Principal
	signOut   bool
}

func (s *stubAuth) AuthenticateSession(_ context.Context, _ string) (protocol.Principal, error) {
	return s.principal, nil
}
func (s *stubAuth) AuthenticateBearer(_ context.Context, _ string) (protocol.Principal, error) {
	return s.principal, nil
}
func (s *stubAuth) SignOut(_ context.Context, _ protocol.Principal) error {
	s.signOut = true
	return nil
}
func (s *stubAuth) SignIn(_ context.Context, _ protocol.SignInRequest) (protocol.AuthResponse, string, error) {
	return protocol.AuthResponse{}, "tok_123", nil
}

type stubActors struct {
	ActorService
	blobData  []byte
	blobType  string
	replay    []protocol.ActorEvent
	liveCh    chan []byte
	panicBlob bool
}

func (s *stubActors) GetActorBlob(_ context.Context, _ protocol.Principal, _, _ string) ([]byte, string, error) {
	if s.panicBlob {
		panic("boom-in-handler")
	}
	return s.blobData, s.blobType, nil
}

func (s *stubActors) SubscribeEvents(_ context.Context, _ protocol.Principal, _ string, _ int64) ([]protocol.ActorEvent, <-chan []byte, func(), error) {
	return s.replay, s.liveCh, func() {}, nil
}

type stubMachines struct {
	MachineService
	wroteFrom int64
	wrote     bool
}

func (s *stubMachines) WriteMachineFile(_ context.Context, _ protocol.Principal, _, _ string, from int64, data []byte) (protocol.MachineFileWriteResponse, error) {
	s.wrote = true
	s.wroteFrom = from
	return protocol.MachineFileWriteResponse{}, nil
}

func (s *stubMachines) ReadMachineFile(_ context.Context, _ protocol.Principal, _, _ string, _, _ int64) ([]byte, int64, error) {
	return []byte("abc"), 3, nil
}

type nonFlusherWriter struct {
	hdr    http.Header
	code   int
	body   bytes.Buffer
}

func (n *nonFlusherWriter) Header() http.Header         { return n.hdr }
func (n *nonFlusherWriter) WriteHeader(code int)        { n.code = code }
func (n *nonFlusherWriter) Write(p []byte) (int, error) { return n.body.Write(p) }

func TestDecodeJSONLimitsTrailingDataAndNilGuards(t *testing.T) {
	// 1. Nil Auth/Machines deps return clean 500 JSON instead of panicking.
	bare := New(Deps{})
	for _, target := range []string{"/v1/setup", "/v1/sign-in", "/v1/machines/m1/enrol"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(`{}`))
		bare.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s with nil deps = %d, want 500", target, rec.Code)
		}
	}

	// 2. Trailing garbage returns 400; body > maxAuthBodyBytes returns 413 too_large.
	srv := New(Deps{Auth: &stubAuth{principal: protocol.Principal{Kind: protocol.PrincipalOwner}}})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/sign-in", strings.NewReader(`{"email":"a@b.c","password":"p"}{"extra":1}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON status = %d, want 400", rec.Code)
	}

	huge := `{"email":"a@b.c","password":"` + strings.Repeat("x", maxAuthBodyBytes+1024) + `"}`
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/sign-in", strings.NewReader(huge)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize sign-in status = %d, want 413", rec.Code)
	}
	var env protocol.ErrorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.Error.Code != protocol.ErrTooLarge {
		t.Fatalf("oversize sign-in code = %q, want too_large", env.Error.Code)
	}
}

func TestBlobXSSHeadersMachineFileValidationAndCookieCSRF(t *testing.T) {
	auth := &stubAuth{principal: protocol.Principal{Kind: protocol.PrincipalOwner}}
	actors := &stubActors{blobData: []byte("<script>alert(1)</script>"), blobType: "text/html"}
	mach := &stubMachines{}
	var reported error
	var answered []Answered

	srv := New(Deps{
		Auth:     auth,
		Actors:   actors,
		Machines: mach,
		Report:   func(err error, _ string) { reported = err },
		Answered: func(a Answered) { answered = append(answered, a) },
	})

	// 1. Blob download sets anti-XSS headers + Content-Length.
	req := httptest.NewRequest(http.MethodGet, "/v1/actors/act_1/blobs/abc", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("blob status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec.Header().Get("Content-Security-Policy") != "sandbox" ||
		rec.Header().Get("Content-Disposition") != "attachment" {
		t.Fatalf("missing blob security headers: %+v", rec.Header())
	}

	// 2. Machine file write/read reject malformed or negative from/max (never silently truncate).
	for _, url := range []string{
		"/v1/machines/m1/files?path=/tmp/f&from=abc",
		"/v1/machines/m1/files?path=/tmp/f&from=-1",
	} {
		wReq := httptest.NewRequest(http.MethodPut, url, strings.NewReader("data"))
		wReq.Header.Set("Authorization", "Bearer tok")
		wRec := httptest.NewRecorder()
		srv.ServeHTTP(wRec, wReq)
		if wRec.Code != http.StatusBadRequest || mach.wrote {
			t.Fatalf("PUT %s = (%d, wrote=%v), want (400, false)", url, wRec.Code, mach.wrote)
		}
	}
	rReq := httptest.NewRequest(http.MethodGet, "/v1/machines/m1/files?path=/tmp/f&max=-5", nil)
	rReq.Header.Set("Authorization", "Bearer tok")
	rRec := httptest.NewRecorder()
	srv.ServeHTTP(rRec, rReq)
	if rRec.Code != http.StatusBadRequest {
		t.Fatalf("GET negative max = %d, want 400", rRec.Code)
	}

	// 3. Cross-origin cookie mutation is rejected with 403; same-origin succeeds.
	csrfReq := httptest.NewRequest(http.MethodPost, "http://api.example.com/v1/sign-out", nil)
	csrfReq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sess_1"})
	csrfReq.Header.Set("Origin", "http://evil.example.com")
	csrfRec := httptest.NewRecorder()
	srv.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden || auth.signOut {
		t.Fatalf("cross-origin cookie sign-out = (%d, signOut=%v), want (403, false)", csrfRec.Code, auth.signOut)
	}

	okReq := httptest.NewRequest(http.MethodPost, "http://api.example.com/v1/sign-out", nil)
	okReq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sess_1"})
	okReq.Header.Set("Origin", "http://api.example.com")
	okRec := httptest.NewRecorder()
	srv.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusNoContent || !auth.signOut {
		t.Fatalf("same-origin cookie sign-out = (%d, signOut=%v), want (204, true)", okRec.Code, auth.signOut)
	}

	// 4. Multi-hop X-Forwarded-Proto sets Secure cookie & uppercase HTTPS works in serverOf.
	siReq := httptest.NewRequest(http.MethodPost, "http://api.example.com/v1/sign-in", strings.NewReader(`{"email":"a@b.c","password":"p"}`))
	siReq.Header.Set("X-Forwarded-Proto", "HTTPS, http")
	siRec := httptest.NewRecorder()
	srv.ServeHTTP(siRec, siReq)
	cookies := siRec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("expected Secure cookie for multi-hop HTTPS proxy, got %+v", cookies)
	}
	if got := srv.serverOf(siReq); got != "https://api.example.com" {
		t.Fatalf("serverOf(HTTPS, http) = %q, want https://api.example.com", got)
	}

	// 5. Panic in handler is recovered cleanly, reported via Report, and logged via Answered as 500.
	actors.panicBlob = true
	pReq := httptest.NewRequest(http.MethodGet, "/v1/actors/act_1/blobs/abc", nil)
	pReq.Header.Set("Authorization", "Bearer tok")
	pRec := httptest.NewRecorder()
	srv.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusInternalServerError || reported == nil {
		t.Fatalf("panic recovery = (status=%d, reported=%v), want (500, non-nil)", pRec.Code, reported)
	}
	if last := answered[len(answered)-1]; last.Status != http.StatusInternalServerError {
		t.Fatalf("Answered status after panic = %d, want 500", last.Status)
	}
}

func TestSSENonFlusherDetectionDedupeAndEndStreams(t *testing.T) {
	liveCh := make(chan []byte, 4)
	e1 := protocol.ConversationEntry{Seq: 1, Role: "input", Data: json.RawMessage(`{"text":"hi"}`)}
	actors := &stubActors{
		replay: []protocol.ActorEvent{{Type: "message", Entry: &e1}},
		liveCh: liveCh,
	}
	srv := New(Deps{
		Auth:      &stubAuth{principal: protocol.Principal{Kind: protocol.PrincipalOwner}},
		Actors:    actors,
		KeepAlive: 10 * time.Millisecond,
	})

	// 1. Non-flushing ResponseWriter is genuinely detected (not masked by *answer.Flush).
	nf := &nonFlusherWriter{hdr: make(http.Header)}
	req := httptest.NewRequest(http.MethodGet, "/v1/actors/act_1/events", nil)
	req.Header.Set("Authorization", "Bearer tok")
	srv.ServeHTTP(nf, req)
	if nf.code != http.StatusInternalServerError {
		t.Fatalf("non-flusher SSE status = %d, want 500", nf.code)
	}

	// 2. Live duplicate seq=1 is deduped, seq=2 is delivered verbatim, and EndStreams exits cleanly.
	dupRaw, _ := json.Marshal(protocol.ActorEvent{Type: "message", Entry: &e1})
	e2 := protocol.ConversationEntry{Seq: 2, Role: "assistant", Data: json.RawMessage(`{"text":"ok"}`)}
	newRaw, _ := json.Marshal(protocol.ActorEvent{Type: "message", Entry: &e2})
	liveCh <- dupRaw
	liveCh <- newRaw

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r2 := httptest.NewRequest(http.MethodGet, "/v1/actors/act_1/events", nil)
		r2.Header.Set("Authorization", "Bearer tok")
		srv.ServeHTTP(rec, r2)
	}()
	time.Sleep(25 * time.Millisecond)
	srv.EndStreams()
	<-done

	body := rec.Body.String()
	if strings.Count(body, "id: 1\n") != 1 || strings.Count(body, "id: 2\n") != 1 {
		t.Fatalf("unexpected SSE output (dedupe/delivery): %q", body)
	}
}
