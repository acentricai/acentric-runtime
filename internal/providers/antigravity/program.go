package antigravity

// The Antigravity CLI, the program, run for an account: each account has a folder of its own,
// which the CLI is given as its home. The CLI keeps the account's sign-in in a file there, and
// renews it; nothing here reads what it keeps.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// answerWait is how long the CLI is given to answer.
const answerWait = 60 * time.Second

// passedHostEnv is what of the server's environment the CLI is run with: no key or project of
// Google's.
var passedHostEnv = []string{"PATH", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL", "TZ", "SYSTEMROOT", "SSL_CERT_FILE", "SSL_CERT_DIR"}

var (
	// homeIDRe: an account's folder is named by letters, digits and dashes, and nothing that
	// leaves the folder.
	homeIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	// linkRe is the link to Google's sign-in, as the CLI prints it.
	linkRe = regexp.MustCompile(`https://accounts\.google\.com/\S+`)
)

// program is the CLI: where it is, where the accounts' folders are, and the environment it is
// given what it needs of.
type program struct {
	binary   string
	accounts string
	env      func(string) string
}

// programFailed is the CLI not running, or not answering as it does.
type programFailed struct{ msg string }

func (e *programFailed) Error() string { return e.msg }

func failed(format string, args ...any) error {
	return &programFailed{msg: fmt.Sprintf(format, args...)}
}

// folderOf is the folder of an account's CLI.
func (p program) folderOf(home string) (string, error) {
	if !homeIDRe.MatchString(home) {
		return "", failed("%s does not name an account's folder", home)
	}
	return filepath.Join(p.accounts, home), nil
}

// envOf is the environment the CLI runs with for an account: its folder is its home, and its
// sign-in is kept in a file there. The CLI keeps a Google sign-in in the system's keychain, one
// for every folder, unless it takes itself to be run over SSH.
func (p program) envOf(home string) ([]string, error) {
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
	env["USERPROFILE"] = folder
	env["SSH_CONNECTION"] = "127.0.0.1 0 127.0.0.1 0"
	env["AGY_ACP_FORCE_FILE_STORAGE"] = "1"
	env["AGY_CLI_FORCE_FILE_TOKEN_STORAGE"] = "1"
	env["AGY_CLI_DISABLE_AUTO_UPDATE"] = "true"
	// There is no browser to open here: the person opens the link where they are.
	env["BROWSER"] = "true"
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out, nil
}

// ensureHome makes the account's folder.
func (p program) ensureHome(home string) (string, error) {
	folder, err := p.folderOf(home)
	if err != nil {
		return "", err
	}
	return folder, os.MkdirAll(folder, 0o700)
}

// command runs the CLI for an account, in dir, with its folder made if it is not there.
func (p program) command(ctx context.Context, home, dir string, args ...string) (*exec.Cmd, error) {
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
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env
	return cmd, nil
}

// signedIn says whether an account's CLI is signed in: whether it starts a conversation.
func (p program) signedIn(ctx context.Context, home string) (bool, error) {
	folder, err := p.ensureHome(home)
	if err != nil {
		return false, err
	}
	runCtx, cancel := context.WithTimeout(ctx, answerWait)
	defer cancel()
	cmd, err := p.command(context.Background(), home, folder, "acp", "--disable-telemetry")
	if err != nil {
		return false, err
	}
	proc, err := startACP(runCtx, cmd, nil, nil)
	if err != nil {
		return false, failed("The Antigravity CLI could not be run: %v", err)
	}
	defer proc.stop()
	var created struct {
		SessionID string `json:"sessionId"`
	}
	err = proc.call(runCtx, "session/new", map[string]any{"cwd": folder, "mcpServers": []any{}}, &created)
	var rpcErr *rpcError
	switch {
	case errors.As(err, &rpcErr) && rpcErr.Code == codeAuthRequired:
		return false, nil
	case err != nil:
		return false, failed("The Antigravity CLI did not say whether it is signed in: %v", err)
	}
	_ = proc.call(runCtx, "session/close", map[string]any{"sessionId": created.SessionID}, nil)
	return true, nil
}

// forget removes an account's folder, and its sign-in with it.
func (p program) forget(home string) error {
	folder, err := p.folderOf(home)
	if err != nil {
		return err
	}
	return os.RemoveAll(folder)
}

// login is an `agy acp --login` under way: its link, and the process that waits for the code.
type login struct {
	url    string
	stdin  io.WriteCloser
	cancel context.CancelFunc

	mu     sync.Mutex
	output strings.Builder
	exited chan struct{}
	code   int
}

// startLogin starts the CLI's sign-in for an account, and answers once it printed its link.
func (p program) startLogin(home string, wait time.Duration) (*login, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	cmd, err := p.command(ctx, home, "", "acp", "--disable-telemetry", "--login")
	if err != nil {
		cancel()
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, failed("The Antigravity CLI could not be run: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, failed("The Antigravity CLI could not be run: %v", err)
	}
	cmd.Stderr = nil
	l := &login{stdin: stdin, cancel: cancel, exited: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, failed("The Antigravity CLI could not be run: %v", err)
	}
	links := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		sent := false
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			l.mu.Lock()
			l.output.WriteString(line + "\n")
			l.mu.Unlock()
			if link := linkRe.FindString(line); link != "" && !sent {
				sent = true
				links <- link
			}
		}
	}()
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
	select {
	case link := <-links:
		l.url = link
		return l, nil
	case <-l.exited:
		cancel()
		return nil, failed("The Antigravity CLI ended (%d) before it printed a link: %s", l.exitCode(), lastLine(l.said()))
	case <-time.After(answerWait):
		l.cancelNow()
		return nil, failed("The Antigravity CLI did not print a link to sign in with")
	}
}

func (l *login) said() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.output.String()
}

func (l *login) exitCode() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.code
}

// enter gives the CLI the code Google's page showed, and answers once it ended: true when it
// took the code.
func (l *login) enter(code string) (bool, string, error) {
	if _, err := io.WriteString(l.stdin, strings.TrimSpace(code)+"\n"); err != nil {
		l.cancelNow()
		return false, "", failed("The Antigravity CLI could not be given the code: %v", err)
	}
	select {
	case <-l.exited:
		if l.exitCode() == 0 {
			return true, "", nil
		}
		said := lastLine(l.said())
		if said == "" {
			said = fmt.Sprintf("the Antigravity CLI ended (%d) without keeping the sign-in", l.exitCode())
		}
		return false, said, nil
	case <-time.After(answerWait):
		l.cancelNow()
		return false, "", failed("The Antigravity CLI did not answer once it was given the code")
	}
}

// cancelNow stops waiting for a code.
func (l *login) cancelNow() {
	l.cancel()
	_ = l.stdin.Close()
}
