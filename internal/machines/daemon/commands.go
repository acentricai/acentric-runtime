package daemon

// The commands of a machine: started, watched and stopped here, and kept on disk so that
// neither a restart of the daemon nor a lost connection loses one (machines/daemon.md).
//
// Each command has a folder, tasks/<actor>/<task>/:
//
//	meta.json    what was asked, written before anything is started
//	pid          the process that runs it, written by that process
//	output.log   everything it writes, stdout and stderr together, as it writes it
//	stdout.log   its stdout alone, when that was asked for apart
//	code         the exit status of a command whose stdout was asked for apart
//	status       its exit status, written when it ends
//	stop         what asked for it to be stopped, written before it is signalled
//	images.json  the images it showed with `show`, kept in images/
//	ended.json   how it ended, kept until the engine has acknowledged it
//	acked        the engine has acknowledged the ending
//
// A command does not run under the daemon. It runs under a small shell of its own, in its own
// session and process group, which writes `status` when the command ends. So a command outlives
// the daemon, and a daemon that starts finds what ran, and what ended, while it was away.

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// wrapper is the shell a command runs under: $1 is the command, $2 its folder, and $3 is 1 when
// its stdout is wanted apart. It says which process it is, runs the command, and writes how it
// ended. A signal sent to the group ends the command, not this shell: the trap is the shell's
// own, and a command it starts does not inherit it. Its own stdout is the command's output
// file; what it has to say itself goes nowhere.
const wrapper = `echo $$ > "$2/pid.shell" && mv "$2/pid.shell" "$2/pid"
trap : TERM INT HUP
if [ "$3" = 1 ]; then
  exec 3>&1
  { bash -c "$1" 2>&3 3>&-; echo $? > "$2/code"; } | tee -a "$2/stdout.log"
  code=$(cat "$2/code" 2>/dev/null || echo 143)
else
  bash -c "$1" 2>&1
  code=$?
fi
echo "$code" > "$2/status.tmp" && mv "$2/status.tmp" "$2/status"`

// fixedEnv is what every command has in its environment, whatever the user's has. A command
// has no input and no terminal, so one that would open a pager or an editor, or ask for a
// password, would wait for ever: with these it goes straight through, or fails at once.
var fixedEnv = [][2]string{
	{"PAGER", "cat"},
	{"GIT_PAGER", "cat"},
	{"GIT_EDITOR", "true"},
	{"GIT_TERMINAL_PROMPT", "0"},
}

const (
	// pidWait is how long a daemon that finds a command with no process ID waits for its shell to say it.
	pidWait = 500 * time.Millisecond
	// sweepEvery is how often the folders of acknowledged commands are looked at for removal.
	sweepEvery = time.Hour
)

// commandMeta is what was asked of a command, kept in its folder.
type commandMeta struct {
	ActorID    string `json:"actorId"`
	Task       string `json:"task"`
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	TimeoutMs  int64  `json:"timeoutMs,omitempty"`
	WantStdout bool   `json:"wantStdout,omitempty"`
	HasTools   bool   `json:"hasTools,omitempty"`
	// Token is what `show` and `tools`, run by the command, are known by.
	Token     string `json:"token"`
	StartedAt int64  `json:"startedAt"`
	// Boot is when the machine was started, as it was when the command was.
	Boot int64 `json:"boot"`
}

// shownImage is an image a command showed, kept in its folder.
type shownImage struct {
	// Path is the file as the command named it.
	Path      string `json:"path"`
	MediaType string `json:"mediaType"`
	// File is the copy kept, in the command's images folder.
	File string `json:"file"`
}

// ending is how a command ended, kept in its folder until the engine acknowledges it.
type ending struct {
	ActorID   string       `json:"actorId"`
	Task      string       `json:"task"`
	Status    string       `json:"status"`
	Exit      *int         `json:"exit"`
	StoppedBy string       `json:"by,omitempty"`
	RanMs     int64        `json:"ranMs"`
	Bytes     int64        `json:"bytes"`
	Lines     int          `json:"lines"`
	Tail      string       `json:"tail"`
	Stdout    string       `json:"stdout,omitempty"`
	Log       string       `json:"log"`
	Images    []shownImage `json:"images,omitempty"`
}

