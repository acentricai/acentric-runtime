package machines_test

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
)

// A daemon reaches an engine whose certificate is of an authority the system does not trust
// once SSL_CERT_FILE names that authority, on every system.
func TestMachineTrustsTheAuthoritiesOfSSLCertFile(t *testing.T) {
	t.Run("It trusts what its system trusts, and `SSL_CERT_FILE`", func(t *testing.T) {
		engine := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"the token is not this machine's"}}`))
		}))
		t.Cleanup(engine.Close)
		authority := filepath.Join(t.TempDir(), "authority.pem")
		block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: engine.Certificate().Raw})
		if err := os.WriteFile(authority, block, 0o600); err != nil {
			t.Fatal(err)
		}
		enrol := func(env ...string) string {
			cmd := exec.Command(harness.MachineBinaryPath(t), "enrol", "--state-dir", t.TempDir(),
				"--server", engine.URL, "--id", "mch_trust", "--token", "a-token")
			cmd.Env = append(filterEnv(os.Environ(), "SSL_CERT_FILE"), env...)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("enrolled with a token the engine refused:\n%s", out)
			}
			return string(out)
		}
		if said := enrol(); !strings.Contains(said, "certificate") {
			t.Fatalf("without SSL_CERT_FILE, the engine's certificate is not trusted, and it says so:\n%s", said)
		}
		if said := enrol("SSL_CERT_FILE=" + authority); strings.Contains(said, "certificate") || !strings.Contains(said, "401") && !strings.Contains(said, "not this machine's") {
			t.Fatalf("with SSL_CERT_FILE, the engine is reached and answers:\n%s", said)
		}
	})
}
