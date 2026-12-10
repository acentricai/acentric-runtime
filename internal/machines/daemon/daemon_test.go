package daemon

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"
)

func TestMeasureUTF8TailAndLineCounting(t *testing.T) {
	dir := t.TempDir()

	// Empty file -> 0 bytes, 0 lines.
	empty := filepath.Join(dir, "empty.log")
	_ = os.WriteFile(empty, nil, 0o600)
	if sz, lines, tail := measure(empty, 64); sz != 0 || lines != 0 || tail != "" {
		t.Fatalf("measure(empty) = (%d, %d, %q)", sz, lines, tail)
	}

	// No trailing newline still counts last line; multi-byte UTF-8 tail snaps cleanly to rune boundary.
	p := filepath.Join(dir, "out.log")
	content := "line1\n" + strings.Repeat("🔥", 20) // 6 + 80 = 86 bytes
	_ = os.WriteFile(p, []byte(content), 0o600)
	sz, lines, tail := measure(p, 10)
	if sz != int64(len(content)) || lines != 2 || !utf8.ValidString(tail) || strings.ContainsRune(tail, utf8.RuneError) {
		t.Fatalf("measure(utf8) = (sz=%d, lines=%d, tail=%q)", sz, lines, tail)
	}
}

func TestIsNameExpandHomeAndReplaceProgramDigestCheck(t *testing.T) {
	for _, bad := range []string{"", "-flag", "../etc", "a/b", strings.Repeat("x", 65)} {
		if isName(bad) {
			t.Fatalf("isName(%q) = true, want false", bad)
		}
	}
	if !isName("act_123-ok") {
		t.Fatal("isName(act_123-ok) = false, want true")
	}

	if got := expandHomeIn("/custom/home", "~/sub/file.txt"); got != "/custom/home/sub/file.txt" {
		t.Fatalf("expandHomeIn = %q, want /custom/home/sub/file.txt", got)
	}

	// replaceProgram refuses mismatched SHA-256 without touching the existing binary.
	prog := filepath.Join(t.TempDir(), "acentric-machine")
	_ = os.WriteFile(prog, []byte("old-binary"), 0o755)
	if _, err := replaceProgram(prog, []byte("new-binary"), "0000000000000000"); err == nil {
		t.Fatal("expected SHA-256 mismatch error")
	}
	if raw, _ := os.ReadFile(prog); string(raw) != "old-binary" {
		t.Fatalf("existing binary modified on digest mismatch: %q", string(raw))
	}
}

func TestRefreshMountsRebindsLockAndIPC(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "am-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	stateDir := filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(stateDir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(stateDir, "daemon.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	lockInfo, _ := lf.Stat()
	ipcPath := filepath.Join(base, "i.sock") // keep < 95 chars on macOS
	d := &Daemon{
		opts:     Options{StateDir: stateDir},
		lockPath: lockPath,
		lockFile: lf,
		lockInfo: lockInfo,
		binDir:   filepath.Join(stateDir, "bin"),
		ipcPath:  ipcPath,
	}
	if err := d.startIPC(); err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// Simulate mount swap: retire old lock and socket files and replace with fresh inodes.
	retired := filepath.Join(base, "retired")
	if err := os.MkdirAll(retired, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(lockPath, filepath.Join(retired, "daemon.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(ipcPath, filepath.Join(retired, "i.sock")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	d.refreshMounts()

	// New daemon.lock must now be locked against another opener.
	other, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("expected refreshed daemon.lock to be held exclusively")
	}

	// New ipc.sock must accept connections.
	conn, err := net.Dial("unix", ipcPath)
	if err != nil {
		t.Fatalf("dial rebound ipc.sock: %v", err)
	}
	_ = conn.Close()
}
