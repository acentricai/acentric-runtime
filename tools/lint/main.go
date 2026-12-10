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

// domainForbiddenStdlib lists stdlib packages that pure domain layers (kit, engine,
// and domain root packages of vertical modules) must never import so domain logic stays
// interface-driven and decoupled from storage, HTTP transport, and subprocess execution.
var domainForbiddenStdlib = map[string]string{
	"database/sql": "domain packages must use a Store interface, never database/sql directly",
	"net/http":     "domain packages must stay transport-agnostic (keep HTTP in internal/server or adapter subpackages)",
	"os/exec":      "domain packages must not spawn subprocesses directly (keep exec in adapter subpackages)",
}

// independentModules are self-contained vertical modules. Each module (root and subpackages)
// may import ONLY internal/protocol, internal/kit, and itself — never another module,
// never engine, never store/blob/bus, and never server/runtime.
var independentModules = map[string]bool{
	"auth":      true,
	"mcp":       true,
	"search":    true,
	"executors": true,
	"providers": true,
	"machines":  true,
	"agents":    true,
	"ops":       true,
}

// domainRootPackages lists module root packages whose domain logic must stay free of
// database/sql, net/http, and os/exec (adapter subpackages may perform network/process I/O).
var domainRootPackages = map[string]bool{
	"internal/kit":       true,
	"internal/auth":      true,
	"internal/agents":    true,
	"internal/executors": true,
	"internal/providers": true,
	"internal/machines":  true,
}

