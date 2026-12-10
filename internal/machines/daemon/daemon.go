// Package daemon implements the pure-Go acentric-machine daemon:
// Ed25519 enrollment & identity persistence, OS flock locking, outbound authenticated WS,
// process-group bash execution with log files, $ACTOR_DIR scratch folders, and local Unix IPC
// serving the `show` and `tools` CLI symlinks.
package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	maxShownImages = 5
	maxImageBytes  = 5 << 20 // 5 MiB
	maxTailBytes   = 16 << 10

	// DefaultStopGrace is how long a command asked to end has before it is killed.
	DefaultStopGrace = 5 * time.Second
	// DefaultOutputLimit is how many bytes a command may write before it is stopped.
	DefaultOutputLimit = 256 << 20
	// commandsKept is how long a command's folder is kept after its ending was acknowledged.
	commandsKept = 7 * 24 * time.Hour

	// StateDirName is the daemon's folder in its user's home: its identity, lock, logs and actors.
	StateDirName = ".acentric-machine"
	// IdentityFileName is the file in the daemon's folder that holds what it enrolled as.
	IdentityFileName = "identity.json"
	// ProvisionFileName is the file in its user's home that an engine puts in a sandbox it
	// makes, with what the sandbox's daemon enrols with.
	ProvisionFileName = ".acentric-provision.json"

	// DefaultPingInterval is how often the daemon tells the engine it is there.
	DefaultPingInterval = 15 * time.Second
	// DefaultSilenceTimeout is how long a connection the engine has said nothing on is kept.
	DefaultSilenceTimeout = 45 * time.Second
	// handshakeTimeout bounds connecting and authenticating.
	handshakeTimeout = 15 * time.Second
)

// DefaultStateDir is the daemon's folder in the home of the user it runs as.
func DefaultStateDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, StateDirName)
}

// DefaultProvisionFile is where a sandbox's provision file is, in the home of the user the daemon runs as.
func DefaultProvisionFile() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ProvisionFileName)
}

// Provision holds the one-time enrollment payload read from ACENTRIC_PROVISION or file.
type Provision struct {
	ServerURL string `json:"serverUrl"`
	MachineID string `json:"machineId"`
	Token     string `json:"token"`
}

// Identity is persisted on disk after Ed25519 enrollment.
type Identity struct {
	ServerURL  string `json:"serverUrl"`
	MachineID  string `json:"machineId"`
	PrivateKey string `json:"privateKey"` // base64 64-byte Ed25519 private key
}

// Options configures a Daemon instance.
type Options struct {
	StateDir      string     // Defaults to ~/.acentric-machine
	BinaryPath    string     // Path to acentric-machine binary for `show`/`tools` symlinks (defaults to os.Executable)
	Version       string     // Reported daemon version (defaults to protocol.Version)
	Provision     *Provision // Optional direct provision payload (overrides env/file)
	ProvisionFile string     // Defaults to ~/.acentric-provision.json
	HTTPClient    *http.Client
	// PingInterval and SilenceTimeout keep the connection honest: the daemon pings the engine,
	// and gives up a connection the engine has been silent on, as after the sandbox slept.
	PingInterval   time.Duration
	SilenceTimeout time.Duration
	// Home is what `~` is for a command: the user's home without it.
	Home string
	// Shell is the shell whose environment commands run in, asked once when the daemon starts
	// (machines/daemon.md). Empty leaves commands the daemon's own environment.
	Shell string
	// StopGrace is how long a command asked to end has before it is killed (5 s).
	StopGrace time.Duration
	// OutputLimit is how many bytes a command may write before it is stopped (256 MiB).
	OutputLimit int64
	// Poll is how often the commands that run are looked at (100 ms).
	Poll time.Duration
	// Program is the daemon's program, which an upgrade replaces: its own without it.
	Program string
	// OnReplaced is called once the program was replaced by an upgrade and the engine told:
	// the daemon is to become the new program (machines/daemon.md).
	OnReplaced func()
}

