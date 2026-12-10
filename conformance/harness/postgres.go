package harness

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/machines/sandbox"
	"github.com/acentricai/acentric-runtime/internal/store/postgres"
)

// BoatBootAssets returns the embedded Boat template boot script and systemd unit
// so conformance tests can verify byte-for-byte parity with deploy/sandbox/*.
func BoatBootAssets() (bootScript, systemdUnit string) {
	return sandbox.BoatBootScript, sandbox.BoatSystemdUnit
}

// OpenPostgresProbe opens and immediately closes a PostgreSQL store against dsn.
// Useful for testing DSN error handling and concurrent migration safety.
func OpenPostgresProbe(ctx context.Context, dsn string) error {
	s, err := postgres.Open(ctx, dsn)
	if err != nil {
		return err
	}
	return s.Close()
}

// StartEphemeralPostgres returns a live PostgreSQL DSN for conformance testing.
// If ACENTRIC_TEST_POSTGRES_URL is set, it is returned directly. Otherwise it locates
// local initdb/postgres binaries (PATH, Homebrew, or Debian/Ubuntu /usr/lib/postgresql/*/bin),
// initializes an isolated cluster in a temp directory on a random loopback port, and
// stops/cleans it automatically on t.Cleanup.
func StartEphemeralPostgres(t *testing.T) (string, bool) {
	t.Helper()
	if envDSN := strings.TrimSpace(os.Getenv("ACENTRIC_TEST_POSTGRES_URL")); envDSN != "" {
		return envDSN, true
	}
	if os.Geteuid() == 0 {
		// PostgreSQL refuses to run initdb/postgres as root.
		return "", false
	}

	initdbBin, postgresBin := findPostgresBinaries()
	if initdbBin == "" || postgresBin == "" {
		return "", false
	}

	dataDir := filepath.Join(t.TempDir(), "pgdata")
	// Keep Unix socket path short (<104 chars on macOS).
	sockDir, err := os.MkdirTemp("", "pgsock-*")
	if err != nil {
		t.Fatalf("create postgres socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	initCmd := exec.Command(initdbBin, "-D", dataDir, "-U", "postgres", "--auth=trust", "--no-sync", "-E", "UTF8")
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("initdb failed: %v\n%s", err, string(out))
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate ephemeral port for postgres: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	var pgLogs bytes.Buffer
	pgCmd := exec.Command(
		postgresBin,
		"-D", dataDir,
		"-k", sockDir,
		"-h", "127.0.0.1",
		"-p", strconv.Itoa(port),
		"-c", "fsync=off",
		"-c", "synchronous_commit=off",
		"-c", "full_page_writes=off",
		"-c", "max_connections=50",
	)
	pgCmd.Stdout = &pgLogs
	pgCmd.Stderr = &pgLogs
	if err := pgCmd.Start(); err != nil {
		t.Fatalf("start postgres: %v", err)
	}

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- pgCmd.Wait()
	}()

	t.Cleanup(func() {
		if pgCmd.Process != nil {
			_ = pgCmd.Process.Signal(syscall.SIGINT)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			if pgCmd.Process != nil {
				_ = pgCmd.Process.Kill()
			}
			<-doneCh
		}
	})

	dsn := fmt.Sprintf("postgres://postgres@127.0.0.1:%d/postgres?sslmode=disable", port)
	deadline := time.Now().Add(15 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case exitErr := <-doneCh:
			t.Fatalf("ephemeral postgres exited prematurely (%v):\n%s", exitErr, pgLogs.String())
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := OpenPostgresProbe(ctx, dsn)
		cancel()
		if err == nil {
			return dsn, true
		}
		lastErr = err
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("ephemeral postgres did not become ready (%v):\n%s", lastErr, pgLogs.String())
	return "", false
}

func findPostgresBinaries() (string, string) {
	if initdb, err := exec.LookPath("initdb"); err == nil {
		if pg, err := exec.LookPath("postgres"); err == nil {
			return initdb, pg
		}
	}
	candidates := []string{
		"/opt/homebrew/bin",
		"/usr/local/bin",
	}
	for _, pattern := range []string{
		"/opt/homebrew/opt/postgresql@*/bin",
		"/usr/local/opt/postgresql@*/bin",
		"/usr/lib/postgresql/*/bin",
	} {
		matches, _ := filepath.Glob(pattern)
		sort.Sort(sort.Reverse(sort.StringSlice(matches)))
		candidates = append(candidates, matches...)
	}
	for _, dir := range candidates {
		initdb := filepath.Join(dir, "initdb")
		pg := filepath.Join(dir, "postgres")
		if isExecutableFile(initdb) && isExecutableFile(pg) {
			return initdb, pg
		}
	}
	return "", ""
}

func isExecutableFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && (fi.Mode()&0o111) != 0
}

// PostgresQuery runs one SQL statement against dsn with psql (found beside the server's
// programs, or on PATH), and gives what it printed: unaligned, without headers.
func PostgresQuery(t *testing.T, dsn, query string) string {
	t.Helper()
	psql, err := exec.LookPath("psql")
	if err != nil {
		_, pg := findPostgresBinaries()
		psql = filepath.Join(filepath.Dir(pg), "psql")
		if pg == "" || !isExecutableFile(psql) {
			t.Skip("psql is not available")
		}
	}
	out, err := exec.Command(psql, "--no-psqlrc", "-At", "-v", "ON_ERROR_STOP=1", "-d", dsn, "-c", query).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %q: %v\n%s", query, err, out)
	}
	return strings.TrimSpace(string(out))
}
