package conformance_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// serverCommand runs acentric-server with args and env, input on its stdin, and gives its exit
// status, stdout and stderr.
func serverCommand(t *testing.T, env []string, input []byte, args ...string) (int, []byte, string) {
	t.Helper()
	cmd := exec.Command(harness.ServerBinaryPath(t), args...)
	cmd.Env = append(filterEnv(os.Environ(), "ACENTRIC_DATABASE_URL"), env...)
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, stdout.Bytes(), stderr.String()
}

// A backup taken beside a server, checked, and put back with no server running; and the
// database compacted.
func TestServerBackupCommandsAndRestore(t *testing.T) {
	harness.Spec(t, "SRV-030")
	key := bytes.Repeat([]byte{0x51}, 32)
	withKey := "ACENTRIC_SECRET_KEY=" + hex.EncodeToString(key)
	_, data, actor, digest := backedUpRuntime(t, key, harness.BackupOptions{Off: true})

	// To stdout, beside the runtime running on the data.
	code, archive, said := serverCommand(t, []string{"ACENTRIC_DATA=" + data, withKey}, nil, "backup", "-")
	if code != 0 || len(archive) == 0 || !strings.Contains(said, "backed up 2 blobs and the database") ||
		!strings.Contains(said, "opens with the key "+keyIDOf(key)+", which is not in it") {
		t.Fatalf("backup -: %d %s", code, said)
	}
	entries := readArchive(t, archive)
	var manifest struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(entries[0].body, &manifest)
	if manifest.Kind != "manual" {
		t.Fatalf("a backup taken so is manual: %s", entries[0].body)
	}
	// To a file: written under a name of its own, and named once whole.
	file := filepath.Join(t.TempDir(), "taken.tar")
	if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + data, withKey}, nil, "backup", file); code != 0 || !strings.Contains(said, " to "+file) {
		t.Fatalf("backup <file>: %d %s", code, said)
	}

	// Checked: with the key it needs, without it, and damaged.
	if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + t.TempDir(), withKey}, nil, "check-backup", file); code != 0 ||
		!strings.Contains(said, "a whole manual backup of "+protocol.Version+", taken ") || !strings.Contains(said, "with 2 blobs") {
		t.Fatalf("check-backup: %d %s", code, said)
	}
	if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + t.TempDir()}, archive, "check-backup", "-"); code != 3 ||
		!strings.Contains(said, "it needs the key "+keyIDOf(key)+", which this server was not given") {
		t.Fatalf("check-backup without the key: %d %s", code, said)
	}
	damagedDB := append([]archiveEntry(nil), entries...)
	damagedDB[1] = archiveEntry{name: "acentric.db", body: append([]byte("x"), entries[1].body[1:]...)}
	damagedBlob := append([]archiveEntry(nil), entries...)
	damagedBlob[2] = archiveEntry{name: entries[2].name, body: []byte("not what it was")}
	newer := append([]archiveEntry(nil), entries...)
	newer[0] = archiveEntry{name: "manifest.json", body: bytes.Replace(entries[0].body, []byte(`"schema": `), []byte(`"schema": 1000`), 1)}
	for _, c := range []struct {
		name  string
		input []byte
		says  string
	}{
		{"no tar", []byte("hello"), "this is no backup of Acentric's"},
		{"no manifest first", writeArchive(t, entries[1:]), "this is no backup of Acentric's"},
		{"a damaged database", writeArchive(t, damagedDB), "is damaged"},
		{"a damaged blob", writeArchive(t, damagedBlob), "of the backup is damaged"},
		{"a blob missing", writeArchive(t, entries[:3]), "the backup does not have 1 of its blobs"},
		{"something else", writeArchive(t, append(append([]archiveEntry(nil), entries...), archiveEntry{name: "../escape", body: []byte("x")})), "which no backup has"},
		{"a newer version's", writeArchive(t, newer), "the backup was taken by a newer version"},
		{"no end", archive[:len(archive)/2], "the backup is not whole"},
	} {
		if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + t.TempDir(), withKey}, c.input, "check-backup"); code != 1 || !strings.Contains(said, c.says) {
			t.Fatalf("check-backup of %s: %d %s", c.name, code, said)
		}
	}

	// Put back: refused without the key it needs, and with a server running on the data.
	restored := t.TempDir()
	if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + restored}, archive, "restore"); code != 1 ||
		!strings.Contains(said, "sealed with the key "+keyIDOf(key)+", which this server was not given") {
		t.Fatalf("restore without the key: %d %s", code, said)
	}
	if left, _ := os.ReadDir(restored); len(left) != 1 || left[0].Name() != "server.lock" {
		t.Fatalf("a refused restore left %v", left)
	}
	if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + restored, withKey}, nil, "restore", file); code != 0 ||
		!strings.Contains(said, "restored the backup of "+protocol.Version+", taken ") || strings.Contains(said, "what was there before") {
		t.Fatalf("restore: %d %s", code, said)
	}
	// Again, over what is there: that is moved aside, but for the backups' own folder.
	if err := os.MkdirAll(filepath.Join(restored, "backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	code, _, said = serverCommand(t, []string{"ACENTRIC_DATA=" + restored, withKey}, archive, "restore", "-")
	if code != 0 || !strings.Contains(said, "what was there before is in "+filepath.Join(restored, "before-restore-")) {
		t.Fatalf("restore over data: %d %s", code, said)
	}
	aside, _ := filepath.Glob(filepath.Join(restored, "before-restore-*", "acentric.db"))
	if _, err := os.Stat(filepath.Join(restored, "backups")); len(aside) != 1 || err != nil {
		t.Fatalf("what was there: %v, the backups' folder: %v", aside, err)
	}
	// Without the key, with --without-keys: all else is put back.
	if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + t.TempDir()}, archive, "restore", "--without-keys"); code != 0 {
		t.Fatalf("restore --without-keys: %d %s", code, said)
	}

	// From a bucket, by its URL, reached as the server reaches its own.
	bucket := harness.NewFakeBucket(t, "AKIARESTORE", "restore-secret")
	bucket.Put("kept", "acentric/taken.tar", archive)
	aws := []string{
		"AWS_ENDPOINT_URL_S3=" + bucket.URL, "AWS_REGION=us-east-1",
		"AWS_ACCESS_KEY_ID=AKIARESTORE", "AWS_SECRET_ACCESS_KEY=restore-secret",
		"AWS_CONFIG_FILE=" + filepath.Join(restored, "none"), "AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(restored, "none"),
	}
	if code, _, said := serverCommand(t, append([]string{"ACENTRIC_DATA=" + t.TempDir(), withKey}, aws...), nil, "check-backup", "s3://kept/acentric/taken.tar"); code != 0 {
		t.Fatalf("check-backup from a bucket: %d %s", code, said)
	}
	if code, _, said := serverCommand(t, append([]string{"ACENTRIC_DATA=" + t.TempDir(), withKey}, aws...), nil, "check-backup", "s3://kept/acentric/gone.tar"); code != 1 || !strings.Contains(said, "NoSuchKey") {
		t.Fatalf("check-backup of what is not in the bucket: %d %s", code, said)
	}

	// What was put back is the data it was: the owner signs in, and the blob is there.
	back := harness.StartWithOptions(t, harness.RuntimeOptions{
		DBPath: filepath.Join(restored, "acentric.db"), BlobDir: filepath.Join(restored, "blobs"), MasterKey: key,
	})
	if r := back.DoJSON(t, back.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{Email: "backups@example.com", Password: "strong-password-1"}, "", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("sign in on what was put back: %d", r.StatusCode)
	}
	if r, blob := back.GetRaw(t, back.Client, "/v1/actors/"+actor+"/blobs/"+digest, ""); r.StatusCode != http.StatusOK || string(blob) != "precious-blob-data" {
		t.Fatalf("the blob put back: %d %q", r.StatusCode, blob)
	}

	// Compacted with no server running; refused while one is, as a restore is.
	if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + restored}, nil, "compact"); code != 0 || !strings.Contains(said, "compacted the database from ") {
		t.Fatalf("compact: %d %s", code, said)
	}
	if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + t.TempDir()}, nil, "compact"); code != 1 || !strings.Contains(said, "there is no database in") {
		t.Fatalf("compact of nothing: %d %s", code, said)
	}
	addr := freeAddr(t)
	running := t.TempDir()
	p := runServerAt(t, "http://"+addr, running, []string{"ACENTRIC_WORKERD_BIN=" + fakeWorkerd(t)}, "serve", "--addr="+addr, "--data-dir="+running)
	p.healthy(t, 20*time.Second)
	for _, args := range [][]string{{"restore", file}, {"compact"}} {
		if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + running, withKey}, nil, args...); code != 1 || !strings.Contains(said, "a server is running on "+running) {
			t.Fatalf("%v with a server running: %d %s", args, code, said)
		}
	}

	// A server whose database is in Postgres has Postgres's own tools for that.
	for _, args := range [][]string{{"backup", "-"}, {"restore", file}, {"compact"}} {
		if code, _, said := serverCommand(t, []string{"ACENTRIC_DATA=" + t.TempDir(), "ACENTRIC_DATABASE_URL=postgres://localhost/none"}, nil, args...); code != 1 || !strings.Contains(said, "Postgres's own tools") {
			t.Fatalf("%v with Postgres: %d %s", args, code, said)
		}
	}
	pg := harness.Start(t)
	pg.SetupOwner(t, "pg@example.com", "strong-password-1")
	if code, body := errorOf(t, pg, http.MethodGet, "/v1/backups/settings", nil); code != http.StatusServiceUnavailable ||
		(os.Getenv("ACENTRIC_TEST_STORE") == "postgres" && !strings.Contains(body.Message, "Postgres")) {
		t.Fatalf("backups of a server without them: %d %+v", code, body)
	}
}