// Daemon is a running acentric-machine instance.
type Daemon struct {
	opts       Options
	httpClient *http.Client
	identity   Identity
	privKey    ed25519.PrivateKey
	ipcMu      sync.Mutex
	lockPath   string
	lockFile   *os.File
	lockInfo   os.FileInfo
	binDir     string
	ipcPath    string
	ipcLn      net.Listener
	ipcInfo    os.FileInfo
	commands   *commands

	wsMu      sync.Mutex
	ws        *websocket.Conn
	writeMu   sync.Mutex
	proxyMu   sync.Mutex
	proxyWait map[string]chan protocol.DaemonFrame
	proxySeq  atomic.Int64
	// announceMu keeps a connection's hello and the endings sent on it in order: an ending is
	// either in the hello or sent after it, never both.
	announceMu sync.Mutex
	// upgrading is set while an upgrade is taken: one at a time.
	upgrading atomic.Bool

	connected chan struct{}
	connOnce  sync.Once
	stop      context.CancelFunc
}

// Start enrolls (if needed), acquires OS flock, finds the commands on its folder, launches
// local IPC, and connects outbound WS. Commands it finds keep running, and those it starts
// outlive it (machines/daemon.md).
func Start(ctx context.Context, opts Options) (*Daemon, error) {
	if opts.StateDir == "" {
		opts.StateDir = DefaultStateDir()
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = engineClient(30 * time.Second)
	}
	if opts.PingInterval <= 0 {
		opts.PingInterval = DefaultPingInterval
	}
	if opts.SilenceTimeout <= 0 {
		opts.SilenceTimeout = DefaultSilenceTimeout
	}
	if opts.Home == "" {
		opts.Home, _ = os.UserHomeDir()
	}
	if opts.StopGrace <= 0 {
		opts.StopGrace = DefaultStopGrace
	}
	if opts.OutputLimit <= 0 {
		opts.OutputLimit = DefaultOutputLimit
	}
	if opts.Poll <= 0 {
		opts.Poll = 100 * time.Millisecond
	}
	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	for _, sub := range []string{"tasks", "actors", "bin"} {
		if err := os.MkdirAll(filepath.Join(opts.StateDir, sub), 0o700); err != nil {
			return nil, err
		}
	}

	// Acquire kernel flock instance lock (no stale PID files). The file is not inherited by
	// the commands, which outlive the daemon, nor by the program it becomes when it is upgraded,
	// which takes the lock again.
	lockPath := filepath.Join(opts.StateDir, "daemon.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock: %w", err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lf.Close()
		return nil, fmt.Errorf("another acentric-machine instance holds %s: %w", lockPath, err)
	}

	lockInfo, _ := lf.Stat()

	// The socket's path is the same each time the daemon starts on its folder: commands that
	// outlived a daemon reach the next one by it.
	ipcPath := filepath.Join(opts.StateDir, "ipc.sock")
	if len(ipcPath) > 95 {
		sum := sha256.Sum256([]byte(opts.StateDir))
		ipcPath = filepath.Join(os.TempDir(), "am-"+hex.EncodeToString(sum[:8])+".sock")
	}

	d := &Daemon{
		opts:       opts,
		httpClient: opts.HTTPClient,
		lockPath:   lockPath,
		lockFile:   lf,
		lockInfo:   lockInfo,
		binDir:     filepath.Join(opts.StateDir, "bin"),
		ipcPath:    ipcPath,
		proxyWait:  make(map[string]chan protocol.DaemonFrame),
		connected:  make(chan struct{}),
	}
	if d.opts.Version == "" {
		d.opts.Version = protocol.Version
	}

	if err := d.ensureIdentity(ctx); err != nil {
		_ = d.Close()
		return nil, err
	}
	if err := d.installHelperLinks(); err != nil {
		_ = d.Close()
		return nil, err
	}
	environ := OwnEnvironment()
	if opts.Shell != "" {
		program := opts.BinaryPath
		if program == "" {
			program, _ = OwnProgram()
		}
		asked := time.Now()
		if env, err := CaptureEnvironment(opts.Shell, opts.Home, program, EnvironmentWait); err == nil {
			environ = env
			logf("environment read from %s in %d ms", opts.Shell, time.Since(asked).Milliseconds())
		} else {
			logf("the environment could not be read from %s: %v. Commands run in the daemon's own", opts.Shell, err)
		}
	}
	cmds, err := openCommands(commandsOptions{
		dir: filepath.Join(opts.StateDir, "tasks"), home: opts.Home, bin: d.binDir,
		stopGrace: opts.StopGrace, outputMax: opts.OutputLimit, tailBytes: maxTailBytes,
		keep: commandsKept, actorsDir: filepath.Join(opts.StateDir, "actors"), ipcSocket: ipcPath,
		environ: environ, bootMillis: bootMillis,
	})
	if err != nil {
		_ = d.Close()
		return nil, err
	}
	d.commands = cmds
	if err := d.startIPC(); err != nil {
		_ = d.Close()
		return nil, err
	}

	ctx, d.stop = context.WithCancel(ctx)
	go d.watchCommands(ctx)
	go d.connectLoop(ctx)
	return d, nil
}

