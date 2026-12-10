package main

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestReadSettingsOverflowURLIPv6AndStorageBackend(t *testing.T) {
	// 1. Duration overflow values that previously wrapped int64 into valid bounds must be rejected.
	if _, err := readSettings(mapEnv(map[string]string{"ACENTRIC_RETAIN_ARCHIVED": "213505d"})); err == nil {
		t.Fatal("expected ACENTRIC_RETAIN_ARCHIVED=213505d overflow to be rejected")
	}
	if _, err := readSettings(mapEnv(map[string]string{
		"ACENTRIC_CLAUDE":      "on",
		"ACENTRIC_CLAUDE_IDLE": "5124096h",
	})); err == nil {
		t.Fatal("expected ACENTRIC_CLAUDE_IDLE=5124096h overflow to be rejected")
	}

	// 2. Malformed URLs (spaces, newlines, bad port) rejected.
	for _, bad := range []string{"https://example.com foo", "https://example.com\nbar", "https://example.com:99999", "ftp://example.com"} {
		if _, err := readSettings(mapEnv(map[string]string{"ACENTRIC_PUBLIC_URL": bad})); err == nil {
			t.Errorf("expected ACENTRIC_PUBLIC_URL=%q to be rejected", bad)
		}
	}

	// 3. Bracketed IPv6 host does not double-bracket.
	if got := netJoin("[::1]", 4000); got != "[::1]:4000" {
		t.Fatalf("netJoin([::1], 4000) = %q, want [::1]:4000", got)
	}
	if got := netJoin("::1", 4000); got != "[::1]:4000" {
		t.Fatalf("netJoin(::1, 4000) = %q, want [::1]:4000", got)
	}

	// 4. Unknown storage backend rejected instead of silently falling back to sqlite.
	if _, err := readSettings(mapEnv(map[string]string{"ACENTRIC_STORAGE_BACKEND": "mysql"})); err == nil {
		t.Fatal("expected unknown ACENTRIC_STORAGE_BACKEND=mysql to be rejected")
	}
}

func TestLineHandlerJSONNaNNewlinesWithGroupAndSecretRedaction(t *testing.T) {
	// 1. JSON mode handles NaN/+Inf cleanly and redacts protocol.Secret.
	var out, errOut bytes.Buffer
	jlog := newLogger("json", "debug", &out, &errOut)
	jlog = jlog.WithGroup("") // must be a no-op per slog.Handler contract
	jlog.Info("metrics", "nan", math.NaN(), "inf", math.Inf(1), "secret", protocol.NewSecret("raw-secret-xyz"))

	line := strings.TrimSpace(out.String())
	var decoded map[string]any
	if err := json.Unmarshal([]byte(line), &decoded); err != nil {
		t.Fatalf("JSON log invalid: %v (line=%s)", err, line)
	}
	if strings.Contains(line, "raw-secret-xyz") {
		t.Fatalf("JSON log leaked protocol.Secret: %s", line)
	}
	if _, hasDotKey := decoded[".nan"]; hasDotKey {
		t.Fatalf("WithGroup(\"\") prefixed key with dot: %+v", decoded)
	}

	// 2. Text mode keeps records single-line when message contains newlines.
	out.Reset()
	errOut.Reset()
	tlog := newLogger("text", "debug", &out, &errOut)
	tlog.Warn("line1\nline2\r\nline3")
	lines := strings.Split(strings.TrimSuffix(errOut.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected single-line text log, got %d lines: %q", len(lines), errOut.String())
	}
}

func TestBackupArgsAndNestedBackupKeepEntry(t *testing.T) {
	// Unknown flags & extra positional args rejected.
	if _, _, err := parseBackupArgs("backup", []string{"--help"}); err == nil {
		t.Fatal("expected backup --help to fail instead of writing backup to stdout")
	}
	if _, _, err := parseBackupArgs("backup", []string{"-h"}); err == nil {
		t.Fatal("expected backup -h to fail instead of creating file named -h")
	}
	if _, _, err := parseBackupArgs("backup", []string{"--without-keys"}); err == nil {
		t.Fatal("expected backup --without-keys to fail (restore-only flag)")
	}
	if _, _, err := parseBackupArgs("restore", []string{"a.tar", "b.tar"}); err == nil {
		t.Fatal("expected extra positional arg to fail")
	}
	if file, wk, err := parseBackupArgs("restore", []string{"--without-keys", "-"}); err != nil || file != "-" || !wk {
		t.Fatalf("parseBackupArgs(restore --without-keys -) = (%q, %v, %v)", file, wk, err)
	}

	// Direct and nested BackupDir inside Data are preserved; external BackupDir returns "".
	if got := backupKeepEntry("/data", "/data/backups"); got != "backups" {
		t.Fatalf("backupKeepEntry direct = %q, want backups", got)
	}
	if got := backupKeepEntry("/data", "/data/ops/backups"); got != "ops" {
		t.Fatalf("backupKeepEntry nested = %q, want ops", got)
	}
	if got := backupKeepEntry("/data", "/mnt/external/backups"); got != "" {
		t.Fatalf("backupKeepEntry external = %q, want empty", got)
	}
}
