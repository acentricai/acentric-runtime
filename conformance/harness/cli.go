package harness

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var (
	buildCLIOnce sync.Once
	cliBinPath   string
	cliBinErr    error
)

// CLIBinaryPath compiles cmd/acentric once per test process for real black-box CLI conformance tests.
func CLIBinaryPath(t *testing.T) string {
	t.Helper()
	buildCLIOnce.Do(func() {
		dir, err := os.MkdirTemp("", "acentric-cli-bin-*")
		if err != nil {
			cliBinErr = err
			return
		}
		out := filepath.Join(dir, "acentric")
		cmd := exec.Command("go", "build", "-o", out, "../cmd/acentric")
		if b, err := cmd.CombinedOutput(); err != nil {
			cliBinErr = execError(string(b), err)
			return
		}
		cliBinPath = out
	})
	if cliBinErr != nil {
		t.Fatalf("build acentric CLI binary: %v", cliBinErr)
	}
	return cliBinPath
}

// RunCLI executes the compiled acentric binary with optional env overrides and stdin.
func RunCLI(t *testing.T, extraEnv map[string]string, stdin string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	bin := CLIBinaryPath(t)
	cmd := exec.Command(bin, args...)
	env := os.Environ()
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("run acentric %v: %v", args, err)
		}
	}
	return outBuf.String(), errBuf.String(), exitCode
}

// RunNodeESM executes a Node.js ES module script from a temp .mjs file (used to test @acentric/client end-to-end).
func RunNodeESM(t *testing.T, script string, extraEnv map[string]string) (stdout, stderr string, exitCode int) {
	t.Helper()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping @acentric/client runtime test")
	}
	scriptPath := filepath.Join(t.TempDir(), "test_client.mjs")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatalf("write mjs script: %v", err)
	}
	cmd := exec.Command(nodePath, scriptPath)
	env := os.Environ()
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("run node script: %v", err)
		}
	}
	return outBuf.String(), errBuf.String(), exitCode
}

// RunTypeCheck runs strict `tsc --noEmit` on a TypeScript file relative to repo root if tsc is installed.
func RunTypeCheck(t *testing.T, relFile string) {
	t.Helper()
	tscPath, err := exec.LookPath("tsc")
	if err != nil {
		return // optional if tsc is not installed in CI runner
	}
	cmd := exec.Command(tscPath, "--noEmit", "--strict", "--module", "NodeNext", "--moduleResolution", "NodeNext", "--target", "ES2022", filepath.Join("..", relFile))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tsc --noEmit %s failed: %v\n%s", relFile, err, string(out))
	}
}