// logf says what the daemon has to say of itself, on its stderr: a service keeps it.
func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "acentric-machine: "+format+"\n", args...)
}

// watchCommands looks at the commands that run, whether there is a connection or not: what
// ended is stored, and sent when there is one.
func (d *Daemon) watchCommands(ctx context.Context) {
	ticker := time.NewTicker(d.opts.Poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.commands.notify:
		}
		d.announceMu.Lock()
		ended := d.commands.tick()
		for _, e := range ended {
			_ = d.sendWS(ctx, e.frame())
		}
		d.announceMu.Unlock()
	}
}

// WaitConnected blocks until the daemon completes its first Ed25519 WS handshake.
func (d *Daemon) WaitConnected(ctx context.Context) error {
	select {
	case <-d.connected:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close releases IPC socket, WS connection, and flock cleanly. The commands that run go on.
func (d *Daemon) Close() error {
	if d.stop != nil {
		d.stop()
	}
	d.ipcMu.Lock()
	if d.ipcLn != nil {
		_ = d.ipcLn.Close()
		d.ipcLn = nil
		if d.ipcInfo == nil {
			_ = os.Remove(d.ipcPath)
		} else if cur, err := os.Lstat(d.ipcPath); err == nil && os.SameFile(d.ipcInfo, cur) {
			_ = os.Remove(d.ipcPath)
		}
		d.ipcInfo = nil
	}
	d.ipcMu.Unlock()
	d.wsMu.Lock()
	ws := d.ws
	d.ws = nil
	d.wsMu.Unlock()
	if ws != nil {
		_ = ws.Close(websocket.StatusNormalClosure, "daemon closing")
	}
	d.ipcMu.Lock()
	if d.lockFile != nil {
		_ = syscall.Flock(int(d.lockFile.Fd()), syscall.LOCK_UN)
		_ = d.lockFile.Close()
		d.lockFile = nil
		d.lockInfo = nil
	}
	d.ipcMu.Unlock()
	return nil
}

func (d *Daemon) ensureIdentity(ctx context.Context) error {
	if id, priv, ok := readIdentity(d.opts.StateDir); ok {
		d.identity, d.privKey = id, priv
		return nil
	}
	prov, provFileUsed, err := d.loadProvision()
	if err != nil {
		return err
	}
	id, priv, err := enrol(ctx, d.opts.StateDir, prov, d.httpClient)
	if err != nil {
		return err
	}
	// Its token works once, and is of no use to anyone who finds the file.
	if provFileUsed != "" {
		_ = os.Remove(provFileUsed)
	}
	d.identity, d.privKey = id, priv
	return nil
}

// Enrolled says whether a daemon in stateDir has enrolled: it connects with what it kept.
func Enrolled(stateDir string) bool {
	_, _, ok := readIdentity(stateDir)
	return ok
}

func readIdentity(stateDir string) (Identity, ed25519.PrivateKey, bool) {
	raw, err := os.ReadFile(filepath.Join(stateDir, IdentityFileName))
	if err != nil {
		return Identity{}, nil, false
	}
	var id Identity
	if json.Unmarshal(raw, &id) != nil || id.MachineID == "" || id.PrivateKey == "" {
		return Identity{}, nil, false
	}
	priv, err := base64.StdEncoding.DecodeString(id.PrivateKey)
	if err != nil || len(priv) != ed25519.PrivateKeySize {
		return Identity{}, nil, false
	}
	return id, ed25519.PrivateKey(priv), true
}

// Enrol joins this machine to an engine with a one-time provision, and keeps what it enrolled
// as in stateDir: from then on the daemon only connects.
func Enrol(ctx context.Context, stateDir string, prov Provision, client *http.Client) error {
	if client == nil {
		client = engineClient(30 * time.Second)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	_, _, err := enrol(ctx, stateDir, prov, client)
	return err
}

// ReadProvisionFile reads a provision file: { serverUrl, machineId, token }.
func ReadProvisionFile(path string) (Provision, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Provision{}, err
	}
	var p Provision
	if err := json.Unmarshal(raw, &p); err != nil || p.ServerURL == "" || p.MachineID == "" || p.Token == "" {
		return Provision{}, fmt.Errorf("%s is not a file to enrol from", path)
	}
	return p, nil
}

func enrol(ctx context.Context, stateDir string, prov Provision, client *http.Client) (Identity, ed25519.PrivateKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Identity{}, nil, err
	}
	enrolBody, _ := json.Marshal(protocol.EnrolMachineRequest{
		Token:     prov.Token,
		PublicKey: base64.StdEncoding.EncodeToString(pub),
	})
	enrolURL := strings.TrimRight(prov.ServerURL, "/") + "/v1/machines/" + prov.MachineID + "/enrol"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, enrolURL, bytes.NewReader(enrolBody))
	if err != nil {
		return Identity{}, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Identity{}, nil, fmt.Errorf("enrol request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Identity{}, nil, fmt.Errorf("enrol HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	id := Identity{
		ServerURL:  strings.TrimRight(prov.ServerURL, "/"),
		MachineID:  prov.MachineID,
		PrivateKey: base64.StdEncoding.EncodeToString(priv),
	}
	rawID, _ := json.MarshalIndent(id, "", "  ")
	// Written whole and fsynced before rename: a daemon that stops part way is not left with half an identity.
	idPath := filepath.Join(stateDir, IdentityFileName)
	tmp := idPath + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return Identity{}, nil, err
	}
	if _, err := f.Write(rawID); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return Identity{}, nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return Identity{}, nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return Identity{}, nil, err
	}
	if err := os.Rename(tmp, idPath); err != nil {
		_ = os.Remove(tmp)
		return Identity{}, nil, err
	}
	return id, priv, nil
}