// A database a new version changes is backed up first, while the port says the server is
// upgrading; a backup that fails keeps it as it was.
func TestUpgradeBacksUpFirstAndHoldsThePort(t *testing.T) {
	harness.Spec(t, "SRV-039")

	// The port, held.
	addr := freeAddr(t)
	release, err := harness.HoldPort(addr, "9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) (*http.Response, map[string]any) {
		resp, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp, body
	}
	if resp, body := get("/health/live"); resp.StatusCode != http.StatusOK || body["ok"] != true || body["version"] != "9.9.9" || body["upgrading"] != true {
		t.Fatalf("/health/live while upgrading: %d %v", resp.StatusCode, body)
	}
	for _, path := range []string{"/health", "/v1/health"} {
		if resp, body := get(path); resp.StatusCode != http.StatusServiceUnavailable || body["ok"] != false || body["upgrading"] != true || resp.Header.Get("Retry-After") != "30" {
			t.Fatalf("%s while upgrading: %d %v", path, resp.StatusCode, body)
		}
	}
	resp, body := get("/v1/agents")
	failure, _ := body["error"].(map[string]any)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "30" || failure["code"] != "unavailable" ||
		failure["message"] != "The server is upgrading its database to 9.9.9, and answers once it has" || failure["requestId"] == "" {
		t.Fatalf("the API while upgrading: %d %v", resp.StatusCode, body)
	}
	release()
	if _, err := http.Get("http://" + addr + "/health/live"); err == nil {
		t.Fatal("the port is still held")
	}

	// A server on a database of the version before backs it up first, then upgrades it.
	data := t.TempDir()
	harness.MakeOlderDatabase(t, filepath.Join(data, "acentric.db"))
	workerd := fakeWorkerd(t)
	serve := func(env ...string) *serverProcess {
		addr := freeAddr(t)
		return runServerAt(t, "http://"+addr, data, append([]string{"ACENTRIC_WORKERD_BIN=" + workerd}, env...), "serve", "--addr="+addr, "--data-dir="+data)
	}
	// A backup that fails keeps the database as it was, and the server from starting.
	blocked := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	failed := serve("ACENTRIC_BACKUP_DIR="+blocked).ended(t, 20*time.Second)
	if !strings.Contains(failed, "the backup before this version changes the database failed, so it was not changed") {
		t.Fatalf("a failed backup before upgrading:\n%s", failed)
	}
	// Two before an upgrade are kept at most, however many of each kind are.
	if err := os.MkdirAll(filepath.Join(data, "backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	older := []string{"acentric-2026-01-01T00-00-00Z-before-upgrade-0.1.0.tar", "acentric-2026-02-01T00-00-00Z-before-upgrade-0.2.0.tar"}
	for _, name := range older {
		if err := os.WriteFile(filepath.Join(data, "backups", name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := serve()
	p.healthy(t, 20*time.Second)
	printed := p.printed()
	if !strings.Contains(printed, "upgrading the database to "+protocol.Version+": the server answers once it has") ||
		!strings.Contains(printed, "this version changes the database: backing it up first, to "+filepath.Join(data, "backups")) {
		t.Fatalf("the server does not say it upgrades:\n%s", printed)
	}
	found, _ := os.ReadDir(filepath.Join(data, "backups"))
	if len(found) != 2 || found[0].Name() != older[1] || !backupName.MatchString(found[1].Name()) {
		t.Fatalf("the backups before upgrading: %v", found)
	}
	_ = p.cmd.Process.Signal(os.Interrupt)
	<-p.exited

	// Of this version already, it is backed up no more.
	again := serve()
	again.healthy(t, 20*time.Second)
	if strings.Contains(again.printed(), "upgrading the database") {
		t.Fatalf("a database of this version upgraded again:\n%s", again.printed())
	}
	if found, _ := os.ReadDir(filepath.Join(data, "backups")); len(found) != 2 {
		t.Fatalf("backed up again: %v", found)
	}
	_ = again.cmd.Process.Signal(os.Interrupt)
	<-again.exited

	// With backups off, none is taken.
	off := t.TempDir()
	harness.MakeOlderDatabase(t, filepath.Join(off, "acentric.db"))
	addr = freeAddr(t)
	q := runServerAt(t, "http://"+addr, off, []string{"ACENTRIC_WORKERD_BIN=" + workerd, "ACENTRIC_BACKUP_EVERY=off"}, "serve", "--addr="+addr, "--data-dir="+off)
	q.healthy(t, 20*time.Second)
	if _, err := os.Stat(filepath.Join(off, "backups")); !os.IsNotExist(err) || strings.Contains(q.printed(), "backing it up first") {
		t.Fatalf("backed up with backups off: %v\n%s", err, q.printed())
	}
}

// A server is not started on a database a newer version changed, nor does it change it.
func TestServerRefusesADatabaseOfANewerVersion(t *testing.T) {
	harness.Spec(t, "SRV-040")
	workerd := fakeWorkerd(t)
	serve := func(data string, env ...string) string {
		addr := freeAddr(t)
		return runServerAt(t, "http://"+addr, data, append([]string{"ACENTRIC_WORKERD_BIN=" + workerd}, env...),
			"serve", "--addr="+addr, "--data-dir="+data).ended(t, 20*time.Second)
	}

	data := t.TempDir()
	harness.MakeNewerDatabase(t, filepath.Join(data, "acentric.db"))
	said := serve(data)
	if !strings.Contains(said, "it was made by a newer version") || !strings.Contains(said, "the database is at schema ") {
		t.Fatalf("a server on a newer SQLite database:\n%s", said)
	}
	// It took no backup before an upgrade: it is not one.
	if left, _ := filepath.Glob(filepath.Join(data, "backups", "*")); len(left) > 0 {
		t.Fatalf("a backup was taken of a newer database: %v", left)
	}
	// And it is refused again, as it was left.
	if again := serve(data); !strings.Contains(again, "it was made by a newer version") {
		t.Fatalf("a newer SQLite database the second time:\n%s", again)
	}

	dsn, ok := harness.StartEphemeralPostgres(t)
	if !ok {
		t.Log("no Postgres here: the SQLite database alone was checked")
		return
	}
	harness.MakeNewerPostgres(t, dsn)
	said = serve(t.TempDir(), "ACENTRIC_STORAGE_BACKEND=postgres", "ACENTRIC_DATABASE_URL="+dsn)
	if !strings.Contains(said, "it was made by a newer version") {
		t.Fatalf("a server on a newer Postgres database:\n%s", said)
	}
}

// [SRV-030] A database the server makes gives back what is removed from it as it goes, without
// `compact` first.
func TestANewDatabaseGivesBackWhatIsRemoved(t *testing.T) {
	if mode := harness.SQLiteAutoVacuum(t, filepath.Join(t.TempDir(), "acentric.db")); mode != 2 {
		t.Fatalf("a new database's auto_vacuum is %d, not incremental (2)", mode)
	}
}
