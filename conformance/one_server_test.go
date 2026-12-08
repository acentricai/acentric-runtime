package conformance_test

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
)

// serverProcess is acentric-server run as a program, with what it printed.
type serverProcess struct {
	cmd    *exec.Cmd
	url    string
	data   string
	mu     sync.Mutex
	out    bytes.Buffer
	exited chan struct{}
	err    error
}

func (p *serverProcess) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.Write(b)
}

func (p *serverProcess) printed() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()
}

// fakeWorkerd is a program by workerd's name: these servers deploy nothing, and never start it.
func fakeWorkerd(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "workerd")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func runServer(t *testing.T, env []string, args ...string) *serverProcess {
	t.Helper()
	addr := freeAddr(t)
	data := t.TempDir()
	return runServerAt(t, "http://"+addr, data, env, append([]string{"serve", "--addr=" + addr, "--data-dir=" + data}, args...)...)
}

// runServerAt runs acentric-server with args alone, reached at url, keeping its data in data.
func runServerAt(t *testing.T, url, data string, env []string, args ...string) *serverProcess {
	t.Helper()
	p := &serverProcess{url: url, data: data, exited: make(chan struct{})}
	p.cmd = exec.Command(harness.ServerBinaryPath(t), args...)
	p.cmd.Env = append(filterEnv(filterEnv(os.Environ(), "ACENTRIC_DATABASE_URL"), "ACENTRIC_WORKERD_BIN"), env...)
	p.cmd.Stdout = p
	p.cmd.Stderr = p
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.err = p.cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.exited
	})
	return p
}

// healthy waits for the server to answer, and fails if it ends first.
func (p *serverProcess) healthy(t *testing.T, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		select {
		case <-p.exited:
			t.Fatalf("the server ended (%v) before it answered:\n%s", p.err, p.printed())
		default:
		}
		resp, err := http.Get(p.url + "/v1/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the server did not answer within %s:\n%s", within, p.printed())
}

// ended waits for the server to end, and fails if it does not.
func (p *serverProcess) ended(t *testing.T, within time.Duration) string {
	t.Helper()
	select {
	case <-p.exited:
		if p.err == nil {
			t.Fatalf("expected the server to fail, it ended well:\n%s", p.printed())
		}
		return p.printed()
	case <-time.After(within):
		t.Fatalf("expected the server to end within %s:\n%s", within, p.printed())
		return ""
	}
}

func (p *serverProcess) answers() bool {
	resp, err := http.Get(p.url + "/v1/health")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// A server runs agents' code in workerd: it is named, or found on PATH, and a server without it
// does not start.
func TestServerRefusesToStartWithoutWorkerd(t *testing.T) {
	harness.Spec(t, "SRV-035")

	missing := filepath.Join(t.TempDir(), "workerd")
	out := runServer(t, nil, "--workerd-bin="+missing).ended(t, 30*time.Second)
	if !strings.Contains(out, "workerd") || !strings.Contains(out, missing) {
		t.Fatalf("expected the server to say workerd is not there, got:\n%s", out)
	}

	notAProgram := filepath.Join(t.TempDir(), "workerd")
	if err := os.WriteFile(notAProgram, []byte("not a program"), 0o644); err != nil {
		t.Fatal(err)
	}
	out = runServer(t, []string{"ACENTRIC_WORKERD_BIN=" + notAProgram}).ended(t, 30*time.Second)
	if !strings.Contains(out, "not a program") {
		t.Fatalf("expected the server to say that is not a program, got:\n%s", out)
	}

	// Found on PATH when it is not named.
	workerd := fakeWorkerd(t)
	runServer(t, []string{"PATH=" + filepath.Dir(workerd) + string(os.PathListSeparator) + os.Getenv("PATH")}).healthy(t, 30*time.Second)
	out = runServer(t, []string{"PATH=" + t.TempDir()}).ended(t, 30*time.Second)
	if !strings.Contains(out, "no workerd on PATH") {
		t.Fatalf("expected the server to say there is no workerd on PATH, got:\n%s", out)
	}
}

// One server runs against a database: a second waits for it to stop, and what would change the
// database under it (reseal) is refused while it runs.
func TestOnlyOneServerRunsAgainstAPostgresDatabase(t *testing.T) {
	harness.Spec(t, "SRV-034")

	dsn, ok := harness.StartEphemeralPostgres(t)
	if !ok {
		t.Skip("local postgres binaries not available and ACENTRIC_TEST_POSTGRES_URL not set")
	}
	workerd := fakeWorkerd(t)
	args := []string{"--storage-backend=postgres", "--database-url=" + dsn, "--workerd-bin=" + workerd}

	first := runServer(t, nil, args...)
	first.healthy(t, 30*time.Second)

	// Reseal waits for no one: the server holds the database.
	reseal := exec.Command(harness.ServerBinaryPath(t), "reseal", "--storage-backend=postgres", "--database-url="+dsn, "--data-dir="+t.TempDir())
	reseal.Env = append(os.Environ(), "ACENTRIC_SECRET_KEY="+strings.Repeat("ab", 32))
	out, err := reseal.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "another acentric-server is running against this database") {
		t.Fatalf("expected reseal to be refused while a server runs, got %v:\n%s", err, out)
	}

	// A second server waits, and does not answer, while the first runs.
	second := runServer(t, nil, args...)
	time.Sleep(3 * time.Second)
	if second.answers() {
		t.Fatalf("a second server answered while the first held the database:\n%s", second.printed())
	}
	select {
	case <-second.exited:
		t.Fatalf("the second server ended (%v) instead of waiting:\n%s", second.err, second.printed())
	default:
	}
	if _, err := os.Stat(filepath.Join(second.data, "first-admin-key")); err == nil {
		t.Fatalf("the second server made a key while it waited")
	}

	// Once the first stops, the second runs.
	if err := first.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first.exited:
	case <-time.After(20 * time.Second):
		t.Fatalf("the first server did not stop:\n%s", first.printed())
	}
	second.healthy(t, 30*time.Second)

	// A third, while the second runs, is refused once it has waited as long as it was told to.
	third := runServer(t, []string{"ACENTRIC_DATABASE_WAIT=2s"}, args...)
	out2 := third.ended(t, 30*time.Second)
	if !strings.Contains(out2, "another acentric-server is running against this database") {
		t.Fatalf("expected the third server to be refused, got:\n%s", out2)
	}
}

