package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModularDAGRules(t *testing.T) {
	cases := []struct {
		name   string
		pkg    string
		isTest bool
		imp    string
		ok     bool
	}{
		// protocol: leaf layer, stdlib only
		{"protocol stdlib", "internal/protocol", false, "encoding/json", true},
		{"protocol forbids kit", "internal/protocol", false, modulePrefix + "internal/kit", false},
		{"protocol forbids third-party", "internal/protocol", false, "golang.org/x/crypto/argon2", false},

		// kit: shared kernel (protocol + pure stdlib only)
		{"kit allows protocol", "internal/kit", false, modulePrefix + "internal/protocol", true},
		{"kit forbids third-party", "internal/kit", false, "golang.org/x/crypto/argon2", false},
		{"kit forbids core", "internal/kit", false, modulePrefix + "internal/core", false},
		{"kit forbids engine", "internal/kit", false, modulePrefix + "internal/engine", false},
		{"kit forbids providers", "internal/kit", false, modulePrefix + "internal/providers", false},
		{"kit forbids net/http", "internal/kit", false, "net/http", false},
		{"kit forbids database/sql", "internal/kit", false, "database/sql", false},
		{"kit forbids os/exec", "internal/kit", false, "os/exec", false},
		{"kit test allows net/http", "internal/kit", true, "net/http", true},

		// independent vertical modules: protocol + kit + self only
		{"providers root allows kit", "internal/providers", false, modulePrefix + "internal/kit", true},
		{"providers root allows protocol", "internal/providers", false, modulePrefix + "internal/protocol", true},
		{"providers root forbids net/http", "internal/providers", false, "net/http", false},
		{"providers subadapter allows providers root", "internal/providers/anthropic", false, modulePrefix + "internal/providers", true},
		{"providers subadapter allows net/http", "internal/providers/anthropic", false, "net/http", true},
		{"providers subadapter forbids core", "internal/providers/anthropic", false, modulePrefix + "internal/core", false},
		{"providers subadapter forbids engine", "internal/providers/anthropic", false, modulePrefix + "internal/engine", false},
		{"providers subadapter forbids machines", "internal/providers/anthropic", false, modulePrefix + "internal/machines", false},
		{"providers subadapter forbids store", "internal/providers/anthropic", false, modulePrefix + "internal/store/sqlstore", false},
		{"machines root forbids os/exec", "internal/machines", false, "os/exec", false},
		{"machines daemon allows os/exec", "internal/machines/daemon", false, "os/exec", true},
		{"machines forbids agents", "internal/machines", false, modulePrefix + "internal/agents", false},
		{"auth forbids providers", "internal/auth", false, modulePrefix + "internal/providers", false},
		{"auth allows kit", "internal/auth", false, modulePrefix + "internal/kit", true},
		{"executors workerd allows os/exec", "internal/executors/workerd", false, "os/exec", true},
		{"executors root forbids os/exec", "internal/executors", false, "os/exec", false},

		// substrate adapters (blob, bus): protocol + kit + self only (no core!)
		{"blob allows kit", "internal/blob", false, modulePrefix + "internal/kit", true},
		{"blob forbids core", "internal/blob", false, modulePrefix + "internal/core", false},
		{"bus allows kit", "internal/bus", false, modulePrefix + "internal/kit", true},
		{"bus forbids core", "internal/bus", false, modulePrefix + "internal/core", false},
		{"bus forbids blob", "internal/bus", false, modulePrefix + "internal/blob", false},

		// engine: central engine may import module root contracts, never concrete sub-adapters or store/server
		{"engine allows protocol", "internal/engine", false, modulePrefix + "internal/protocol", true},
		{"engine allows kit", "internal/engine", false, modulePrefix + "internal/kit", true},
		{"engine allows providers root", "internal/engine", false, modulePrefix + "internal/providers", true},
		{"engine allows machines root", "internal/engine", false, modulePrefix + "internal/machines", true},
		{"engine allows executors root", "internal/engine", false, modulePrefix + "internal/executors", true},
		{"engine forbids providers subadapter", "internal/engine", false, modulePrefix + "internal/providers/anthropic", false},
		{"engine forbids machines subadapter", "internal/engine", false, modulePrefix + "internal/machines/sandbox", false},
		{"engine forbids store", "internal/engine", false, modulePrefix + "internal/store/sqlstore", false},
		{"engine forbids server", "internal/engine", false, modulePrefix + "internal/server", false},
		{"engine forbids core", "internal/engine", false, modulePrefix + "internal/core", false},
		{"engine forbids net/http", "internal/engine/turns", false, "net/http", false},

		// store: implements module root Store interfaces, never server or concrete provider adapters
		{"store allows kit", "internal/store/sqlstore", false, modulePrefix + "internal/kit", true},
		{"store allows auth root", "internal/store/sqlstore", false, modulePrefix + "internal/auth", true},
		{"store allows providers root", "internal/store/sqlstore", false, modulePrefix + "internal/providers", true},
		{"store allows engine", "internal/store/sqlstore", false, modulePrefix + "internal/engine", true},
		{"store forbids providers subadapter", "internal/store/sqlstore", false, modulePrefix + "internal/providers/anthropic", false},
		{"store forbids server", "internal/store/sqlstore", false, modulePrefix + "internal/server", false},
		{"store forbids retired core", "internal/store/sqlstore", false, modulePrefix + "internal/core", false},

		// server: depends on module root contracts and engine, never concrete sub-adapters or store
		{"server allows kit", "internal/server", false, modulePrefix + "internal/kit", true},
		{"server allows auth root", "internal/server", false, modulePrefix + "internal/auth", true},
		{"server allows engine", "internal/server", false, modulePrefix + "internal/engine", true},
		{"server forbids store", "internal/server", false, modulePrefix + "internal/store/sqlite", false},
		{"server forbids providers subadapter", "internal/server", false, modulePrefix + "internal/providers/openai", false},
		{"server forbids retired core", "internal/server", false, modulePrefix + "internal/core", false},

		// runtime: composition root allowed to wire everything
		{"runtime allows store", "internal/runtime", false, modulePrefix + "internal/store/sqlite", true},
		{"runtime allows providers subadapter", "internal/runtime", false, modulePrefix + "internal/providers/anthropic", true},
		{"runtime allows engine", "internal/runtime", false, modulePrefix + "internal/engine", true},
		{"runtime allows server", "internal/runtime", false, modulePrefix + "internal/server", true},

		// ops (independent module) & backups (sqlite backup/upgrade layer)
		{"ops allows kit", "internal/ops", false, modulePrefix + "internal/kit", true},
		{"ops forbids core", "internal/ops", false, modulePrefix + "internal/core", false},
		{"ops forbids engine", "internal/ops", false, modulePrefix + "internal/engine", false},
		{"ops forbids server", "internal/ops", false, modulePrefix + "internal/server", false},
		{"ops forbids machines", "internal/ops", false, modulePrefix + "internal/machines", false},
		{"backups allows kit", "internal/backups", false, modulePrefix + "internal/kit", true},
		{"backups allows sqlite", "internal/backups", false, modulePrefix + "internal/store/sqlite", true},
		{"backups forbids core", "internal/backups", false, modulePrefix + "internal/core", false},
		{"backups forbids engine", "internal/backups", false, modulePrefix + "internal/engine", false},

		// retired internal/core layer cannot be resurrected
		{"retired core forbids protocol", "internal/core", false, modulePrefix + "internal/protocol", false},
		{"retired core forbids kit", "internal/core", false, modulePrefix + "internal/kit", false},

		// unregistered internal layer fails closed
		{"unregistered layer fails closed", "internal/rogue", false, "strings", false},
		{"unregistered layer forbids protocol", "internal/rogue", false, modulePrefix + "internal/protocol", false},

		// conformance black-box boundary
		{"conformance root allows protocol", "conformance", true, modulePrefix + "internal/protocol", true},
		{"conformance root allows harness", "conformance", true, modulePrefix + "conformance/harness", true},
		{"conformance root forbids engine", "conformance", true, modulePrefix + "internal/engine", false},
		{"conformance subpkg forbids kit", "conformance/machines", true, modulePrefix + "internal/kit", false},
		{"conformance harness allows engine", "conformance/harness", false, modulePrefix + "internal/engine", true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reason := checkImportAllowed(c.pkg, c.isTest, c.imp)
			if (reason == "") != c.ok {
				t.Errorf("%s importing %s: allowed=%v, want %v (reason=%q)", c.pkg, c.imp, reason == "", c.ok, reason)
			}
		})
	}
}

