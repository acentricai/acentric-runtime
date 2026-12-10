package daemon

import (
	"os"
	"path/filepath"
	"strings"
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