func (d *Daemon) loadProvision() (Provision, string, error) {
	if d.opts.Provision != nil {
		return *d.opts.Provision, "", nil
	}
	if env := strings.TrimSpace(os.Getenv("ACENTRIC_PROVISION")); env != "" {
		raw := []byte(env)
		if !strings.HasPrefix(env, "{") {
			if dec, err := base64.StdEncoding.DecodeString(env); err == nil {
				raw = dec
			}
		}
		var p Provision
		if err := json.Unmarshal(raw, &p); err != nil {
			return Provision{}, "", fmt.Errorf("parse ACENTRIC_PROVISION: %w", err)
		}
		return p, "", nil
	}
	pf := d.opts.ProvisionFile
	if pf == "" {
		pf = DefaultProvisionFile()
	}
	raw, err := os.ReadFile(pf)
	if err != nil {
		return Provision{}, "", fmt.Errorf("no identity or provision found (%s): %w", pf, err)
	}
	var p Provision
	if err := json.Unmarshal(raw, &p); err != nil {
		return Provision{}, "", fmt.Errorf("parse provision file %s: %w", pf, err)
	}
	return p, pf, nil
}

func (d *Daemon) installHelperLinks() error {
	bin := d.opts.BinaryPath
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil
		}
		bin = exe
	}
	if _, err := os.Stat(bin); err != nil {
		return nil
	}
	for _, name := range []string{"show", "tools"} {
		link := filepath.Join(d.binDir, name)
		_ = os.Remove(link)
		if err := os.Symlink(bin, link); err != nil {
			return err
		}
	}
	return nil
}

func (d *Daemon) startIPC() error {
	d.ipcMu.Lock()
	defer d.ipcMu.Unlock()
	return d.startIPCLocked()
}

func (d *Daemon) startIPCLocked() error {
	_ = os.Remove(d.ipcPath)
	ln, err := net.Listen("unix", d.ipcPath)
	if err != nil {
		return fmt.Errorf("listen ipc %s: %w", d.ipcPath, err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		// We manage unlinking explicitly (checking os.SameFile) so closing a retired listener
		// after a mount swap never unlinks the newly bound socket at the same path.
		ul.SetUnlinkOnClose(false)
	}
	_ = os.Chmod(d.ipcPath, 0o600)
	info, _ := os.Lstat(d.ipcPath)
	d.ipcLn = ln
	d.ipcInfo = info
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go d.handleIPCConn(conn)
		}
	}()
	return nil
}

