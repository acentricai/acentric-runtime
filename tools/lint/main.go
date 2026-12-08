// Command lint enforces Acentric's architectural laws, hygiene rules, and spec traceability.
// It runs purely via the Go standard library in under a second so agents, humans, and CI
// share one fast, zero-dependency static gate.
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const modulePrefix = "github.com/acentricai/acentric-runtime/"

var (
	// Matches stable spec clause IDs in markdown headings or bullets: `[PROTO-001]`.
	// Specifically matches backticked or bracketed IDs starting at word boundaries.
	specClauseDeclRe = regexp.MustCompile(`(?m)^(?:#{1,6}\s+|-\s+|\|\s*)` + "`?" + `\[([A-Z]{2,8}-\d{3})\]` + "`?")
	specTestRefRe    = regexp.MustCompile(`\bSpec\s*\([^,]+,\s*"([A-Z]{2,8}-\d{3})"`)
)

// CoreForbiddenStdlib lists stdlib packages that internal/core must never import so
// domain logic stays strictly interface-driven and decoupled from transport/storage/OS.
var coreForbiddenStdlib = map[string]string{
	"database/sql": "internal/core must use the Store interface, never database/sql directly",
	"net/http":     "internal/core must stay transport-agnostic (move HTTP code to internal/server)",
	"os/exec":      "internal/core must not spawn subprocesses directly (use Executor or Machine interfaces)",
}

// providerRules is the root of the provider module: the properties and rules of every provider,
// which core reads.
const providerRules = "internal/provider"

var adapterLayers = map[string]bool{
	"store":    true,
	"blob":     true,
	"bus":      true,
	"provider": true,
	"machine":  true,
	"executor": true,
}

func main() {
	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "lint: %v\n", err)
		os.Exit(1)
	}

	var violations []string

	v, err := checkGoRules(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lint: go rules: %v\n", err)
		os.Exit(1)
	}
	violations = append(violations, v...)

	sv, summary, err := checkSpecTraceability(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lint: spec check: %v\n", err)
		os.Exit(1)
	}
	violations = append(violations, sv...)

	if len(violations) > 0 {
		sort.Strings(violations)
		fmt.Fprintf(os.Stderr, "acentric-lint failed with %d violation(s):\n", len(violations))
		for _, msg := range violations {
			fmt.Fprintf(os.Stderr, "  - %s\n", msg)
		}
		os.Exit(1)
	}

	fmt.Printf("acentric-lint: OK (%s)\n", summary)
}

func checkGoRules(root string) ([]string, error) {
	var violations []string
	fset := token.NewFileSet()

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "dist" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		isTest := strings.HasSuffix(rel, "_test.go")

		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}

		pkgDir := filepath.ToSlash(filepath.Dir(rel))

		// 1. Package dependency DAG rules.
		for _, imp := range file.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if reason := checkImportAllowed(pkgDir, isTest, impPath); reason != "" {
				pos := fset.Position(imp.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: forbidden import %q (%s)", rel, pos.Line, impPath, reason))
			}
		}

		// 2. AST hygiene rules for production internal/ code.
		if strings.HasPrefix(pkgDir, "internal/") && !isTest {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				pos := fset.Position(call.Pos())
				switch {
				case ident.Name == "os" && sel.Sel.Name == "Exit":
					violations = append(violations, fmt.Sprintf("%s:%d: os.Exit is forbidden in internal/ packages; return an error instead", rel, pos.Line))
				case ident.Name == "fmt" && (sel.Sel.Name == "Print" || sel.Sel.Name == "Println" || sel.Sel.Name == "Printf"):
					violations = append(violations, fmt.Sprintf("%s:%d: fmt.%s is forbidden in internal/ packages; use log/slog", rel, pos.Line, sel.Sel.Name))
				case ident.Name == "log" && (sel.Sel.Name == "Print" || sel.Sel.Name == "Println" || sel.Sel.Name == "Printf" || sel.Sel.Name == "Fatal" || sel.Sel.Name == "Fatalf"):
					violations = append(violations, fmt.Sprintf("%s:%d: log.%s is forbidden in internal/ packages; use log/slog", rel, pos.Line, sel.Sel.Name))
				}
				return true
			})
		}

		return nil
	})

	return violations, err
}

