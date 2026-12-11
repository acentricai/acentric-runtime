package claude

// Claude Code, the program, run for an account: each account has a folder of its own, which
// Claude Code is given as its home and its config. Claude Code keeps the account's sign-in
// there, and renews it; nothing here reads what it keeps.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// answerWait is how long Claude Code is given to answer.
const answerWait = 30 * time.Second

// passedHostEnv is what of the server's environment Claude Code is run with: no key or address
// of Anthropic's.
var passedHostEnv = []string{"PATH", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL", "TZ"}

var (
	// homeIDRe: an account's folder is named by letters, digits and dashes, and nothing that
	// leaves the folder.
	homeIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	// linkRe is the link to Claude's sign-in, as Claude Code prints it.
	linkRe = regexp.MustCompile(`https://\S+/oauth/authorize\?\S+`)
	// pasteRe is Claude Code asking for the code.
	pasteRe = regexp.MustCompile(`(?i)paste code`)
)

// program is Claude Code: where it is, where the accounts' folders are, and the environment it
// is given what it needs of.
type program struct {
	binary   string
	accounts string
	env      func(string) string
}

// programFailed is Claude Code not running, or not answering as it does.
type programFailed struct{ msg string }

func (e *programFailed) Error() string { return e.msg }

func failed(format string, args ...any) error {
	return &programFailed{msg: fmt.Sprintf(format, args...)}
}

// folderOf is the folder of an account's Claude Code.
func (p program) folderOf(home string) (string, error) {
	if !homeIDRe.MatchString(home) {
		return "", failed("%s does not name an account's folder", home)
	}
	return filepath.Join(p.accounts, home), nil
}

// envOf is the environment Claude Code runs with for an account: its folder is its home and its
// config.
func (p program) envOf(home string) (map[string]string, error) {
	folder, err := p.folderOf(home)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, name := range passedHostEnv {
		if v := p.env(name); v != "" {
			env[name] = v
		}
	}
	env["HOME"] = folder
	env["CLAUDE_CONFIG_DIR"] = folder
	// Pin Claude Code's secure-storage lookup (macOS Keychain / Windows Credential Manager) to
	// the account's folder so resuming a session via sessionStore—which overrides CLAUDE_CONFIG_DIR
	// to a temporary directory—still finds the account's saved sign-in.
	env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] = folder
	return env, nil
}

// ensureHome makes the account's folder. On macOS, Library/Keychains in it links to the host
// user's, so that Claude Code can keep its sign-in in the login keychain.
func (p program) ensureHome(home string) (string, error) {
	folder, err := p.folderOf(home)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		hostHome := p.env("HOME")
		if hostHome == "" {
			hostHome, _ = os.UserHomeDir()
		}
		hostKeychains := filepath.Join(hostHome, "Library", "Keychains")
		target := filepath.Join(folder, "Library", "Keychains")
		if hostHome != "" && hostHome != folder {
			if _, err := os.Stat(hostKeychains); err == nil {
				if _, err := os.Lstat(target); os.IsNotExist(err) {
					if err := os.MkdirAll(filepath.Join(folder, "Library"), 0o700); err != nil {
						return "", err
					}
					if err := os.Symlink(hostKeychains, target); err != nil {
						return "", err
					}
				}
			}
		}
	}
	return folder, nil
}

// command runs Claude Code for an account, with its folder made if it is not there.
func (p program) command(ctx context.Context, home string, args ...string) (*exec.Cmd, error) {
	folder, err := p.ensureHome(home)
	if err != nil {
		return nil, err
	}
	env, err := p.envOf(home)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, p.binary, args...)
	cmd.Dir = folder
	// There is no browser to open here: the person opens the link where they are.
	env["BROWSER"] = "true"
	cmd.Env = envList(env)
	return cmd, nil
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// lastLines is the end of what a process printed, for a person to read.
func lastLines(text string) string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !pasteRe.MatchString(line) {
			lines = append(lines, line)
		}
	}
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	return strings.Join(lines, " ")
}

// finished runs Claude Code to its end, and gives what it printed.
func (p program) finished(ctx context.Context, home, what string, args ...string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, answerWait)
	defer cancel()
	cmd, err := p.command(runCtx, home, args...)
	if err != nil {
		return "", err
	}
	out, err := cmd.CombinedOutput()
	if runCtx.Err() != nil {
		return string(out), failed("Claude Code did not %s", what)
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return string(out), failed("Claude Code could not be run: %v", err)
	}
	return string(out), nil
}

// signInStatus is what Claude Code says of an account's sign-in.
type signInStatus struct {
	LoggedIn bool
	Email    string
	// Plan is such as max or pro.
	Plan string
}

