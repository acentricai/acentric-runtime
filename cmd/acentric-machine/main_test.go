package main

import (
	"testing"
	"time"
)

func TestDurationFromEnvOverflowAndWhitespace(t *testing.T) {
	t.Setenv("TEST_DUR_MS", " 250 ")
	d, err := durationFromEnv("TEST_DUR_MS")
	if err != nil || d != 250*time.Millisecond {
		t.Fatalf("durationFromEnv(250) = (%v, %v), want (250ms, nil)", d, err)
	}

	for _, bad := range []string{"0", "-10", "abc", "18446744073710", "9223372036855"} {
		t.Setenv("TEST_DUR_MS", bad)
		if _, err := durationFromEnv("TEST_DUR_MS"); err == nil {
			t.Errorf("expected durationFromEnv(%q) to fail", bad)
		}
	}
}

func TestMachineCLIFlagValidationAndHomeGuard(t *testing.T) {
	// Conflicting --background and --foreground rejected.
	if err := connect("/bin/true", false, []string{"--background", "--foreground"}); err == nil {
		t.Fatal("expected error when both --background and --foreground are passed")
	}
	// Bare --background rejected.
	if err := connect("/bin/true", true, []string{"--background"}); err == nil {
		t.Fatal("expected error for bare --background")
	}
	// Extra positional args on enrol and disconnect rejected.
	if err := enrolCmd([]string{"--server", "http://x", "--id", "m1", "--token", "t1", "extra"}); err == nil {
		t.Fatal("expected error for extra positional arg in enrol")
	}
	if err := disconnect([]string{"extra"}); err == nil {
		t.Fatal("expected error for extra positional arg in disconnect")
	}
	// Unset HOME returns an error instead of falling back to "/".
	t.Setenv("HOME", "")
	if h, err := home(); err == nil {
		t.Fatalf("expected error when HOME is unset, got %q", h)
	}
}
