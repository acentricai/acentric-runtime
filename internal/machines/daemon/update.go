package daemon

// Taking the engine's own build of the daemon, in place of this one (machines/daemon.md).
//
// An engine hands out the daemon of its own build, for each system it has one for. When the
// engine asks, the daemon fetches the one for this machine, checks that it is what the engine
// said it hands out, puts it in place of its own program, and becomes it. The commands that run
// are not touched: they do not run under the daemon.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// maxProgramBytes is the most a program that is fetched may be.
const maxProgramBytes = 256 << 20

// OwnProgram is this daemon's program, with every link followed: read before anything replaces
// it, since a system may say of a program that was replaced only that it is gone.
func OwnProgram() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// replaceProgram checks a program that was fetched and puts it in place of program. False when
// program is that build already, and nothing was changed.
func replaceProgram(program string, fetched []byte, expected string) (bool, error) {
	digest := digestOf(fetched)
	if expected != "" && !strings.EqualFold(digest, strings.TrimSpace(expected)) {
		return false, errors.New("what the engine handed out is not what it said it hands out")
	}
	own, err := os.ReadFile(program)
	if err != nil {
		return false, err
	}
	if digestOf(own) == digest {
		return false, nil
	}
	// Beside where it goes, and moved into place: the program is whole at every moment.
	beside := program + ".new"
	if err := os.WriteFile(beside, fetched, 0o755); err != nil {
		return false, fmt.Errorf("the program could not be written: %w", err)
	}
	_ = os.Chmod(beside, 0o755)
	// It is run once before it is trusted with the machine. Just written, Linux may refuse to
	// run it while another thread's new process still holds it open: that passes in a moment.
	var runErr error
	for tried := 0; ; tried++ {
		runErr = exec.Command(beside, "--version").Run()
		if runErr == nil || !errors.Is(runErr, syscall.ETXTBSY) || tried >= 20 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if runErr != nil {
		_ = os.Remove(beside)
		return false, fmt.Errorf("what the engine handed out does not run on this machine: %w", runErr)
	}
	if err := os.Rename(beside, program); err != nil {
		_ = os.Remove(beside)
		return false, fmt.Errorf("the program could not be replaced: %w", err)
	}
	return true, nil
}

// fetchProgram fetches the engine's build for this machine and puts it in place of program.
func fetchProgram(ctx context.Context, client *http.Client, url, program, expected string) (bool, error) {
	if strings.TrimSpace(url) == "" {
		return false, errors.New("upgrade URL is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("the engine could not be reached: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("the engine hands out no program for this machine (it answered %d)", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxProgramBytes+1))
	if err != nil {
		return false, fmt.Errorf("the program could not be fetched: %w", err)
	}
	if len(data) > maxProgramBytes {
		return false, errors.New("the program the engine handed out is too large")
	}
	return replaceProgram(program, data, expected)
}

// BecomeProgram becomes program, with this process's ID and arguments. It returns only when it could not.
func BecomeProgram(program string) error {
	return syscall.Exec(program, os.Args, os.Environ())
}