func (p program) status(ctx context.Context, home string) (signInStatus, error) {
	out, err := p.finished(ctx, home, "say whether it is signed in", "auth", "status")
	if err != nil {
		return signInStatus{}, err
	}
	var said struct {
		LoggedIn         bool   `json:"loggedIn"`
		Email            string `json:"email"`
		SubscriptionType string `json:"subscriptionType"`
	}
	if json.Unmarshal(bytes.TrimSpace([]byte(out)), &said) != nil {
		return signInStatus{}, failed("Claude Code did not say whether it is signed in: %s", lastLines(out))
	}
	return signInStatus{LoggedIn: said.LoggedIn, Email: said.Email, Plan: said.SubscriptionType}, nil
}

// forget signs an account's Claude Code out, and removes its folder.
func (p program) forget(ctx context.Context, home string) error {
	folder, err := p.folderOf(home)
	if err != nil {
		return err
	}
	_, runErr := p.finished(ctx, home, "sign out", "auth", "logout")
	if err := os.RemoveAll(folder); err != nil {
		return err
	}
	return runErr
}

// login is a `claude auth login` under way: its link, and the process that waits for the code.
type login struct {
	url    string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	cancel context.CancelFunc

	mu     sync.Mutex
	output strings.Builder
	grew   chan struct{} // closed and replaced each time output grows
	exited chan struct{}
	code   int
}

// startLogin starts Claude Code's sign-in for an account, and answers once it printed its link
// and asks for the code (or two seconds after the link), so that what it prints later is what
// the code made it say.
func (p program) startLogin(home string, wait time.Duration) (*login, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	cmd, err := p.command(ctx, home, "auth", "login", "--claudeai")
	if err != nil {
		cancel()
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, failed("Claude Code could not be run: %v", err)
	}
	l := &login{cmd: cmd, stdin: stdin, cancel: cancel, grew: make(chan struct{}), exited: make(chan struct{})}
	cmd.Stdout = loginWriter{l}
	cmd.Stderr = loginWriter{l}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, failed("Claude Code could not be run: %v", err)
	}
	go func() {
		err := cmd.Wait()
		l.mu.Lock()
		l.code = 0
		if err != nil {
			l.code = -1
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 {
				l.code = exitErr.ExitCode()
			}
		}
		l.mu.Unlock()
		close(l.exited)
	}()

	deadline := time.NewTimer(answerWait)
	defer deadline.Stop()
	var settle <-chan time.Time
	for {
		out, grew := l.said()
		if link := linkRe.FindString(out); link != "" {
			l.url = link
			if pasteRe.MatchString(out) {
				return l, nil
			}
			if settle == nil {
				settle = time.After(2 * time.Second)
			}
		}
		select {
		case <-grew:
		case <-settle:
			return l, nil
		case <-l.exited:
			out, _ := l.said()
			msg := lastLines(out)
			if msg == "" {
				msg = fmt.Sprintf("Claude Code ended (%d) before it printed a link", l.exitCode())
			}
			cancel()
			return nil, failed("%s", msg)
		case <-deadline.C:
			l.cancelNow()
			return nil, failed("Claude Code did not print a link to sign in with")
		}
	}
}

type loginWriter struct{ l *login }

func (w loginWriter) Write(b []byte) (int, error) {
	w.l.mu.Lock()
	w.l.output.Write(b)
	close(w.l.grew)
	w.l.grew = make(chan struct{})
	w.l.mu.Unlock()
	return len(b), nil
}

// said is what it printed so far, and a channel closed once it prints more.
func (l *login) said() (string, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.output.String(), l.grew
}

func (l *login) exitCode() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.code
}

// enter gives Claude Code the code Claude's page showed. It answers true once Claude Code took
// it and ended; false, with what it said, when it asks for a code again.
func (l *login) enter(code string) (bool, string, error) {
	out, _ := l.said()
	before := len(out)
	if _, err := io.WriteString(l.stdin, strings.TrimSpace(code)+"\n"); err != nil {
		l.cancelNow()
		return false, "", failed("Claude Code could not be given the code: %v", err)
	}
	deadline := time.NewTimer(answerWait)
	defer deadline.Stop()
	for {
		out, grew := l.said()
		since := out[before:]
		if pasteRe.MatchString(since) {
			said := lastLines(since)
			if said == "" {
				said = "Claude Code did not take the code"
			}
			return false, said, nil
		}
		select {
		case <-grew:
		case <-l.exited:
			out, _ := l.said()
			if l.exitCode() == 0 {
				return true, "", nil
			}
			said := lastLines(out[before:])
			if said == "" {
				said = fmt.Sprintf("Claude Code ended (%d) without keeping the sign-in", l.exitCode())
			}
			l.cancelNow()
			return false, "", failed("%s", said)
		case <-deadline.C:
			l.cancelNow()
			return false, "", failed("Claude Code did not answer once it was given the code")
		}
	}
}

// cancelNow stops waiting for a code.
func (l *login) cancelNow() {
	l.cancel()
	_ = l.stdin.Close()
}
