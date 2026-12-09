package daemon

// The environment commands run in (machines/daemon.md). A daemon that was started from a terminal has its
// user's whole setup, and one that was started as a service, at boot or in a sandbox has next to
// nothing: no `node`, no Homebrew, whatever the user's shell files set up.
//
// So the daemon asks the user's own shell, once, when it starts: it runs the shell as a login
// shell and an interactive one, which reads every file the user's terminal reads, and keeps the
// variables it ends up with. Each command then runs with plain `bash -c` in that environment.
// Nothing is read per command, so a command costs what it did, and nothing a shell file prints
// reaches a command's output.
//
// Only variables are kept. Aliases and functions are the user's shorthand, not the model's, and
// an alias such as `rm -i` would wait for an answer no command can give.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// knownShells are the shells that take `-ilc`, by name.
var knownShells = map[string]bool{"bash": true, "zsh": true, "sh": true, "dash": true, "ksh": true, "fish": true}

// ofTheShell are variables that are a shell's own, of the moment it ran.
var ofTheShell = map[string]bool{"_": true, "SHLVL": true, "PWD": true, "OLDPWD": true}

const envMark = "__environment_of_the_machine__"

// EnvironmentWait is how long the user's shell has to say what its environment is.
const EnvironmentWait = 10 * time.Second

// OwnEnvironment is the daemon's own environment: what commands run in when no shell is asked.
func OwnEnvironment() map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// PrintEnvironment is what `print-environment` writes: this process's variables, as one JSON object.
func PrintEnvironment() string {
	raw, err := json.Marshal(OwnEnvironment())
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// UserShell is the shell of the daemon's user, as the system has it, or as the environment says:
// one that takes `-ilc`, or /bin/bash.
func UserShell() string {
	shell := loginShell()
	if shell == "" {
		shell = os.Getenv("SHELL")
	}
	if shell != "" && knownShells[filepath.Base(shell)] {
		return shell
	}
	return "/bin/bash"
}

// loginShell is the user's shell as the system's list of users has it.
func loginShell() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("dscl", ".", "-read", "/Users/"+u.Username, "UserShell").Output()
		if err != nil {
			return ""
		}
		_, shell, _ := strings.Cut(strings.TrimSpace(string(out)), ":")
		return strings.TrimSpace(shell)
	}
	file, err := os.Open("/etc/passwd")
	if err != nil {
		return ""
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), ":")
		if len(fields) >= 7 && fields[2] == u.Uid {
			return fields[6]
		}
	}
	return ""
}

// quoted is text inside single quotes, as a shell takes it.
func quoted(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// CaptureEnvironment is the environment the user's shell has once it has read its files. It
// fails when the shell cannot be run, does not end in time, or says nothing that can be read.
// program is this program, which the shell runs by its path to print what it has.
func CaptureEnvironment(shell, home, program string, wait time.Duration) (map[string]string, error) {
	var script []string
	// A login bash reads its profile and not `.bashrc`, which is where most of a setup is.
	if filepath.Base(shell) == "bash" {
		script = append(script, "[ -r ~/.bashrc ] && . ~/.bashrc")
	}
	script = append(script,
		"printf '%s' '"+envMark+"'",
		quoted(program)+" print-environment",
		"printf '%s' '"+envMark+"'",
	)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	cmd := exec.Command(shell, "-ilc", strings.Join(script, "; "))
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home)
	// A group of its own, so that all of it can be ended when it takes too long.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	read := make(chan []byte, 1)
	go func() {
		// No more than 8 MiB of it is kept.
		out, _ := io.ReadAll(io.LimitReader(stdout, 8<<20))
		read <- out
	}()
	var out []byte
	select {
	case out = <-read:
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return nil, fmt.Errorf("it did not end within %d ms", wait.Milliseconds())
	}
	_ = cmd.Wait()
	// What the shell's files printed themselves is before the first mark.
	text := string(out)
	start, end := strings.Index(text, envMark), strings.LastIndex(text, envMark)
	if start < 0 || end <= start {
		return nil, errors.New("it did not print its environment")
	}
	var env map[string]string
	if err := json.Unmarshal([]byte(text[start+len(envMark):end]), &env); err != nil {
		return nil, errors.New("what it printed is not an environment")
	}
	for k := range env {
		if ofTheShell[k] {
			delete(env, k)
		}
	}
	return env, nil
}
