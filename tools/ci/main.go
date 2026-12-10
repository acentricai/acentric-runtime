// Command ci is the runner-agnostic CI/CD entrypoint for acentric-runtime.
// Both local development, coding actors, GitHub Actions, and future self-hosted
// runners invoke this exact binary so verification behavior never diverges.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	prModeLineRe     = regexp.MustCompile(`(?im)^\s*(?:-\s*)?mode\s*:\s*` + "`?" + `(refactor|fix|spec|chore)` + "`?" + `\s*$`)
	releaseVersionRe = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)
)

type targetPlatform struct {
	goos   string
	goarch string
}

var releasePlatforms = []targetPlatform{
	{goos: "linux", goarch: "amd64"},
	{goos: "linux", goarch: "arm64"},
	{goos: "darwin", goarch: "arm64"},
}

var releaseBinaries = []string{
	"acentric-server",
	"acentric-machine",
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "check":
		_, err = cmdCheck()
	case "pr-gate":
		err = cmdPRGate(os.Args[2:])
	case "integrate":
		err = cmdIntegrate()
	case "release":
		err = cmdRelease(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "\nCI FAILED: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: go run ./tools/ci <command> [flags]

commands:
  check       Run formatting, build, vet, architectural/spec lint, and conformance tests
  pr-gate     Enforce PR Change Mode file-scope rules against git base, then run check
  integrate   Merge-queue gate: full check + e2e boundary tests + cross-compile check
  release     Build reproducible static binaries and SHA256SUMS for nightly or prod`)
}

func cmdCheck() (string, error) {
	start := time.Now()
	fmt.Println("==> [1/5] gofmt")
	if err := checkGofmt(); err != nil {
		return "", err
	}

	fmt.Println("==> [2/5] go build ./...")
	if err := runCmd(nil, "go", "build", "./..."); err != nil {
		return "", err
	}

	fmt.Println("==> [3/5] go vet ./...")
	if err := runCmd(nil, "go", "vet", "./..."); err != nil {
		return "", err
	}

	fmt.Println("==> [4/5] acentric-lint (DAG, hygiene, spec traceability)")
	lintOut, err := runCmdCapture(nil, "go", "run", "./tools/lint")
	if err != nil {
		return "", err
	}

	fmt.Println("==> [5/5] go test -race ./...")
	if err := runCmd(nil, "go", "test", "-race", "./..."); err != nil {
		return "", err
	}

	fmt.Printf("\nALL CHECKS PASSED in %s\n", time.Since(start).Round(time.Millisecond))
	return strings.TrimSpace(lintOut), nil
}

func cmdPRGate(args []string) error {
	start := time.Now()
	fs := flag.NewFlagSet("pr-gate", flag.ExitOnError)
	mode := fs.String("mode", "", "PR change mode: refactor | fix | spec | chore (optional if PR_BODY or --pr-body-file provides 'Mode: <mode>')")
	base := fs.String("base", "origin/main", "Base git ref for diff scope checking")
	bodyFile := fs.String("pr-body-file", "", "Optional file containing the PR description")
	reportOut := fs.String("report-out", "", "Optional path to write the Markdown PR Spec & Impact Report")
	if err := fs.Parse(args); err != nil {
		return err
	}

	resolvedMode := strings.ToLower(strings.TrimSpace(*mode))
	if resolvedMode == "" {
		body := os.Getenv("PR_BODY")
		if *bodyFile != "" {
			b, err := os.ReadFile(*bodyFile)
			if err != nil {
				return fmt.Errorf("read pr-body-file: %w", err)
			}
			body = string(b)
		}
		if m := prModeLineRe.FindStringSubmatch(body); len(m) == 2 {
			resolvedMode = strings.ToLower(m[1])
		}
	}

	files, diffErr := gitChangedFiles(*base)

	writeReport := func(passed bool, lintSummary string, gateErr error) error {
		if *reportOut == "" {
			return nil
		}
		msg := ""
		if gateErr != nil {
			msg = gateErr.Error()
		}
		md := renderPRReport(prReportInput{
			Mode:        resolvedMode,
			Base:        *base,
			Files:       files,
			Passed:      passed,
			FailureMsg:  msg,
			LintSummary: lintSummary,
			Duration:    time.Since(start).Round(time.Millisecond).String(),
		})
		if dir := filepath.Dir(*reportOut); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create report dir: %w", err)
			}
		}
		if err := os.WriteFile(*reportOut, []byte(md), 0o644); err != nil {
			return fmt.Errorf("write report %s: %w", *reportOut, err)
		}
		return nil
	}

	switch resolvedMode {
	case "refactor", "fix", "spec", "chore":
	default:
		err := fmt.Errorf("missing or invalid PR Change Mode %q: include 'Mode: refactor | fix | spec | chore' in the PR body or pass --mode", resolvedMode)
		if werr := writeReport(false, "", err); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", werr)
		}
		return err
	}

	if diffErr != nil {
		err := fmt.Errorf("git diff against %s: %w", *base, diffErr)
		if werr := writeReport(false, "", err); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", werr)
		}
		return err
	}

	fmt.Printf("==> PR gate: mode=%s changed_files=%d base=%s\n", resolvedMode, len(files), *base)
	if err := enforcePRMode(resolvedMode, files); err != nil {
		if werr := writeReport(false, "", err); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", werr)
		}
		return err
	}
	fmt.Println("==> PR scope policy: OK")

	lintSummary, err := cmdCheck()
	if err != nil {
		if werr := writeReport(false, lintSummary, err); werr != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", werr)
		}
		return err
	}
	return writeReport(true, lintSummary, nil)
}

func enforcePRMode(mode string, files []string) error {
	var touchedSpecs, touchedConformance, touchedInternal, touchedNonChore []string

	for _, f := range files {
		switch {
		case strings.HasPrefix(f, "specs/"):
			touchedSpecs = append(touchedSpecs, f)
		case strings.HasPrefix(f, "conformance/"):
			touchedConformance = append(touchedConformance, f)
		case strings.HasPrefix(f, "internal/") || strings.HasPrefix(f, "cmd/") || strings.HasPrefix(f, "sdk/"):
			touchedInternal = append(touchedInternal, f)
		}
		if !isChorePath(f) {
			touchedNonChore = append(touchedNonChore, f)
		}
	}

	switch mode {
	case "refactor":
		if len(touchedSpecs) > 0 || len(touchedConformance) > 0 {
			return fmt.Errorf(
				"mode=refactor forbids editing specs/ or conformance/ (prevents weakening contracts during refactors); touched: %s",
				strings.Join(append(touchedSpecs, touchedConformance...), ", "),
			)
		}
	case "fix":
		if len(touchedSpecs) > 0 {
			return fmt.Errorf(
				"mode=fix cannot alter specs/ (%s); if behavior changed intentionally, use Mode: spec",
				strings.Join(touchedSpecs, ", "),
			)
		}
		if len(touchedInternal) > 0 && len(touchedConformance) == 0 {
			return fmt.Errorf(
				"mode=fix modifies runtime code (%s) without adding/updating a conformance test in conformance/ proving the fix",
				strings.Join(touchedInternal, ", "),
			)
		}
	case "spec":
		if len(touchedSpecs) == 0 {
			return fmt.Errorf("mode=spec requires at least one file change in specs/")
		}
	case "chore":
		if len(touchedNonChore) > 0 {
			return fmt.Errorf(
				"mode=chore only allows docs, CI, tooling, and config files; disallowed changes: %s",
				strings.Join(touchedNonChore, ", "),
			)
		}
	}
	return nil
}

func isChorePath(f string) bool {
	switch f {
	case "AGENTS.md", "README.md", "CONTRIBUTING.md", "CHANGELOG.md", "SECURITY.md", "LICENSE",
		"Makefile", ".gitignore", ".editorconfig", "go.mod", "go.sum":
		return true
	}
	for _, prefix := range []string{".github/", "docs/", "tools/", "scripts/"} {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

func cmdIntegrate() error {
	if _, err := cmdCheck(); err != nil {
		return err
	}

	fmt.Println("==> [integrate] e2e boundary tests")
	if err := runCmd(nil, "go", "test", "-race", "-tags=e2e", "./..."); err != nil {
		return err
	}

	fmt.Println("==> [integrate] cross-compile verification")
	for _, p := range releasePlatforms {
		env := append(os.Environ(), "CGO_ENABLED=0", "GOOS="+p.goos, "GOARCH="+p.goarch)
		fmt.Printf("    building ./cmd/... for %s/%s\n", p.goos, p.goarch)
		if err := runCmd(env, "go", "build", "./cmd/..."); err != nil {
			return fmt.Errorf("cross-compile %s/%s: %w", p.goos, p.goarch, err)
		}
	}

	fmt.Println("\nINTEGRATION GATE PASSED")
	return nil
}

func cmdRelease(args []string) error {
	fs := flag.NewFlagSet("release", flag.ExitOnError)
	channel := fs.String("channel", "nightly", "Release channel: nightly | prod")
	version := fs.String("version", "dev", "Version string embedded into binaries")
	outDir := fs.String("out", "dist", "Output directory for release artifacts")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if err := validateReleaseArgs(*channel, *version, *outDir); err != nil {
		return err
	}

	if err := os.RemoveAll(*outDir); err != nil {
		return err
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}

	ldflags := fmt.Sprintf(
		"-s -w -X github.com/acentricai/acentric-runtime/internal/protocol.Version=%s -X github.com/acentricai/acentric-runtime/internal/protocol.Channel=%s",
		*version,
		*channel,
	)

	var checksumLines []string
	for _, p := range releasePlatforms {
		env := append(os.Environ(), "CGO_ENABLED=0", "GOOS="+p.goos, "GOARCH="+p.goarch)
		for _, bin := range releaseBinaries {
			outName := fmt.Sprintf("%s_%s_%s", bin, p.goos, p.goarch)
			outPath := filepath.Join(*outDir, outName)
			fmt.Printf("==> building %s (%s)\n", outName, *version)
			if err := runCmd(env, "go", "build", "-trimpath", "-ldflags", ldflags, "-o", outPath, "./cmd/"+bin); err != nil {
				return err
			}
			sum, err := sha256File(outPath)
			if err != nil {
				return err
			}
			checksumLines = append(checksumLines, fmt.Sprintf("%s  %s", sum, outName))
		}
	}

	sort.Strings(checksumLines)
	sumFile := filepath.Join(*outDir, "SHA256SUMS.txt")
	if err := os.WriteFile(sumFile, []byte(strings.Join(checksumLines, "\n")+"\n"), 0o644); err != nil {
		return err
	}

	fmt.Printf("\nRELEASE ARTIFACTS READY in %s (%d binaries)\n", *outDir, len(checksumLines))
	return nil
}

func validateReleaseArgs(channel, version, outDir string) error {
	if channel != "nightly" && channel != "prod" {
		return fmt.Errorf("invalid channel %q (expected nightly or prod)", channel)
	}
	if !releaseVersionRe.MatchString(version) {
		return fmt.Errorf("invalid version %q (must match %s)", version, releaseVersionRe.String())
	}
	trimmedOut := strings.TrimSpace(outDir)
	if trimmedOut == "" {
		return fmt.Errorf("invalid out dir %q: must be non-empty", outDir)
	}
	cleanOut := filepath.Clean(trimmedOut)
	if cleanOut == "." || cleanOut == ".." || cleanOut == string(os.PathSeparator) || cleanOut == filepath.VolumeName(cleanOut)+string(os.PathSeparator) {
		return fmt.Errorf("refusing to wipe unsafe output directory %q", outDir)
	}
	return nil
}

func checkGofmt() error {
	var out bytes.Buffer
	cmd := exec.Command("gofmt", "-l", ".")
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	lines := strings.TrimSpace(out.String())
	if lines != "" {
		return fmt.Errorf("unformatted Go files (run `gofmt -w .`):\n%s", lines)
	}
	return nil
}

func gitChangedFiles(base string) ([]string, error) {
	if strings.TrimSpace(base) == "" || strings.HasPrefix(base, "-") {
		return nil, fmt.Errorf("invalid git base ref %q", base)
	}
	var out bytes.Buffer
	// Disable rename detection so moved/deleted specs or conformance files always
	// surface under their original paths for PR scope enforcement and spec diffing.
	cmd := exec.Command("git", "diff", "--name-only", "--no-renames", base+"...HEAD")
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			files = append(files, filepath.ToSlash(line))
		}
	}
	return files, nil
}

func runCmd(env []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if env != nil {
		cmd.Env = env
	}
	return cmd.Run()
}

func runCmdCapture(env []string, name string, args ...string) (string, error) {
	var buf bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout = io.MultiWriter(os.Stdout, &buf)
	cmd.Stderr = os.Stderr
	if env != nil {
		cmd.Env = env
	}
	err := cmd.Run()
	return buf.String(), err
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
