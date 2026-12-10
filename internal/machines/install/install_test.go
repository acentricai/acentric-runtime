package install

import (
	"strings"
	"testing"
)

func TestInstallScriptValidation(t *testing.T) {
	s, ok := Script("https://engine.example.com:8443/")
	if !ok || !strings.Contains(s, "https://engine.example.com:8443") || strings.Contains(s, serverMark) {
		t.Fatalf("unexpected Script output (ok=%v)", ok)
	}
	for _, bad := range []string{
		"",
		"ftp://example.com",
		"https://example.com'; rm -rf / #",
		"https://example.com/$(whoami)",
		"https://example.com\nwhoami",
	} {
		if _, ok := Script(bad); ok {
			t.Fatalf("Script(%q) succeeded, want rejected", bad)
		}
	}
}
