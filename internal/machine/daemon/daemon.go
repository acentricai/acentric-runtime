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
	"os/exec"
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
	maxShownImages   = 5
	maxImageBytes    = 5 << 20 // 5 MiB
	maxTailBytes     = 16 << 10
	defaultTimeoutMs = 60_000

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
}

type runningCmd struct {
	actorID  string
	hasTools bool
	cancel   context.CancelFunc
	pgid     int
	imgMu    sync.Mutex
	images   []protocol.ShownImage
}

// Daemon is a running acentric-machine instance.
type Daemon struct {
	opts       Options
	httpClient *http.Client
	identity   Identity
	privKey    ed25519.PrivateKey
	lockFile   *os.File
	binDir     string
	ipcPath    string
	ipcLn      net.Listener

	wsMu      sync.Mutex
	ws        *websocket.Conn
	writeMu   sync.Mutex
	proxyMu   sync.Mutex
	proxyWait map[string]chan protocol.DaemonFrame
	proxySeq  atomic.Int64

	cmdMu     sync.Mutex
	byToken   map[string]*runningCmd
	byCmdID   map[string]*runningCmd
	connected chan struct{}
	connOnce  sync.Once
}

// Start enrolls (if needed), acquires OS flock, launches local IPC, and connects outbound WS.
func Start(ctx context.Context, opts Options) (*Daemon, error) {
	if opts.StateDir == "" {
		opts.StateDir = DefaultStateDir()
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if opts.PingInterval <= 0 {
		opts.PingInterval = DefaultPingInterval
	}
	if opts.SilenceTimeout <= 0 {
		opts.SilenceTimeout = DefaultSilenceTimeout
	}
	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	for _, sub := range []string{"logs", "actors", "bin"} {
		if err := os.MkdirAll(filepath.Join(opts.StateDir, sub), 0o700); err != nil {
			return nil, err
		}
	}

	// Acquire kernel flock instance lock (no stale PID files).
	lockPath := filepath.Join(opts.StateDir, "daemon.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock: %w", err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lf.Close()
		return nil, fmt.Errorf("another acentric-machine instance holds %s: %w", lockPath, err)
	}

	ipcPath := filepath.Join(opts.StateDir, "ipc.sock")
	if len(ipcPath) > 95 {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		ipcPath = filepath.Join("/tmp", "am-"+hex.EncodeToString(b)+".sock")
	}

	d := &Daemon{
		opts:       opts,
		httpClient: opts.HTTPClient,
		lockFile:   lf,
		binDir:     filepath.Join(opts.StateDir, "bin"),
		ipcPath:    ipcPath,
		proxyWait:  make(map[string]chan protocol.DaemonFrame),
		byToken:    make(map[string]*runningCmd),
		byCmdID:    make(map[string]*runningCmd),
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
	if err := d.startIPC(); err != nil {
		_ = d.Close()
		return nil, err
	}

	go d.connectLoop(ctx)
	return d, nil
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

// Close releases IPC socket, WS connection, and flock cleanly.
func (d *Daemon) Close() error {
	if d.ipcLn != nil {
		_ = d.ipcLn.Close()
		_ = os.Remove(d.ipcPath)
	}
	d.wsMu.Lock()
	if d.ws != nil {
		_ = d.ws.Close(websocket.StatusNormalClosure, "daemon closing")
		d.ws = nil
	}
	d.wsMu.Unlock()
	if d.lockFile != nil {
		_ = syscall.Flock(int(d.lockFile.Fd()), syscall.LOCK_UN)
		_ = d.lockFile.Close()
		d.lockFile = nil
	}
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
		client = &http.Client{Timeout: 30 * time.Second}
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
	// Written whole or not at all: a daemon that stops part way is not left with half an identity.
	idPath := filepath.Join(stateDir, IdentityFileName)
	tmp := idPath + ".new"
	if err := os.WriteFile(tmp, rawID, 0o600); err != nil {
		return Identity{}, nil, err
	}
	if err := os.Rename(tmp, idPath); err != nil {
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
	_ = os.Remove(d.ipcPath)
	ln, err := net.Listen("unix", d.ipcPath)
	if err != nil {
		return fmt.Errorf("listen ipc %s: %w", d.ipcPath, err)
	}
	_ = os.Chmod(d.ipcPath, 0o600)
	d.ipcLn = ln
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

	d.cmdMu.Lock()
	rc := d.byToken[req.Token]
	d.cmdMu.Unlock()
	if rc == nil {
		writeIPCResp(conn, ipcResponse{Error: "invalid or expired command token"})
		return
	}

	switch req.Op {
	case "show":
		if err := d.captureShownImages(rc, req.Paths); err != nil {
			writeIPCResp(conn, ipcResponse{Error: err.Error()})
			return
		}
		writeIPCResp(conn, ipcResponse{OK: true})
	case "tools":
		if !rc.hasTools {
			writeIPCResp(conn, ipcResponse{Error: "tools CLI is not enabled for this command"})
			return
		}
		if req.ToolReq == nil {
			writeIPCResp(conn, ipcResponse{Error: "missing toolReq"})
			return
		}
		toolReq := *req.ToolReq
		toolReq.ActorID = rc.actorID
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

func (d *Daemon) captureShownImages(rc *runningCmd, paths []string) error {
	for _, p := range paths {
		rc.imgMu.Lock()
		count := len(rc.images)
		rc.imgMu.Unlock()
		if count >= maxShownImages {
			return fmt.Errorf("at most %d images may be shown per command", maxShownImages)
		}
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		if info.Size() > maxImageBytes {
			return fmt.Errorf("%s exceeds 5 MiB image limit", p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		mt := detectImageMediaType(data)
		if mt == "" {
			return fmt.Errorf("%s is not a supported PNG, JPEG, GIF, or WebP image", p)
		}
		rc.imgMu.Lock()
		rc.images = append(rc.images, protocol.ShownImage{
			Path:      p,
			MediaType: mt,
			Data:      base64.StdEncoding.EncodeToString(data),
		})
		rc.imgMu.Unlock()
	}
	return nil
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

	select {
	case resp := <-ch:
		if resp.Error != "" {
			return nil, errors.New(resp.Error)
		}
		return resp.ToolResp, nil
	case <-time.After(60 * time.Second):
		d.proxyMu.Lock()
		delete(d.proxyWait, id)
		d.proxyMu.Unlock()
		return nil, errors.New("tool proxy request timed out")
	case <-ctx.Done():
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

	d.wsMu.Lock()
	d.ws = ws
	d.wsMu.Unlock()
	d.connOnce.Do(func() { close(d.connected) })

	defer func() {
		d.wsMu.Lock()
		if d.ws == ws {
			d.ws = nil
		}
		d.wsMu.Unlock()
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
			go d.handleExec(ctx, f)
		case "stop_cmd":
			d.handleStopCmd(f.ID)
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

func (d *Daemon) handleUpgrade(ctx context.Context, f protocol.DaemonFrame) {
	if strings.TrimSpace(f.URL) == "" {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "upgrade_result", ID: f.ID, Error: "upgrade URL is required"})
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "upgrade_result", ID: f.ID, Error: err.Error()})
		return
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "upgrade_result", ID: f.ID, Error: err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "upgrade_result", ID: f.ID, Error: fmt.Sprintf("download HTTP %d", resp.StatusCode)})
		return
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 128<<20))
	if err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "upgrade_result", ID: f.ID, Error: err.Error()})
		return
	}
	sum := sha256.Sum256(data)
	gotHex := hex.EncodeToString(sum[:])
	if f.SHA256 != "" && !strings.EqualFold(gotHex, strings.TrimSpace(f.SHA256)) {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{
			Type:  "upgrade_result",
			ID:    f.ID,
			Error: fmt.Sprintf("sha256 mismatch: got %s expected %s", gotHex, f.SHA256),
		})
		return
	}
	// Atomically stage the verified binary inside StateDir/bin/acentric-machine.staged.
	staged := filepath.Join(d.binDir, "acentric-machine.staged")
	if err := os.WriteFile(staged, data, 0o755); err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "upgrade_result", ID: f.ID, Error: err.Error()})
		return
	}
	newVer := f.Version
	if newVer == "" {
		newVer = protocol.Version
	}
	d.wsMu.Lock()
	d.opts.Version = newVer
	d.wsMu.Unlock()

	_ = d.sendWS(context.Background(), protocol.DaemonFrame{
		Type:    "upgrade_result",
		ID:      f.ID,
		Version: newVer,
	})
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

