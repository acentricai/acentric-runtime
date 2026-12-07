package conformance_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestHealthEndpoint(t *testing.T) {
	harness.Spec(t, "PROTO-001")
	rt := harness.Start(t)

	var body protocol.HealthResponse
	resp := rt.GetJSON(t, "/v1/health", &body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("expected application/json Content-Type, got %q", ct)
	}
	if !body.OK {
		t.Fatalf("expected ok=true, got false")
	}
	if body.Version == "" || body.Channel == "" {
		t.Fatalf("expected non-empty version and channel, got %+v", body)
	}
}

func TestNotFoundErrorEnvelope(t *testing.T) {
	harness.Spec(t, "PROTO-002")
	rt := harness.Start(t)

	var env protocol.ErrorEnvelope
	resp := rt.GetJSON(t, "/v1/does-not-exist", &env)

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 Not Found, got %d", resp.StatusCode)
	}
	if env.Error.Code != protocol.ErrNotFound {
		t.Fatalf("expected error code %q, got %q", protocol.ErrNotFound, env.Error.Code)
	}
	if env.Error.Message == "" {
		t.Fatalf("expected non-empty error message")
	}
}

func TestSecretRedactionInvariant(t *testing.T) {
	harness.Spec(t, "PROTO-003")

	const raw = "sk-super-secret-token-12345"
	sec := protocol.NewSecret(raw)

	if sec.Expose() != raw {
		t.Fatalf("Expose() did not return original value")
	}

	// Formatting paths
	for name, rendered := range map[string]string{
		"String":   sec.String(),
		"GoString": fmt.Sprintf("%#v", sec),
		"Printf":   fmt.Sprintf("%s %v", sec, sec),
	} {
		if strings.Contains(rendered, raw) {
			t.Fatalf("%s leaked raw secret: %q", name, rendered)
		}
		if !strings.Contains(rendered, "[REDACTED]") {
			t.Fatalf("%s did not render [REDACTED]: %q", name, rendered)
		}
	}

	// JSON marshaling
	b, err := json.Marshal(struct {
		Token protocol.Secret `json:"token"`
	}{Token: sec})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(b), raw) || !strings.Contains(string(b), "[REDACTED]") {
		t.Fatalf("JSON marshaling leaked or failed to redact: %s", string(b))
	}

	// Structured slog logging
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	logger.Info("testing secret logging", "secret", sec)
	if strings.Contains(logBuf.String(), raw) || !strings.Contains(logBuf.String(), "[REDACTED]") {
		t.Fatalf("slog output leaked or failed to redact: %s", logBuf.String())
	}
}
