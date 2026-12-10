package main

import (
	"strings"
	"testing"
)

func TestEnforcePRMode(t *testing.T) {
	cases := []struct {
		name  string
		mode  string
		files []string
		ok    bool
	}{
		{"refactor allows internal and tools", "refactor", []string{"internal/engine/actors.go", "tools/lint/main.go"}, true},
		{"refactor forbids specs", "refactor", []string{"internal/engine/actors.go", "specs/actors.md"}, false},
		{"refactor forbids conformance", "refactor", []string{"internal/engine/actors.go", "conformance/actors_test.go"}, false},

		{"fix allows internal plus conformance", "fix", []string{"internal/engine/actors.go", "conformance/actors_test.go"}, true},
		{"fix forbids internal without conformance", "fix", []string{"internal/engine/actors.go"}, false},
		{"fix forbids specs", "fix", []string{"specs/actors.md", "conformance/actors_test.go"}, false},

		{"spec requires specs change", "spec", []string{"specs/actors.md", "internal/engine/actors.go"}, true},
		{"spec rejects missing specs change", "spec", []string{"internal/engine/actors.go"}, false},

		{"chore allows docs and tooling", "chore", []string{"README.md", "tools/ci/main.go", ".github/workflows/pr.yml"}, true},
		{"chore forbids internal", "chore", []string{"docs/pr-policy.md", "internal/kit/errors.go"}, false},
		{"chore forbids specs", "chore", []string{"specs/actors.md"}, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := enforcePRMode(c.mode, c.files)
			if (err == nil) != c.ok {
				t.Errorf("enforcePRMode(%q, %v) err=%v, want ok=%v", c.mode, c.files, err, c.ok)
			}
		})
	}
}

func TestPRModeLineRegex(t *testing.T) {
	cases := []struct {
		body string
		want string
	}{
		{"Mode: refactor\n\n## What & Why", "refactor"},
		{"- mode: `fix`", "fix"},
		{"  MODE : spec  ", "spec"},
		{"Mode: chore", "chore"},
		{"Mode: invalid", ""},
		{"no mode line here", ""},
	}
	for _, c := range cases {
		m := prModeLineRe.FindStringSubmatch(c.body)
		got := ""
		if len(m) == 2 {
			got = strings.ToLower(m[1])
		}
		if got != c.want {
			t.Errorf("prModeLineRe(%q) = %q, want %q", c.body, got, c.want)
		}
	}
}

func TestValidateReleaseArgs(t *testing.T) {
	cases := []struct {
		name    string
		channel string
		version string
		outDir  string
		ok      bool
	}{
		{"valid nightly", "nightly", "v1.2.3-rc.1+abc", "dist", true},
		{"valid prod", "prod", "1.0.0", "build/out", true},
		{"invalid channel", "beta", "1.0.0", "dist", false},
		{"empty version", "prod", "", "dist", false},
		{"ldflags injection version", "prod", "1.0 -extldflags=-static", "dist", false},
		{"unsafe out dot", "prod", "1.0.0", ".", false},
		{"unsafe out parent", "prod", "1.0.0", "..", false},
		{"unsafe out root", "prod", "1.0.0", "/", false},
		{"empty out", "prod", "1.0.0", "   ", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateReleaseArgs(c.channel, c.version, c.outDir)
			if (err == nil) != c.ok {
				t.Errorf("validateReleaseArgs(%q, %q, %q) err=%v, want ok=%v", c.channel, c.version, c.outDir, err, c.ok)
			}
		})
	}
}

func TestClassifyLayerAndParseClauses(t *testing.T) {
	layers := map[string]string{
		"README.md":                   "root",
		"internal/engine/actors.go":   "internal/engine",
		"internal/store/doc.go":       "internal/store",
		"internal/store/sqlite/db.go": "internal/store/sqlite",
		"cmd/acentric-server/main.go": "cmd/acentric-server",
		"tools/README.md":             "tools",
		"tools/ci/main.go":            "tools/ci",
		"conformance/actors_test.go":  "conformance",
		"specs/actors.md":             "specs",
	}
	for path, want := range layers {
		if got := classifyLayer(path); got != want {
			t.Errorf("classifyLayer(%q) = %q, want %q", path, got, want)
		}
	}

	md := "# Title\n- `[ACT-001]` Create actor\n  - [ACT-002] Indented clause\n```\n- [ACT-999] Fenced example\n```\n| [ACT-003] Table clause |\n"
	clauses := parseClauses("specs/actors.md", md)
	if len(clauses) != 3 {
		t.Fatalf("expected 3 clauses, got %d: %+v", len(clauses), clauses)
	}
	if clauses[0].ID != "ACT-001" || clauses[1].ID != "ACT-002" || clauses[2].ID != "ACT-003" {
		t.Errorf("unexpected clause IDs: %+v", clauses)
	}
}