func (d *Daemon) handleExec(ctx context.Context, f protocol.DaemonFrame) {
	timeoutMs := f.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = defaultTimeoutMs
	}
	cmdCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	tokBytes := make([]byte, 16)
	_, _ = rand.Read(tokBytes)
	cmdToken := hex.EncodeToString(tokBytes)

	rc := &runningCmd{
		actorID:  f.ActorID,
		hasTools: f.HasTools,
		cancel:   cancel,
	}
	d.cmdMu.Lock()
	d.byToken[cmdToken] = rc
	if f.ID != "" {
		d.byCmdID[f.ID] = rc
	}
	d.cmdMu.Unlock()
	defer func() {
		d.cmdMu.Lock()
		delete(d.byToken, cmdToken)
		if f.ID != "" {
			delete(d.byCmdID, f.ID)
		}
		d.cmdMu.Unlock()
	}()

	cwd := expandHome(f.Cwd)
	if cwd == "" {
		cwd, _ = os.UserHomeDir()
	}

	env := append([]string(nil), os.Environ()...)
	// Prepend binDir so `show` and `tools` symlinks are on PATH.
	pathVal := d.binDir + string(os.PathListSeparator) + os.Getenv("PATH")
	env = setEnvVar(env, "PATH", pathVal)
	env = setEnvVar(env, "ACENTRIC_IPC_SOCKET", d.ipcPath)
	env = setEnvVar(env, "ACENTRIC_CMD_TOKEN", cmdToken)

	if f.ActorID != "" {
		actorDir := filepath.Join(d.opts.StateDir, "actors", f.ActorID)
		_ = os.MkdirAll(actorDir, 0o700)
		env = setEnvVar(env, "ACTOR_DIR", actorDir)
	}
	for k, v := range f.Env {
		env = setEnvVar(env, k, v)
	}

	logID := f.ID
	if logID == "" {
		logID = cmdToken[:8]
	}
	logPath := filepath.Join(d.opts.StateDir, "logs", logID+".log")

	cmd := exec.CommandContext(cmdCtx, "bash", "-c", f.Command)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var stdoutBuf, stderrBuf, combinedBuf bytes.Buffer
	cmd.Stdout = io.MultiWriter(&stdoutBuf, &combinedBuf)
	cmd.Stderr = io.MultiWriter(&stderrBuf, &combinedBuf)

	start := time.Now()
	if err := cmd.Start(); err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "exec_result", ID: f.ID, Error: err.Error()})
		return
	}
	d.cmdMu.Lock()
	rc.pgid = cmd.Process.Pid
	d.cmdMu.Unlock()

	waitErr := cmd.Wait()
	ranMs := time.Since(start).Milliseconds()

	combined := combinedBuf.Bytes()
	_ = os.WriteFile(logPath, combined, 0o600)

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	tail := string(combined)
	if len(tail) > maxTailBytes {
		tail = tail[len(tail)-maxTailBytes:]
	}
	lines := bytes.Count(combined, []byte{'\n'})
	if len(combined) > 0 && combined[len(combined)-1] != '\n' {
		lines++
	}

	rc.imgMu.Lock()
	imgs := append([]protocol.ShownImage(nil), rc.images...)
	rc.imgMu.Unlock()

	_ = d.sendWS(context.Background(), protocol.DaemonFrame{
		Type:   "exec_result",
		ID:     f.ID,
		Exit:   &exitCode,
		RanMs:  ranMs,
		Bytes:  int64(len(combined)),
		Lines:  lines,
		Tail:   tail,
		Stdout: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
		Log:    logPath,
		Images: imgs,
	})
}