// substrateAdapters implement low-level kit substrate interfaces (BlobStore, EventBus).
// They may import ONLY internal/protocol, internal/kit, and themselves.
var substrateAdapters = map[string]bool{
	"blob": true,
	"bus":  true,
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

		pkgDir := filepath.ToSlash(filepath.Dir(rel))
		checkHygiene := strings.HasPrefix(pkgDir, "internal/") && !isTest
		parseMode := parser.ImportsOnly
		if checkHygiene {
			parseMode = 0
		}

		file, err := parser.ParseFile(fset, path, nil, parseMode)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}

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
		if checkHygiene {
			violations = append(violations, checkFileHygiene(fset, rel, file)...)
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
	if (pkgDir == "conformance" || strings.HasPrefix(pkgDir, "conformance/")) && pkgDir != "conformance/harness" && !strings.HasPrefix(pkgDir, "conformance/harness/") {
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

	// Enforce stdlib purity for domain root packages and the entire engine layer.
	if !isTest && (domainRootPackages[pkgDir] || layer == "engine") {
		if reason, banned := domainForbiddenStdlib[impPath]; banned {
			return reason
		}
	}

	switch layer {
	case "protocol":
		if internalTarget != "" {
			if internalLayer(internalTarget) != "protocol" {
				return "internal/protocol is the leaf contract layer and cannot import other internal packages"
			}
			return ""
		}
		if isThirdPartyImport(impPath) {
			return "internal/protocol is the leaf contract layer and may import Go stdlib only"
		}

	case "kit":
		if internalTarget != "" {
			targetLayer := internalLayer(internalTarget)
			if targetLayer != "protocol" && targetLayer != "kit" {
				return fmt.Sprintf("internal/kit is the shared kernel and cannot import %q; only internal/protocol is allowed", targetLayer)
			}
			return ""
		}
		if isThirdPartyImport(impPath) {
			return "internal/kit is the shared kernel and may import Go stdlib and internal/protocol only"
		}

	case "engine":
		if internalTarget != "" {
			targetLayer := internalLayer(internalTarget)
			if targetLayer == "protocol" || targetLayer == "kit" || targetLayer == "engine" {
				return ""
			}
			if independentModules[targetLayer] && isModuleRoot(internalTarget) {
				return ""
			}
			return fmt.Sprintf("internal/engine cannot import %q; depend only on internal/protocol, internal/kit, or module root contract packages", internalTarget)
		}

	case "core":
		return "internal/core has been retired; use internal/engine, internal/kit, or an independent module"

	case "store":
		if internalTarget != "" {
			targetLayer := internalLayer(internalTarget)
			if targetLayer == "protocol" || targetLayer == "kit" || targetLayer == "store" || targetLayer == "engine" {
				return ""
			}
			if independentModules[targetLayer] && isModuleRoot(internalTarget) {
				return ""
			}
			return fmt.Sprintf("internal/store cannot import %q; implement module root Store interfaces only", internalTarget)
		}

	case "backups":
		if internalTarget != "" {
			targetLayer := internalLayer(internalTarget)
			if targetLayer == "protocol" || targetLayer == "kit" || targetLayer == "backups" || targetLayer == "ops" || targetLayer == "store" {
				return ""
			}
			return fmt.Sprintf("internal/backups cannot import %q; only protocol, kit, ops, and store are allowed", internalTarget)
		}

	case "server":
		if internalTarget != "" {
			targetLayer := internalLayer(internalTarget)
			if targetLayer == "protocol" || targetLayer == "kit" || targetLayer == "server" || targetLayer == "engine" {
				return ""
			}
			if independentModules[targetLayer] && isModuleRoot(internalTarget) {
				return ""
			}
			return fmt.Sprintf("internal/server cannot import concrete adapter %q directly; depend on module root interfaces and wire in internal/runtime or cmd/", internalTarget)
		}

	case "runtime":
		// internal/runtime is the composition root that wires modules, stores, engine, and server.
		return ""

	default:
		switch {
		case independentModules[layer]:
			if internalTarget != "" {
				targetLayer := internalLayer(internalTarget)
				if targetLayer != "protocol" && targetLayer != "kit" && targetLayer != layer {
					return fmt.Sprintf("independent module internal/%s cannot import %q; only internal/protocol, internal/kit, and internal/%s are allowed", layer, internalTarget, layer)
				}
			}
		case substrateAdapters[layer]:
			if internalTarget != "" {
				targetLayer := internalLayer(internalTarget)
				if targetLayer != "protocol" && targetLayer != "kit" && targetLayer != layer {
					return fmt.Sprintf("substrate adapter internal/%s cannot import %q; only internal/protocol, internal/kit, and internal/%s are allowed", layer, internalTarget, layer)
				}
			}
		default:
			return fmt.Sprintf("unregistered internal layer %q; register its architectural boundary in tools/lint/main.go", layer)
		}
	}

	return ""
}

func checkFileHygiene(fset *token.FileSet, rel string, file *ast.File) []string {
	// Resolve local identifier names (including aliases) for watched stdlib packages.
	watched := map[string]string{} // localIdent -> stdlib import path
	for _, imp := range file.Imports {
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if impPath != "os" && impPath != "fmt" && impPath != "log" {
			continue
		}
		localName := impPath
		if imp.Name != nil {
			if imp.Name.Name == "_" || imp.Name.Name == "." {
				continue
			}
			localName = imp.Name.Name
		}
		watched[localName] = impPath
	}
	if len(watched) == 0 {
		return nil
	}

	var violations []string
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
		impPath, ok := watched[ident.Name]
		if !ok {
			return true
		}
		pos := fset.Position(call.Pos())
		switch impPath {
		case "os":
			if sel.Sel.Name == "Exit" {
				violations = append(violations, fmt.Sprintf("%s:%d: os.Exit is forbidden in internal/ packages; return an error instead", rel, pos.Line))
			}
		case "fmt":
			if sel.Sel.Name == "Print" || sel.Sel.Name == "Println" || sel.Sel.Name == "Printf" {
				violations = append(violations, fmt.Sprintf("%s:%d: fmt.%s is forbidden in internal/ packages; use log/slog", rel, pos.Line, sel.Sel.Name))
			}
		case "log":
			switch sel.Sel.Name {
			case "Print", "Println", "Printf", "Fatal", "Fatalf", "Fatalln", "Panic", "Panicf", "Panicln":
				violations = append(violations, fmt.Sprintf("%s:%d: log.%s is forbidden in internal/ packages; use log/slog", rel, pos.Line, sel.Sel.Name))
			}
		}
		return true
	})
	return violations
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

// isModuleRoot reports whether relPkg is a top-level internal/<module> package (not a subpackage).
func isModuleRoot(relPkg string) bool {
	if !strings.HasPrefix(relPkg, "internal/") {
		return false
	}
	rest := strings.TrimPrefix(relPkg, "internal/")
	return rest != "" && !strings.ContainsRune(rest, '/')
}

// isThirdPartyImport reports whether impPath is a non-stdlib external Go module path.
func isThirdPartyImport(impPath string) bool {
	first, _, _ := strings.Cut(impPath, "/")
	return strings.ContainsRune(first, '.')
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
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "```") {
					inFence = !inFence
					continue
				}
				if inFence {
					continue
				}
				for _, m := range specClauseDeclRe.FindAllStringSubmatch(trimmed, -1) {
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