// refreshMounts detects when the daemon's state directory was swapped underneath it (for example
// during Boat's lazy home-directory hydration mount transition) and rebinds daemon.lock and
// ipc.sock on the active mount so `show`, `tools`, and duplicate-daemon locking stay healthy.
func (d *Daemon) refreshMounts() {
	d.ipcMu.Lock()
	defer d.ipcMu.Unlock()
	swapped := false
	if d.lockFile != nil && d.lockInfo != nil && d.lockPath != "" {
		cur, err := os.Stat(d.lockPath)
		if err != nil || !os.SameFile(d.lockInfo, cur) {
			if nf, nerr := os.OpenFile(d.lockPath, os.O_CREATE|os.O_RDWR, 0o600); nerr == nil {
				if syscall.Flock(int(nf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
					old := d.lockFile
					d.lockFile = nf
					d.lockInfo, _ = nf.Stat()
					_ = syscall.Flock(int(old.Fd()), syscall.LOCK_UN)
					_ = old.Close()
					swapped = true
					logf("re-acquired daemon.lock after mount swap")
				} else {
					_ = nf.Close()
				}
			}
		}
	}
	if d.ipcLn != nil && d.ipcInfo != nil {
		cur, err := os.Lstat(d.ipcPath)
		if err != nil || !os.SameFile(d.ipcInfo, cur) {
			oldLn := d.ipcLn
			if err := d.startIPCLocked(); err == nil {
				_ = oldLn.Close()
				swapped = true
				logf("rebound IPC socket %s after mount swap", d.ipcPath)
			}
		}
	}
	if swapped {
		_ = d.installHelperLinks()
	}
}

func (d *Daemon) handleIPCConn(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 16<<20)
	if !scanner.Scan() {
		return
	}
	var req ipcRequest
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		writeIPCResp(conn, ipcResponse{Error: "invalid IPC request"})
		return
	}

	meta, dir, ok := d.commands.byToken(req.Token)
	if !ok {
		writeIPCResp(conn, ipcResponse{Error: "invalid or expired command token"})
		return
	}

	switch req.Op {
	case "show":
		for _, p := range req.Paths {
			if err := d.commands.showImage(dir, p); err != nil {
				writeIPCResp(conn, ipcResponse{Error: err.Error()})
				return
			}
		}
		writeIPCResp(conn, ipcResponse{OK: true})
	case "tools":
		if !meta.HasTools {
			writeIPCResp(conn, ipcResponse{Error: "tools CLI is not enabled for this command"})
			return
		}
		if req.ToolReq == nil {
			writeIPCResp(conn, ipcResponse{Error: "missing toolReq"})
			return
		}
		toolReq := *req.ToolReq
		toolReq.ActorID = meta.ActorID
		raw, err := d.forwardToolProxy(context.Background(), toolReq)
		if err != nil {
			writeIPCResp(conn, ipcResponse{Error: err.Error()})
			return
		}
		writeIPCResp(conn, ipcResponse{OK: true, Result: raw})
	default:
		writeIPCResp(conn, ipcResponse{Error: "unknown IPC op: " + req.Op})
	}
}

func (d *Daemon) failAllProxy(msg string) {
	d.proxyMu.Lock()
	pending := d.proxyWait
	d.proxyWait = make(map[string]chan protocol.DaemonFrame)
	d.proxyMu.Unlock()
	for id, ch := range pending {
		ch <- protocol.DaemonFrame{Type: "tool_proxy_result", ID: id, Error: msg}
	}
}

