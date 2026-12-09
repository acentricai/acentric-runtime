package daemon

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"os"
	"strings"
	"time"
)

// engineClient is how the daemon reaches its engine: over HTTPS checked against the
// authorities the system trusts and, with SSL_CERT_FILE, those of that file as well, on every
// system: for an organisation's own authority, or one installed nowhere (machines/daemon.md).
func engineClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if file := strings.TrimSpace(os.Getenv("SSL_CERT_FILE")); file != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if pem, err := os.ReadFile(file); err == nil && pool.AppendCertsFromPEM(pem) {
			transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		}
	}
	return &http.Client{Transport: transport, Timeout: timeout}
}
