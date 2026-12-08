package main

import "testing"

func TestCoreMayReadTheProviderModuleRoot(t *testing.T) {
	cases := []struct {
		pkg, imp string
		ok       bool
	}{
		{"internal/core", modulePrefix + "internal/provider", true},
		{"internal/core", modulePrefix + "internal/provider/anthropic", false},
		{"internal/core", modulePrefix + "internal/store", false},
		{"internal/provider", modulePrefix + "internal/protocol", true},
		{"internal/provider", modulePrefix + "internal/core", false},
		{"internal/provider/anthropic", modulePrefix + "internal/provider", true},
		{"internal/provider/anthropic", modulePrefix + "internal/core", true},
	}
	for _, c := range cases {
		reason := checkImportAllowed(c.pkg, false, c.imp)
		if (reason == "") != c.ok {
			t.Errorf("%s importing %s: allowed=%v, want %v (%s)", c.pkg, c.imp, reason == "", c.ok, reason)
		}
	}
}