func (d *Daemon) forwardToolProxy(ctx context.Context, req protocol.DaemonToolProxyRequest) (json.RawMessage, error) {
	id := fmt.Sprintf("tp_%d", d.proxySeq.Add(1))
	ch := make(chan protocol.DaemonFrame, 1)
	d.proxyMu.Lock()
	d.proxyWait[id] = ch
	d.proxyMu.Unlock()

	if err := d.sendWS(ctx, protocol.DaemonFrame{
		Type:    "tool_proxy",
		ID:      id,
		ToolReq: &req,
	}); err != nil {
		d.proxyMu.Lock()
		delete(d.proxyWait, id)
		d.proxyMu.Unlock()
		return nil, err
	}

	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	select {
	case resp := <-ch:
		if resp.Error != "" {
			return nil, errors.New(resp.Error)
		}
		return resp.ToolResp, nil
	case <-timer.C:
		d.proxyMu.Lock()
		delete(d.proxyWait, id)
		d.proxyMu.Unlock()
		return nil, errors.New("tool proxy request timed out")
	case <-ctx.Done():
		d.proxyMu.Lock()
		delete(d.proxyWait, id)
		d.proxyMu.Unlock()
		return nil, ctx.Err()
	}
}

func (d *Daemon) connectLoop(ctx context.Context) {
	backoff := 200 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		err := d.connectOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff = min(backoff*2, 5*time.Second)
		} else {
			backoff = 200 * time.Millisecond
		}
	}
}

func (d *Daemon) connectOnce(ctx context.Context) error {
	wsURL := strings.Replace(d.identity.ServerURL, "http://", "ws://", 1)
	wsURL = strings.Replace(wsURL, "https://", "wss://", 1)
	wsURL += "/v1/machines/" + d.identity.MachineID + "/connect"

	hsCtx, hsCancel := context.WithTimeout(ctx, handshakeTimeout)
	defer hsCancel()
	ws, _, err := websocket.Dial(hsCtx, wsURL, &websocket.DialOptions{HTTPClient: d.httpClient})
	if err != nil {
		return err
	}
	ws.SetReadLimit(32 << 20)

	// 1. Read challenge nonce.
	_, raw, err := ws.Read(hsCtx)
	if err != nil {
		_ = ws.CloseNow()
		return err
	}
	var chal protocol.DaemonFrame
	if err := json.Unmarshal(raw, &chal); err != nil || chal.Type != "challenge" {
		_ = ws.Close(websocket.StatusPolicyViolation, "expected challenge")
		return errors.New("unexpected handshake frame")
	}

	// 2. Sign nonce with Ed25519 private key and send auth + host info.
	sig := ed25519.Sign(d.privKey, []byte(chal.Nonce))
	home, _ := os.UserHomeDir()
	host, _ := os.Hostname()
	d.wsMu.Lock()
	ver := d.opts.Version
	d.wsMu.Unlock()
	authFrame := protocol.DaemonFrame{
		Type:      "auth",
		Signature: base64.StdEncoding.EncodeToString(sig),
		Info: &protocol.DaemonInfo{
			OS:       runtime.GOOS,
			Arch:     runtime.GOARCH,
			Home:     home,
			Hostname: host,
			Version:  ver,
		},
	}
	b, _ := json.Marshal(authFrame)
	if err := ws.Write(hsCtx, websocket.MessageText, b); err != nil {
		_ = ws.Close(websocket.StatusInternalError, "write auth")
		return err
	}

	// 3. Wait for ready.
	_, raw, err = ws.Read(hsCtx)
	if err != nil {
		_ = ws.CloseNow()
		return err
	}
	var ready protocol.DaemonFrame
	if err := json.Unmarshal(raw, &ready); err != nil || ready.Type != "ready" {
		_ = ws.Close(websocket.StatusPolicyViolation, "auth rejected")
		return fmt.Errorf("auth rejected: %s", ready.Error)
	}

	// What the machine has is said first: the commands that run, and each ending the engine
	// has not acknowledged, which it is sent again (machines/daemon.md).
	d.announceMu.Lock()
	hello := protocol.DaemonFrame{Type: "hello", Running: d.commands.runningRefs()}
	unacked := d.commands.unackedEndings()
	for _, e := range unacked {
		hello.Ended = append(hello.Ended, protocol.DaemonCommandRef{ActorID: e.ActorID, Task: e.Task})
	}
	announced := writeFrame(ctx, ws, hello)
	for _, e := range unacked {
		if announced != nil {
			break
		}
		announced = writeFrame(ctx, ws, e.frame())
	}
	if announced == nil {
		d.wsMu.Lock()
		d.ws = ws
		d.wsMu.Unlock()
	}
	d.announceMu.Unlock()
	if announced != nil {
		_ = ws.CloseNow()
		return announced
	}
	d.refreshMounts()
	d.connOnce.Do(func() { close(d.connected) })

	defer func() {
		d.wsMu.Lock()
		if d.ws == ws {
			d.ws = nil
		}
		d.wsMu.Unlock()
		d.failAllProxy("daemon websocket disconnected")
		_ = ws.Close(websocket.StatusNormalClosure, "closed")
	}()

	// The engine answers every ping: a connection it says nothing on for the silence timeout is
	// dead, as one from before the sandbox slept is, and is given up so that a new one is made.
	var heard atomic.Int64
	heard.Store(time.Now().UnixNano())
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go d.watchConnection(watchCtx, ws, &heard)

	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return err
		}
		heard.Store(time.Now().UnixNano())
		var f protocol.DaemonFrame
		if err := json.Unmarshal(data, &f); err != nil {
			continue
		}
		switch f.Type {
		case "exec":
			d.handleExec(ctx, f)
		case "stop_cmd":
			_ = d.commands.stop(f.ActorID, f.Task, "stop")
		case "ack":
			d.commands.acked(f.ActorID, f.Task)
		case "file_read":
			go d.handleFileRead(ctx, f)
		case "file_write":
			go d.handleFileWrite(ctx, f)
		case "upgrade":
			go d.handleUpgrade(ctx, f)
		case "tool_proxy_result":
			d.proxyMu.Lock()
			ch := d.proxyWait[f.ID]
			delete(d.proxyWait, f.ID)
			d.proxyMu.Unlock()
			if ch != nil {
				ch <- f
			}
		}
	}
}