// frame is the ending as it is sent: the images it showed go with it.
func (e ending) frame() protocol.DaemonFrame {
	f := protocol.DaemonFrame{
		Type: "ended", ActorID: e.ActorID, Task: e.Task, Status: e.Status, Exit: e.Exit,
		StoppedBy: e.StoppedBy, RanMs: e.RanMs, Bytes: e.Bytes, Lines: e.Lines, Tail: e.Tail,
		Stdout: e.Stdout, Log: e.Log,
	}
	for _, img := range e.Images {
		data, err := os.ReadFile(img.File)
		if err != nil {
			continue
		}
		f.Images = append(f.Images, protocol.ShownImage{Path: img.Path, MediaType: img.MediaType, Data: base64.StdEncoding.EncodeToString(data)})
	}
	return f
}

type runningCommand struct {
	meta commandMeta
	dir  string
	// pid is the shell it runs under, which leads its process group: 0 for a moment after a
	// daemon that did not start it finds it.
	pid     int
	stopBy  string
	killAt  time.Time
	sizedAt time.Time
}

type commandsOptions struct {
	// dir is the folder the commands' folders are in.
	dir string
	// home is what `~` is.
	home string
	// bin is the folder of the daemon's own programs, such as `show`: first on a command's PATH.
	bin        string
	stopGrace  time.Duration
	outputMax  int64
	tailBytes  int64
	keep       time.Duration
	actorsDir  string
	ipcSocket  string
	environ    map[string]string
	bootMillis func() int64
}

// commands are the commands of a machine.
type commands struct {
	opts    commandsOptions
	mu      sync.Mutex
	running map[string]*runningCommand
	// unacked are the endings the engine has not acknowledged.
	unacked map[string]ending
	swept   time.Time
	// notify wakes watchCommands immediately when a spawned command process exits.
	notify chan struct{}
}

func keyOf(actor, task string) string { return actor + "/" + task }

// isName says whether a name is an actor's ID or a task's as a folder's name: letters, digits,
// `_` and `-`, not starting with `-`, 64 at most.
func isName(name string) bool {
	if name == "" || len(name) > 64 || name[0] == '-' {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// refused is a request the daemon says no to.
type refused struct{ msg string }

func (r refused) Error() string { return r.msg }

func openCommands(opts commandsOptions) (*commands, error) {
	if err := os.MkdirAll(opts.dir, 0o700); err != nil {
		return nil, err
	}
	c := &commands{
		opts:    opts,
		running: map[string]*runningCommand{},
		unacked: map[string]ending{},
		notify:  make(chan struct{}, 1),
	}
	c.scan()
	return c, nil
}

func (c *commands) dirOf(actor, task string) (string, error) {
	if !isName(actor) || !isName(task) {
		return "", refused{"actor and task are each a name of letters, digits, _ and -"}
	}
	return filepath.Join(c.opts.dir, actor, task), nil
}

// runningRefs are the commands that run, each with where its output is.
func (c *commands) runningRefs() []protocol.DaemonRunning {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]protocol.DaemonRunning, 0, len(c.running))
	for _, r := range c.running {
		out = append(out, protocol.DaemonRunning{ActorID: r.meta.ActorID, Task: r.meta.Task, Log: filepath.Join(r.dir, "output.log")})
	}
	sort.Slice(out, func(i, j int) bool { return keyOf(out[i].ActorID, out[i].Task) < keyOf(out[j].ActorID, out[j].Task) })
	return out
}

// unackedEndings are the endings the engine has not acknowledged, oldest first by name.
func (c *commands) unackedEndings() []ending {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]ending, 0, len(c.unacked))
	for _, e := range c.unacked {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return keyOf(out[i].ActorID, out[i].Task) < keyOf(out[j].ActorID, out[j].Task) })
	return out
}

