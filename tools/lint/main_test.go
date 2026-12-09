package main

import "testing"

func TestCoreReadsNoProviderAdapter(t *testing.T) {
	cases := []struct {
		pkg, imp string
		ok       bool
	}{
		{"internal/core", modulePrefix + "internal/protocol", true},
		{"internal/core", modulePrefix + "internal/provider/anthropic", false},
		{"internal/core", modulePrefix + "internal/store", false},
		{"internal/provider/anthropic", modulePrefix + "internal/protocol", true},
		{"internal/provider/anthropic", modulePrefix + "internal/core", true},
		{"internal/provider/anthropic", modulePrefix + "internal/server", false},
	}
	for _, c := range cases {
		reason := checkImportAllowed(c.pkg, false, c.imp)
		if (reason == "") != c.ok {
			t.Errorf("%s importing %s: allowed=%v, want %v (%s)", c.pkg, c.imp, reason == "", c.ok, reason)
		}
	}
}