func (d *Daemon) handleStopCmd(cmdID string) {
	d.cmdMu.Lock()
	rc := d.byCmdID[cmdID]
	var pgid int
	if rc != nil {
		pgid = rc.pgid
	}
	d.cmdMu.Unlock()
	if rc == nil {
		return
	}
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	rc.cancel()
}

func (d *Daemon) handleFileRead(_ context.Context, f protocol.DaemonFrame) {
	path := expandHome(f.Path)
	info, err := os.Stat(path)
	if err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_read_result", ID: f.ID, Error: err.Error()})
		return
	}
	file, err := os.Open(path)
	if err != nil {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_read_result", ID: f.ID, Error: err.Error()})
		return
	}
	defer file.Close()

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
	buf := make([]byte, maxRead)
	n, err := io.ReadFull(file, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		_ = d.sendWS(context.Background(), protocol.DaemonFrame{Type: "file_read_result", ID: f.ID, Error: err.Error()})
		return
	}
	_ = d.sendWS(context.Background(), protocol.DaemonFrame{
		Type: "file_read_result",
		ID:   f.ID,
		Size: info.Size(),
		Data: base64.StdEncoding.EncodeToString(buf[:n]),
	})
}

func (d *Daemon) handleFileWrite(_ context.Context, f protocol.DaemonFrame) {
	path := expandHome(f.Path)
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

func expandHome(p string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	if !filepath.IsAbs(p) {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p)
	}
	return p
}

func setEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	for i, e := range env {
		if strings.HasPrefix(e, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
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