// byToken is the command that `show` or `tools` was run by.
func (c *commands) byToken(token string) (commandMeta, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if token == "" {
		return commandMeta{}, "", false
	}
	for _, r := range c.running {
		if subtle.ConstantTimeCompare([]byte(r.meta.Token), []byte(token)) == 1 {
			return r.meta, r.dir, true
		}
	}
	return commandMeta{}, "", false
}

// run starts a command, unless this machine has it already. It answers with the file all of
// its output goes to.
func (c *commands) run(f protocol.DaemonFrame) (string, error) {
	actor := f.ActorID
	if actor == "" {
		actor = protocol.DaemonOwnActor
	}
	dir, err := c.dirOf(actor, f.Task)
	if err != nil {
		return "", err
	}
	logPath := filepath.Join(dir, "output.log")
	if strings.TrimSpace(f.Command) == "" {
		return "", refused{"command is a string that is not empty"}
	}
	if f.TimeoutMs < 0 {
		return "", refused{"timeout is a number of milliseconds, more than 0"}
	}
	key := keyOf(actor, f.Task)
	c.mu.Lock()
	defer c.mu.Unlock()
	// It is here already: the engine is asking again because it did not hear the first answer.
	if _, ok := c.running[key]; ok {
		return logPath, nil
	}
	if _, ok := c.unacked[key]; ok {
		return logPath, nil
	}
	// An ending the engine acknowledged is one it never asks for again: this is another command
	// that was given the same name, by an engine that started over.
	_ = os.RemoveAll(dir)

	cwd := expandHomeIn(c.opts.home, f.Cwd)
	if cwd == "" {
		cwd = c.opts.home
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return "", refused{"There is no directory " + cwd}
	}
	token := make([]byte, 16)
	_, _ = rand.Read(token)
	meta := commandMeta{
		ActorID: actor, Task: f.Task, Command: f.Command, Cwd: cwd, TimeoutMs: f.TimeoutMs,
		WantStdout: f.WantStdout, HasTools: f.HasTools, Token: hex.EncodeToString(token),
		StartedAt: time.Now().UnixMilli(), Boot: c.opts.bootMillis(),
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	raw, _ := json.Marshal(meta)
	if err := writeWhole(filepath.Join(dir, "meta.json"), raw); err != nil {
		return "", err
	}
	output, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", err
	}
	defer output.Close()

	env := c.environment(meta, f.Env, dir)
	want := "0"
	if f.WantStdout {
		want = "1"
	}
	cmd := exec.Command("/bin/sh", "-c", wrapper, "sh", f.Command, dir, want)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.Stdout = output
	// Its own session and process group, which the daemon's end does not take with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("the command could not be started in %s: %w", cwd, err)
	}
	pid := cmd.Process.Pid
	// The shell writes this too, for a daemon that ends between the start and this line. Each
	// writes a file of its own and moves it into place, so that it is whole when read.
	_ = writeWhole(filepath.Join(dir, "pid"), []byte(strconv.Itoa(pid)+"\n"))
	// Waited for to reap the shell and wake watchCommands immediately once `status` is written.
	go func() {
		_ = cmd.Wait()
		select {
		case c.notify <- struct{}{}:
		default:
		}
	}()
	c.running[key] = &runningCommand{meta: meta, dir: dir, pid: pid, sizedAt: time.Now()}
	return logPath, nil
}

