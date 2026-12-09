// Package machines_test proves specs/machines/. A test is named after what it proves: an
// endpoint (`POST /v1/sandboxes`), and within it `who may`, a response's status, an error
// (`409 machine_offline`), or a behaviour's title; or, anywhere, a behaviour of the engine, the
// machine program or Boat, by its title.
package machines_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// setupHarnessRuntime is a server with its owner signed in and an account of each fake model
// provider.
func setupHarnessRuntime(t *testing.T) *harness.Runtime {
	t.Helper()
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	for _, a := range []protocol.CreateAccountRequest{
		{Provider: "fake", Name: "fake-default", APIKey: "valid-key"},
		{Provider: "fake-alt", Name: "fake-alt-default", APIKey: "valid-key"},
	} {
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", a, "", nil)
	}
	return rt
}

func mustMarshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func filterEnv(env []string, dropKey string) []string {
	prefix := dropKey + "="
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}