func checkImportAllowed(pkgDir string, isTest bool, impPath string) string {
	internalTarget := ""
	if strings.HasPrefix(impPath, modulePrefix) {
		internalTarget = strings.TrimPrefix(impPath, modulePrefix)
	}

	// Rule A: conformance suites (outside conformance/harness) must stay strictly black-box.
	if strings.HasPrefix(pkgDir, "conformance") && pkgDir != "conformance/harness" && !strings.HasPrefix(pkgDir, "conformance/harness/") {
		if internalTarget != "" {
			if internalTarget != "internal/protocol" &&
				!strings.HasPrefix(internalTarget, "internal/protocol/") &&
				internalTarget != "conformance/harness" &&
				!strings.HasPrefix(internalTarget, "conformance/harness/") {
				return "conformance tests must stay black-box: only internal/protocol and conformance/harness are allowed"
			}
		}
		return ""
	}

	// Non-internal packages (cmd/, tools/, conformance/harness) are wiring/tooling layers.
	if !strings.HasPrefix(pkgDir, "internal/") {
		return ""
	}

	layer := internalLayer(pkgDir)

	switch layer {
	case "protocol":
		if internalTarget != "" && internalLayer(internalTarget) != "protocol" {
			return "internal/protocol is the leaf contract layer and cannot import other internal packages"
		}
	case "core":
		if !isTest {
			if reason, banned := coreForbiddenStdlib[impPath]; banned {
				return reason
			}
		}
		if internalTarget != "" {
			targetLayer := internalLayer(internalTarget)
			// The provider module's root holds only what providers are known to do, as data and
			// rules, and imports nothing but protocol: core reads it, never an adapter of it.
			if internalTarget == providerRules {
				return ""
			}
			if targetLayer != "protocol" && targetLayer != "core" {
				return fmt.Sprintf("internal/core cannot import concrete layer %q; define an interface in internal/core", targetLayer)
			}
		}
	case "server":
		if internalTarget != "" {
			targetLayer := internalLayer(internalTarget)
			if targetLayer != "protocol" && targetLayer != "core" && targetLayer != "server" {
				return fmt.Sprintf("internal/server cannot import concrete adapter %q directly; inject via interfaces in cmd/", targetLayer)
			}
		}
	default:
		if pkgDir == providerRules && internalTarget != "" && internalLayer(internalTarget) != "protocol" {
			return "internal/provider holds what providers are known to do, and can import only internal/protocol"
		}
		if adapterLayers[layer] && internalTarget != "" {
			targetLayer := internalLayer(internalTarget)
			if targetLayer != "protocol" && targetLayer != "core" && targetLayer != layer {
				return fmt.Sprintf("adapter internal/%s cannot import %q; communicate through internal/core interfaces", layer, targetLayer)
			}
		}
	}

	return ""
}

func internalLayer(relPkg string) string {
	if !strings.HasPrefix(relPkg, "internal/") {
		return ""
	}
	rest := strings.TrimPrefix(relPkg, "internal/")
	if idx := strings.IndexByte(rest, '/'); idx >= 0 {
		return rest[:idx]
	}
	return rest
}

func checkSpecTraceability(root string) ([]string, string, error) {
	var violations []string
	defined := map[string]string{} // clauseID -> file

	specsDir := filepath.Join(root, "specs")
	if _, err := os.Stat(specsDir); err == nil {
		err = filepath.WalkDir(specsDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".md") || d.Name() == "README.md" {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			inFence := false
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "```") {
					inFence = !inFence
					continue
				}
				if inFence {
					continue
				}
				for _, m := range specClauseDeclRe.FindAllStringSubmatch(line, -1) {
					id := m[1]
					if prev, dup := defined[id]; dup {
						violations = append(violations, fmt.Sprintf("%s: duplicate spec clause ID %s (already defined in %s)", rel, id, prev))
					} else {
						defined[id] = rel
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, "", err
		}
	}

	covered := map[string]bool{}
	confDir := filepath.Join(root, "conformance")
	if _, err := os.Stat(confDir); err == nil {
		err = filepath.WalkDir(confDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			for _, m := range specTestRefRe.FindAllSubmatch(data, -1) {
				id := string(m[1])
				if _, ok := defined[id]; !ok {
					violations = append(violations, fmt.Sprintf("%s: references unknown spec clause %q (not found in specs/*.md)", rel, id))
				} else {
					covered[id] = true
				}
			}
			return nil
		})
		if err != nil {
			return nil, "", err
		}
	}

	summary := fmt.Sprintf("specs: %d/%d clauses covered by conformance", len(covered), len(defined))
	return violations, summary, nil
}