// A server whose hold on its database is lost takes it again; when another server took it
// meanwhile, it stops, and the other runs.
func TestServerThatLosesItsDatabaseStops(t *testing.T) {
	harness.Spec(t, "SRV-034")

	dsn, ok := harness.StartEphemeralPostgres(t)
	if !ok {
		t.Skip("local postgres binaries not available and ACENTRIC_TEST_POSTGRES_URL not set")
	}
	workerd := fakeWorkerd(t)
	// Each server's connections are named, so that what the test cuts is the first's.
	named := func(name string) []string {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return []string{"--storage-backend=postgres", "--database-url=" + dsn + sep + "application_name=" + name, "--workerd-bin=" + workerd}
	}
	const cut = `SELECT count(pg_terminate_backend(l.pid)) FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.locktype = 'advisory' AND l.objid = 72748574 AND l.granted AND a.application_name = 'first'`

	first := runServer(t, nil, named("first")...)
	first.healthy(t, 30*time.Second)

	// Its connection is cut, and no other server waits: it takes the database again.
	if got := harness.PostgresQuery(t, dsn, cut); got != "1" {
		t.Fatalf("expected the server's lock to be held on one connection, got %q", got)
	}
	deadline := time.Now().Add(30 * time.Second)
	for harness.PostgresQuery(t, dsn, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND objid = 72748574 AND granted`) != "1" {
		if time.Now().After(deadline) {
			t.Fatalf("the server did not take its database again:\n%s", first.printed())
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !first.answers() {
		t.Fatalf("the server stopped answering once it took its database again:\n%s", first.printed())
	}

	// Cut again while another server waits for it: the other takes it, and the first stops.
	// The second asks for the database each second once it has connected to it; the first
	// takes it again two seconds after it finds it gone, which it does within ten. Should the
	// first take it again all the same, as on a runner too loaded to keep to time, its lock is
	// cut again.
	second := runServer(t, []string{"ACENTRIC_DATABASE_WAIT=90s"}, named("second")...)
	deadline = time.Now().Add(30 * time.Second)
	for harness.PostgresQuery(t, dsn, `SELECT count(*) FROM pg_stat_activity WHERE application_name = 'second'`) == "0" {
		if time.Now().After(deadline) {
			t.Fatalf("the second server did not connect to the database:\n%s", second.printed())
		}
		time.Sleep(100 * time.Millisecond)
	}
	var out string
	for round := 1; out == ""; round++ {
		if round > 4 {
			t.Fatalf("the first server did not stop after %d cuts:\n%s\nthe second:\n%s", round-1, first.printed(), second.printed())
		}
		time.Sleep(1500 * time.Millisecond)
		harness.PostgresQuery(t, dsn, cut)
		select {
		case <-first.exited:
			out = first.printed()
		case <-time.After(20 * time.Second):
		}
	}
	if first.err == nil || !strings.Contains(out, "no longer this server's") {
		t.Fatalf("expected the first server to say why it stopped (%v), got:\n%s", first.err, out)
	}
	second.healthy(t, 30*time.Second)
}

// How many actors are in a turn at once is a whole number from 1 to 10000: anything else is
// refused, and the server does not start.
func TestServerMaxTurnsSetting(t *testing.T) {
	harness.Spec(t, "HAR-032")

	workerd := fakeWorkerd(t)
	for _, bad := range []string{"0", "10001", "many", "tcp://10.0.0.1:4000"} {
		out := runServer(t, []string{"ACENTRIC_MAX_TURNS=" + bad}, "--workerd-bin="+workerd).ended(t, 30*time.Second)
		if !strings.Contains(out, "ACENTRIC_MAX_TURNS is a whole number from 1 to 10000, and is "+bad) {
			t.Fatalf("expected ACENTRIC_MAX_TURNS=%s to be refused, got:\n%s", bad, out)
		}
	}
	runServer(t, []string{"ACENTRIC_MAX_TURNS=2"}, "--workerd-bin="+workerd).healthy(t, 30*time.Second)
	runServer(t, nil, "--workerd-bin="+workerd, "--max-turns=10000").healthy(t, 30*time.Second)
	if out := runServer(t, nil, "--workerd-bin="+workerd, "--max-turns=0").ended(t, 30*time.Second); !strings.Contains(out, "--max-turns is a whole number from 1 to 10000, and is 0") {
		t.Fatalf("expected --max-turns=0 to be refused, got:\n%s", out)
	}
}