func TestCheckFileHygiene(t *testing.T) {
	src := `package sample

import (
	"fmt"
	stdlog "log"
	goos "os"
)

func bad() {
	goos.Exit(1)
	fmt.Println("hi")
	stdlog.Fatalln("boom")
	stdlog.Panicf("oops %d", 1)
	_ = fmt.Sprintf("allowed")
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "internal/sample/bad.go", src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := checkFileHygiene(fset, "internal/sample/bad.go", file)
	if len(got) != 4 {
		t.Fatalf("expected 4 hygiene violations, got %d: %v", len(got), got)
	}

	// Local variable named log without importing stdlib "log" must not false-positive.
	cleanSrc := `package sample

type logger struct{}
func (logger) Print(string) {}
func ok() {
	var log logger
	log.Print("local logger method is fine")
}
`
	cleanFile, err := parser.ParseFile(fset, "internal/sample/ok.go", cleanSrc, 0)
	if err != nil {
		t.Fatalf("parse clean: %v", err)
	}
	if got := checkFileHygiene(fset, "internal/sample/ok.go", cleanFile); len(got) != 0 {
		t.Fatalf("expected 0 violations for local var, got %v", got)
	}
}

func TestCheckSpecTraceability(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "specs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "conformance"), 0o755); err != nil {
		t.Fatal(err)
	}

	specMD := "# Area\n- [AREA-001] First clause\n  - [AREA-002] Indented clause\n```md\n- [AREA-001] Duplicate inside fence must be ignored\n```\n- [AREA-001] Real duplicate\n"
	if err := os.WriteFile(filepath.Join(root, "specs", "area.md"), []byte(specMD), 0o644); err != nil {
		t.Fatal(err)
	}
	testGo := "package conf\nfunc f() {\n\tharness.Spec(t, \"AREA-001\")\n\tharness.Spec(t, \"AREA-002\")\n\tharness.Spec(t, \"AREA-999\")\n}\n"
	if err := os.WriteFile(filepath.Join(root, "conformance", "area_test.go"), []byte(testGo), 0o644); err != nil {
		t.Fatal(err)
	}

	violations, summary, err := checkSpecTraceability(root)
	if err != nil {
		t.Fatalf("checkSpecTraceability: %v", err)
	}
	if summary != "specs: 2/2 clauses covered by conformance" {
		t.Fatalf("unexpected summary %q", summary)
	}
	if len(violations) != 2 {
		t.Fatalf("expected 2 violations (duplicate + unknown), got %v", violations)
	}
	joined := strings.Join(violations, "\n")
	if !strings.Contains(joined, "duplicate spec clause ID AREA-001") {
		t.Errorf("missing duplicate violation in %q", joined)
	}
	if !strings.Contains(joined, `unknown spec clause "AREA-999"`) {
		t.Errorf("missing unknown clause violation in %q", joined)
	}
}