// environment is a command's: the machine's own, then the actor's over it, then what keeps a
// command from waiting for a person, then the daemon's own.
func (c *commands) environment(meta commandMeta, given map[string]string, dir string) []string {
	env := make(map[string]string, len(c.opts.environ)+len(given)+12)
	for k, v := range c.opts.environ {
		env[k] = v
	}
	for k, v := range given {
		env[k] = v
	}
	for _, kv := range fixedEnv {
		env[kv[0]] = kv[1]
	}
	// `~` is the same directory for the command as it is for the engine.
	env["HOME"] = c.opts.home
	path := env["PATH"]
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	// The daemon's own programs come before anything of the same name.
	if c.opts.bin != "" {
		path = c.opts.bin + string(os.PathListSeparator) + path
	}
	env["PATH"] = path
	env["ACENTRIC_IPC_SOCKET"] = c.opts.ipcSocket
	env["ACENTRIC_CMD_TOKEN"] = meta.Token
	if meta.ActorID != protocol.DaemonOwnActor && c.opts.actorsDir != "" {
		actorDir := filepath.Join(c.opts.actorsDir, meta.ActorID)
		_ = os.MkdirAll(actorDir, 0o700)
		env["ACTOR_DIR"] = actorDir
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// stop asks a command to end, and kills it when it has not after the grace.
func (c *commands) stop(actor, task, by string) error {
	if actor == "" {
		actor = protocol.DaemonOwnActor
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopLocked(actor, task, by)
}

func (c *commands) stopLocked(actor, task, by string) error {
	dir, err := c.dirOf(actor, task)
	if err != nil {
		return err
	}
	r := c.running[keyOf(actor, task)]
	if r == nil {
		// One that has ended has nothing left to stop.
		if _, err := os.Stat(filepath.Join(dir, "meta.json")); err == nil {
			return nil
		}
		return refused{"This machine has no command " + keyOf(actor, task)}
	}
	if r.stopBy != "" {
		return nil
	}
	_ = writeWhole(filepath.Join(r.dir, "stop"), []byte(by))
	r.stopBy = by
	r.killAt = time.Now().Add(c.opts.stopGrace)
	if r.pid > 0 {
		_ = syscall.Kill(-r.pid, syscall.SIGTERM)
	}
	return nil
}

// acked is the engine having the ending: it is not sent again.
func (c *commands) acked(actor, task string) {
	if actor == "" {
		actor = protocol.DaemonOwnActor
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := keyOf(actor, task)
	if _, ok := c.unacked[key]; !ok {
		return
	}
	delete(c.unacked, key)
	if dir, err := c.dirOf(actor, task); err == nil {
		// Its folder may be gone, and with it what there was to send.
		_ = os.WriteFile(filepath.Join(dir, "acked"), nil, 0o600)
	}
}

// tick looks at every command that runs: whether it ended, and whether it is to be stopped. It
// gives the endings that were stored since it last looked, each to be sent.
func (c *commands) tick() []ending {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	var ended []ending
	keys := make([]string, 0, len(c.running))
	for k := range c.running {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if e, ok := c.check(key, now); ok {
			ended = append(ended, e)
		}
	}
	if now.Sub(c.swept) > sweepEvery {
		c.sweep()
	}
	return ended
}

func (c *commands) check(key string, now time.Time) (ending, bool) {
	r := c.running[key]
	statusFile := filepath.Join(r.dir, "status")
	if _, err := os.Stat(statusFile); err == nil {
		return c.finish(key, protocol.CommandExited, numberIn(statusFile))
	}
	if r.pid == 0 {
		if pid := numberIn(filepath.Join(r.dir, "pid")); pid != nil {
			r.pid = *pid
		}
	}
	// A process of the same number after the machine restarted is not this command.
	boot := c.opts.bootMillis()
	sameBoot := abs(boot-r.meta.Boot) < 30_000
	if !sameBoot || r.pid == 0 || !alive(r.pid) {
		// It may have written its status between the two looks.
		if _, err := os.Stat(statusFile); err == nil {
			return c.finish(key, protocol.CommandExited, numberIn(statusFile))
		}
		return c.finish(key, protocol.CommandLost, nil)
	}
	if r.stopBy == "" {
		if r.meta.TimeoutMs > 0 && now.UnixMilli() >= r.meta.StartedAt+r.meta.TimeoutMs {
			_ = c.stopLocked(r.meta.ActorID, r.meta.Task, "timeout")
		} else if now.Sub(r.sizedAt) >= time.Second {
			r.sizedAt = now
			if info, err := os.Stat(filepath.Join(r.dir, "output.log")); err == nil && info.Size() > c.opts.outputMax {
				_ = c.stopLocked(r.meta.ActorID, r.meta.Task, "output")
			}
		}
	} else if !r.killAt.IsZero() && !now.Before(r.killAt) {
		_ = syscall.Kill(-r.pid, syscall.SIGKILL)
	}
	return ending{}, false
}

// finish stores how a command ended. False when it could not be stored: it is looked at again.
func (c *commands) finish(key, status string, exit *int) (ending, bool) {
	r := c.running[key]
	// Whatever a stopped command left behind in its group goes with it.
	if r.stopBy != "" && r.pid > 0 {
		_ = syscall.Kill(-r.pid, syscall.SIGKILL)
	}
	// When it ended, which may have been while no daemon was looking.
	endedAt := time.Now().UnixMilli()
	if info, err := os.Stat(filepath.Join(r.dir, "status")); err == nil {
		endedAt = info.ModTime().UnixMilli()
	}
	logPath := filepath.Join(r.dir, "output.log")
	size, lines, tail := measure(logPath, maxTailBytes)
	e := ending{
		ActorID: r.meta.ActorID, Task: r.meta.Task, Status: status, Exit: exit,
		RanMs: max(0, endedAt-r.meta.StartedAt), Bytes: size, Lines: lines, Tail: tail, Log: logPath,
		Images: readImages(r.dir),
	}
	if r.stopBy != "" {
		e.Status = protocol.CommandStopped
		e.StoppedBy = r.stopBy
	}
	if r.meta.WantStdout {
		_, _, e.Stdout = measure(filepath.Join(r.dir, "stdout.log"), maxTailBytes)
	}
	raw, err := json.Marshal(e)
	if err != nil || writeWhole(filepath.Join(r.dir, "ended.json"), raw) != nil {
		return ending{}, false
	}
	delete(c.running, key)
	c.unacked[key] = e
	return e, true
}

// showImage keeps an image a command showed, in its folder: at most maxShownImages of them.
func (c *commands) showImage(dir, path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	images := readImages(dir)
	if len(images) >= maxShownImages {
		return fmt.Errorf("at most %d images may be shown per command", maxShownImages)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() > maxImageBytes {
		return fmt.Errorf("%s exceeds 5 MiB image limit", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	mt := detectImageMediaType(data)
	if mt == "" {
		return fmt.Errorf("%s is not a supported PNG, JPEG, GIF, or WebP image", path)
	}
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
		return err
	}
	kept := filepath.Join(dir, "images", strconv.Itoa(len(images)+1))
	if err := os.WriteFile(kept, data, 0o600); err != nil {
		return err
	}
	images = append(images, shownImage{Path: path, MediaType: mt, File: kept})
	raw, _ := json.Marshal(images)
	return writeWhole(filepath.Join(dir, "images.json"), raw)
}

func readImages(dir string) []shownImage {
	raw, err := os.ReadFile(filepath.Join(dir, "images.json"))
	if err != nil {
		return nil
	}
	var images []shownImage
	_ = json.Unmarshal(raw, &images)
	return images
}

// scan reads what the folders say.
func (c *commands) scan() {
	folders := func(dir string) []string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		var out []string
		for _, e := range entries {
			if e.IsDir() {
				out = append(out, e.Name())
			}
		}
		return out
	}
	for _, actor := range folders(c.opts.dir) {
		for _, task := range folders(filepath.Join(c.opts.dir, actor)) {
			dir := filepath.Join(c.opts.dir, actor, task)
			var meta *commandMeta
			if raw, err := os.ReadFile(filepath.Join(dir, "meta.json")); err == nil {
				var m commandMeta
				if json.Unmarshal(raw, &m) == nil {
					meta = &m
				}
			}
			_, endedErr := os.Stat(filepath.Join(dir, "ended.json"))
			hasEnded := endedErr == nil
			pid := numberIn(filepath.Join(dir, "pid"))
			// A daemon that ended just as it started a command left it to the command's shell
			// to say which process it is, which takes the shell a moment.
			if meta != nil && pid == nil && !hasEnded {
				until := time.UnixMilli(min(meta.StartedAt+2000, time.Now().Add(pidWait).UnixMilli()))
				for pid == nil && time.Now().Before(until) {
					time.Sleep(10 * time.Millisecond)
					pid = numberIn(filepath.Join(dir, "pid"))
				}
			}
			// Its folder was made and nothing was started in it.
			if meta == nil || (pid == nil && !hasEnded) {
				_ = os.RemoveAll(dir)
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, "acked")); err == nil {
				continue
			}
			key := keyOf(meta.ActorID, meta.Task)
			if raw, err := os.ReadFile(filepath.Join(dir, "ended.json")); err == nil {
				var e ending
				if json.Unmarshal(raw, &e) == nil {
					c.unacked[key] = e
					continue
				}
			}
			r := &runningCommand{meta: *meta, dir: dir}
			if pid != nil {
				r.pid = *pid
			}
			stopFile := filepath.Join(dir, "stop")
			if raw, err := os.ReadFile(stopFile); err == nil {
				r.stopBy = strings.TrimSpace(string(raw))
				at := time.Now()
				if info, err := os.Stat(stopFile); err == nil {
					at = info.ModTime()
				}
				r.killAt = at.Add(c.opts.stopGrace)
			}
			c.running[key] = r
		}
	}
	c.sweep()
}

// sweep removes the folders of commands whose ending was acknowledged long enough ago.
func (c *commands) sweep() {
	c.swept = time.Now()
	actors, err := os.ReadDir(c.opts.dir)
	if err != nil {
		return
	}
	for _, actor := range actors {
		actorDir := filepath.Join(c.opts.dir, actor.Name())
		tasks, err := os.ReadDir(actorDir)
		if err != nil {
			continue
		}
		for _, task := range tasks {
			info, err := os.Stat(filepath.Join(actorDir, task.Name(), "acked"))
			if err == nil && c.swept.Sub(info.ModTime()) > c.opts.keep {
				_ = os.RemoveAll(filepath.Join(actorDir, task.Name()))
			}
		}
		// An actor with no command left has no folder left.
		_ = os.Remove(actorDir)
	}
}

// writeWhole writes a file beside where it goes and moves it into place, so that it is whole
// when read.
func writeWhole(path string, data []byte) error {
	beside := path + ".tmp"
	if err := os.WriteFile(beside, data, 0o600); err != nil {
		return err
	}
	return os.Rename(beside, path)
}

func numberIn(path string) *int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil
	}
	return &n
}

// measure is how much a file holds, how many lines, and its last tailBytes, starting at a whole
// character.
func measure(path string, tailBytes int64) (int64, int, string) {
	file, err := os.Open(path)
	if err != nil {
		return 0, 0, ""
	}
	defer file.Close()
	var size int64
	newlines := 0
	last := byte('\n')
	bufSize := 32 << 10
	if info, err := file.Stat(); err == nil && info.Size() > 0 && info.Size() < int64(bufSize) {
		bufSize = int(info.Size())
	}
	chunk := make([]byte, bufSize)
	for {
		n, err := file.Read(chunk)
		if n > 0 {
			newlines += bytes.Count(chunk[:n], []byte{'\n'})
			last = chunk[n-1]
			size += int64(n)
		}
		if err != nil {
			break
		}
	}
	from := max(0, size-tailBytes)
	end := make([]byte, size-from)
	if _, err := file.ReadAt(end, from); err != nil && !errors.Is(err, io.EOF) {
		end = nil
	}
	start := 0
	if from > 0 {
		for start < len(end) && end[start]&0xc0 == 0x80 {
			start++
		}
	}
	lines := newlines
	// A last line with no newline after it is a line too.
	if size > 0 && last != '\n' {
		lines++
	}
	return size, lines, strings.ToValidUTF8(string(end[start:]), "�")
}

// alive says whether a process of this ID is there.
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

// expandHomeIn is a path from `~` in home, or relative to it.
func expandHomeIn(home, p string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	if !filepath.IsAbs(p) {
		return filepath.Join(home, p)
	}
	return p
}