// watchConnection pings the engine, and closes the connection once the engine has been silent
// on it for the silence timeout.
func (d *Daemon) watchConnection(ctx context.Context, ws *websocket.Conn, heard *atomic.Int64) {
	tick := min(d.opts.PingInterval, d.opts.SilenceTimeout/3)
	ticker := time.NewTicker(max(tick, 10*time.Millisecond))
	defer ticker.Stop()
	pinged := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if now.Sub(time.Unix(0, heard.Load())) > d.opts.SilenceTimeout {
				_ = ws.CloseNow() // the engine would not answer a close
				return
			}
			if now.Sub(pinged) >= d.opts.PingInterval {
				pinged = now
				pingCtx, cancel := context.WithTimeout(ctx, d.opts.SilenceTimeout)
				_ = d.sendWS(pingCtx, protocol.DaemonFrame{Type: "ping"})
				cancel()
			}
		}
	}
}

// handleUpgrade takes the engine's build in place of this one, answers, and has the daemon
// become it (machines/daemon.md).
func (d *Daemon) handleUpgrade(ctx context.Context, f protocol.DaemonFrame) {
	answer := func(frame protocol.DaemonFrame) {
		frame.Type, frame.ID = "upgrade_result", f.ID
		_ = d.sendWS(context.Background(), frame)
	}
	if !d.upgrading.CompareAndSwap(false, true) {
		answer(protocol.DaemonFrame{Error: "an upgrade is under way already"})
		return
	}
	program := d.opts.Program
	if program == "" {
		var err error
		if program, err = OwnProgram(); err != nil {
			d.upgrading.Store(false)
			answer(protocol.DaemonFrame{Error: err.Error()})
			return
		}
	}
	client := &http.Client{Transport: d.httpClient.Transport, Timeout: 10 * time.Minute}
	url := f.URL
	// A path is of the engine the daemon enrolled with.
	if strings.HasPrefix(url, "/") {
		url = d.identity.ServerURL + url
	}
	updated, err := fetchProgram(ctx, client, url, program, f.SHA256)
	if err != nil {
		d.upgrading.Store(false)
		answer(protocol.DaemonFrame{Error: err.Error()})
		return
	}
	d.wsMu.Lock()
	version := d.opts.Version
	d.wsMu.Unlock()
	answer(protocol.DaemonFrame{Updated: updated, Version: version})
	if !updated {
		d.upgrading.Store(false)
		return
	}
	logf("the program was replaced by the engine's build: it starts again as that")
	if d.opts.OnReplaced != nil {
		d.opts.OnReplaced()
	}
}

// writeFrame writes one frame on a connection that is not yet the daemon's own.
func writeFrame(ctx context.Context, ws *websocket.Conn, frame protocol.DaemonFrame) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	return ws.Write(ctx, websocket.MessageText, raw)
}

func (d *Daemon) sendWS(ctx context.Context, frame protocol.DaemonFrame) error {
	d.wsMu.Lock()
	ws := d.ws
	d.wsMu.Unlock()
	if ws == nil {
		return errors.New("daemon websocket disconnected")
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	return ws.Write(ctx, websocket.MessageText, raw)
}

// handleExec starts a command, and answers once it runs, with where its output goes. Its
// ending is sent when it ends (machines/daemon.md).
func (d *Daemon) handleExec(ctx context.Context, f protocol.DaemonFrame) {
	d.refreshMounts()
	logPath, err := d.commands.run(f)
	if err != nil {
		_ = d.sendWS(ctx, protocol.DaemonFrame{Type: "exec_started", ID: f.ID, ActorID: f.ActorID, Task: f.Task, Error: err.Error()})
		return
	}
	_ = d.sendWS(ctx, protocol.DaemonFrame{Type: "exec_started", ID: f.ID, ActorID: f.ActorID, Task: f.Task, Log: logPath})
}

func (d *Daemon) handleFileRead(_ context.Context, f protocol.DaemonFrame) {
	path := expandHomeIn(d.opts.Home, f.Path)
	file, err := os.Open(path)
	if err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_read_result", ID: f.ID, Error: err.Error()})
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_read_result", ID: f.ID, Error: err.Error()})
		return
	}
	if info.IsDir() {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_read_result", ID: f.ID, Error: fmt.Sprintf("read %s: is a directory", path)})
		return
	}

	if f.From > 0 {
		if _, err := file.Seek(f.From, io.SeekStart); err != nil {
			_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_read_result", ID: f.ID, Error: err.Error()})
			return
		}
	}
	maxRead := f.Max
	if maxRead <= 0 || maxRead > protocol.BundleFilePartBytes {
		maxRead = protocol.BundleFilePartBytes
	}
	var data []byte
	if info.Mode().IsRegular() && info.Size() > 0 {
		rem := info.Size() - f.From
		if rem > 0 {
			alloc := maxRead
			if rem < alloc {
				alloc = rem
			}
			buf := make([]byte, alloc)
			n, err := io.ReadFull(file, buf)
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_read_result", ID: f.ID, Error: err.Error()})
				return
			}
			data = buf[:n]
		}
	} else {
		// Virtual files (e.g. Linux /proc/*, /sys/*) report IsRegular()==true with Size()==0,
		// so read dynamically up to maxRead instead of skipping or preallocating 8 MiB.
		var err error
		data, err = io.ReadAll(io.LimitReader(file, maxRead))
		if err != nil {
			_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_read_result", ID: f.ID, Error: err.Error()})
			return
		}
	}
	_ = d.sendWS(context.Background(), protocol.DaemonFrame{
		Type: "file_read_result",
		ID:   f.ID,
		Size: info.Size(),
		Data: base64.StdEncoding.EncodeToString(data),
	})
}

func (d *Daemon) handleFileWrite(_ context.Context, f protocol.DaemonFrame) {
	path := expandHomeIn(d.opts.Home, f.Path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_write_result", ID: f.ID, Error: err.Error()})
		return
	}
	data, err := base64.StdEncoding.DecodeString(f.Data)
	if err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_write_result", ID: f.ID, Error: err.Error()})
		return
	}
	flags := os.O_CREATE | os.O_WRONLY
	if f.From == 0 {
		flags |= os.O_TRUNC
	}
	file, err := os.OpenFile(path, flags, 0o644)
	if err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_write_result", ID: f.ID, Error: err.Error()})
		return
	}
	defer file.Close()
	if f.From > 0 {
		if _, err := file.Seek(f.From, io.SeekStart); err != nil {
			_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_write_result", ID: f.ID, Error: err.Error()})
			return
		}
	}
	if _, err := file.Write(data); err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_write_result", ID: f.ID, Error: err.Error()})
		return
	}
	info, _ := file.Stat()
	var size int64
	if info != nil {
		size = info.Size()
	}
	_ = d.sendWS(context.Background(), protocol.DaemonFrame{
		Type: "file_write_result",
		ID:   f.ID,
		Size: size,
	})
}

func detectImageMediaType(data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}):
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	default:
		return ""
	}
}
