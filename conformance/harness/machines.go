package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/executors"
	fakeexec "github.com/acentricai/acentric-runtime/internal/executors/fake"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/machines/daemon"
	"github.com/acentricai/acentric-runtime/internal/machines/sandbox"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

var (
	buildDaemonOnce sync.Once
	daemonBinPath   string
	daemonBinErr    error
)

// MachineBinaryPath builds cmd/acentric-machine once per test run so `show` and `tools`
// symlinks execute the real compiled multi-call Go binary inside bash commands.
func MachineBinaryPath(t *testing.T) string {
	t.Helper()
	buildDaemonOnce.Do(func() {
		dir, err := os.MkdirTemp("", "acentric-machine-bin-*")
		if err != nil {
			daemonBinErr = err
			return
		}
		out := filepath.Join(dir, "acentric-machine")
		cmd := exec.Command("go", "build", "-o", out, "github.com/acentricai/acentric-runtime/cmd/acentric-machine")
		if b, err := cmd.CombinedOutput(); err != nil {
			daemonBinErr = execError(string(b), err)
			return
		}
		daemonBinPath = out
	})
	if daemonBinErr != nil {
		t.Fatalf("build acentric-machine binary: %v", daemonBinErr)
	}
	return daemonBinPath
}

type buildErr struct {
	out string
	err error
}

func (e buildErr) Error() string { return e.err.Error() + ": " + e.out }
func execError(out string, err error) error {
	return buildErr{out: out, err: err}
}

// LoopbackDaemon wraps a real in-process acentric-machine daemon instance bound to a Runtime.
type LoopbackDaemon struct {
	StateDir string
	// Program is the program an upgrade replaces, when the daemon has one of its own.
	Program string
	mu      sync.Mutex
	d       *daemon.Daemon
	cancel  context.CancelFunc
}

func (ld *LoopbackDaemon) set(d *daemon.Daemon, cancel context.CancelFunc) {
	ld.mu.Lock()
	defer ld.mu.Unlock()
	ld.d, ld.cancel = d, cancel
}

func (ld *LoopbackDaemon) current() *daemon.Daemon {
	ld.mu.Lock()
	defer ld.mu.Unlock()
	return ld.d
}

// Stop disconnects and shuts down the loopback daemon cleanly (releasing flock). The commands it
// started go on: a daemon started again on its folder finds them.
func (ld *LoopbackDaemon) Stop() {
	if ld == nil {
		return
	}
	ld.mu.Lock()
	d, cancel := ld.d, ld.cancel
	ld.d, ld.cancel = nil, nil
	ld.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if d != nil {
		_ = d.Close()
	}
}

// StartLoopbackDaemon enrolls (using the one-time token) and connects a real acentric-machine daemon.
func (r *Runtime) StartLoopbackDaemon(t *testing.T, machineID, token string) *LoopbackDaemon {
	t.Helper()
	return r.StartLoopbackDaemonInDir(t, t.TempDir(), &daemon.Provision{
		ServerURL: r.BaseURL,
		MachineID: machineID,
		Token:     token,
	})
}

// StartLoopbackDaemonInDir starts a real acentric-machine daemon using stateDir and optional provision payload.
func (r *Runtime) StartLoopbackDaemonInDir(t *testing.T, stateDir string, prov *daemon.Provision) *LoopbackDaemon {
	t.Helper()
	return r.startLoopbackDaemon(t, daemon.Options{StateDir: stateDir, Provision: prov})
}

// DaemonSetup is a loopback daemon's folder and the user it runs for.
type DaemonSetup struct {
	StateDir string
	// Home is the user's home: the test's own without it.
	Home string
	// Shell is the user's login shell, whose environment commands run in: the daemon's own
	// environment without it.
	Shell string
	// MachineID and Token enrol it, for one that has not.
	MachineID, Token string
}

// StartLoopbackDaemonAs starts a real acentric-machine daemon as setup says, and waits for it to
// connect.
func (r *Runtime) StartLoopbackDaemonAs(t *testing.T, setup DaemonSetup) *LoopbackDaemon {
	t.Helper()
	opts := daemon.Options{StateDir: setup.StateDir, Home: setup.Home, Shell: setup.Shell}
	if setup.Token != "" {
		opts.Provision = &daemon.Provision{ServerURL: r.BaseURL, MachineID: setup.MachineID, Token: setup.Token}
	}
	return r.startLoopbackDaemon(t, opts)
}

// startLoopbackDaemon starts a real acentric-machine daemon with opts, its programs being the
// built ones unless opts says otherwise, and waits for it to connect.
func (r *Runtime) startLoopbackDaemon(t *testing.T, opts daemon.Options) *LoopbackDaemon {
	t.Helper()
	if opts.BinaryPath == "" {
		opts.BinaryPath = MachineBinaryPath(t)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d, err := daemon.Start(ctx, opts)
	if err != nil {
		cancel()
		t.Fatalf("start loopback daemon: %v", err)
	}
	ld := &LoopbackDaemon{StateDir: opts.StateDir}
	ld.set(d, cancel)
	t.Cleanup(ld.Stop)

	waitCtx, wCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wCancel()
	if err := d.WaitConnected(waitCtx); err != nil {
		t.Fatalf("daemon WaitConnected: %v", err)
	}
	return ld
}

// TryStartDuplicateDaemon attempts to start a second daemon against the same StateDir to verify OS flock exclusion.
func (r *Runtime) TryStartDuplicateDaemon(stateDir string) error {
	ctx, cancel := context.WithCancel(context.Background())
	d, err := daemon.Start(ctx, daemon.Options{StateDir: stateDir})
	if err != nil {
		cancel()
		return err
	}
	cancel()
	_ = d.Close()
	return nil
}

// PutRaw performs a raw binary PUT request and optionally decodes a JSON response body into out.
func (r *Runtime) PutRaw(t *testing.T, client *http.Client, path string, data []byte, bearer string, out any) *http.Response {
	t.Helper()
	if client == nil {
		client = r.Client
	}
	req, err := http.NewRequest(http.MethodPut, r.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("new PUT %s: %v", path, err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", path, err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read PUT %s: %v", path, err)
	}
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			t.Fatalf("decode JSON from PUT %s (status %d, body=%q): %v", path, resp.StatusCode, string(respBytes), err)
		}
	}
	return resp
}

// SweepIdleSandboxes invokes MachineService.SweepIdleSandboxes at the runtime's deterministic clock time.
func (r *Runtime) SweepIdleSandboxes(t *testing.T) {
	t.Helper()
	if err := r.machineSvc.SweepIdleSandboxes(context.Background()); err != nil {
		t.Fatalf("SweepIdleSandboxes: %v", err)
	}
}

// FakeSandboxStats returns (startCalls, stopCalls, deleteCalls) observed by the fake-cloud sandbox provider.
func (r *Runtime) FakeSandboxStats() (starts, stops, deletes int) {
	return r.fakeSandbox.Stats()
}

// LoseFakeSandbox is the fake-cloud provider no longer having a machine's sandbox.
func (r *Runtime) LoseFakeSandbox(machineID string) { r.fakeSandbox.Lose(machineID) }

// FailFakeSandbox is whether the fake-cloud provider's calls of op fail: "create", "start",
// "stop", "delete", "build" or "deleteTemplate".
func (r *Runtime) FailFakeSandbox(op string, fail bool) {
	var err error
	if fail {
		err = errors.New("the provider can't be reached")
	}
	r.fakeSandbox.Fail(op, err)
}

// RefuseFakeSandboxKey has the fake-cloud provider's calls of op refuse the account's key.
func (r *Runtime) RefuseFakeSandboxKey(op string) {
	r.fakeSandbox.Fail(op, machines.ErrSandboxCredential)
}

// HoldFakeSandbox has the fake-cloud provider's calls of op, "create" or "build", wait until
// release is called. It is released when the test ends.
func (r *Runtime) HoldFakeSandbox(t *testing.T, op string) (release func()) {
	release = r.fakeSandbox.Hold(op)
	t.Cleanup(release)
	return release
}

// FailFakeSandboxLists is whether asking the fake-cloud provider which sandboxes it has fails.
func (r *Runtime) FailFakeSandboxLists(fail bool) { r.fakeSandbox.FailLists(fail) }

// EnableAutoSandboxDaemons hooks the fake-cloud provider so newly created sandboxes automatically boot
// a real loopback acentric-machine daemon, stop releases it on Stop(), and Start() restarts it from
// its persisted Ed25519 identity directory (simulating real cloud sandbox sleep/wake!).
func (r *Runtime) EnableAutoSandboxDaemons(t *testing.T) {
	t.Helper()
	r.enableAutoSandboxDaemons(t, false)
}

// EnableAutoSandboxDaemonsConnectedAtCreate is EnableAutoSandboxDaemons, with each new sandbox's
// daemon enrolled and connected before the provider answers its create: what the daemon writes of
// its machine is written while the engine is still making it.
func (r *Runtime) EnableAutoSandboxDaemonsConnectedAtCreate(t *testing.T) {
	t.Helper()
	r.enableAutoSandboxDaemons(t, true)
}

func (r *Runtime) enableAutoSandboxDaemons(t *testing.T, atCreate bool) {
	t.Helper()
	bin := MachineBinaryPath(t)

	type sbEntry struct {
		stateDir string
		ld       *LoopbackDaemon
	}
	var mu sync.Mutex
	entries := make(map[string]*sbEntry)

	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range entries {
			if e.ld != nil {
				e.ld.Stop()
				e.ld = nil
			}
		}
	})

	startFrom := func(e *sbEntry, prov *daemon.Provision) *daemon.Daemon {
		ctx, cancel := context.WithCancel(context.Background())
		d, err := daemon.Start(ctx, daemon.Options{
			StateDir:   e.stateDir,
			BinaryPath: bin,
			Provision:  prov,
		})
		if err != nil {
			cancel()
			return nil
		}
		mu.Lock()
		e.ld = &LoopbackDaemon{StateDir: e.stateDir, d: d, cancel: cancel}
		mu.Unlock()
		return d
	}

	r.fakeSandbox.SetHooks(
		func(params machines.SandboxCreateParams) {
			provID := "psb_" + params.MachineID
			dir, err := os.MkdirTemp("", "acentric-sb-*")
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			e := &sbEntry{stateDir: dir}
			mu.Lock()
			entries[provID] = e
			mu.Unlock()
			prov := &daemon.Provision{
				ServerURL: params.Provision.ServerURL,
				MachineID: params.Provision.MachineID,
				Token:     params.Provision.Token,
			}
			if !atCreate {
				go startFrom(e, prov)
				return
			}
			if d := startFrom(e, prov); d != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_ = d.WaitConnected(ctx)
				cancel()
			}
		},
		func(provID string) {
			mu.Lock()
			e := entries[provID]
			mu.Unlock()
			if e == nil {
				return
			}
			go func() { _ = startFrom(e, nil) }()
		},
		func(provID string) {
			mu.Lock()
			e := entries[provID]
			var old *LoopbackDaemon
			if e != nil {
				old = e.ld
				e.ld = nil
			}
			mu.Unlock()
			if old != nil {
				old.Stop()
			}
		},
	)
}

// RegisterMachineBundle registers a fake bundle whose tool handler receives both host.Secret and host.File
// so conformance tests can verify ctx.machine.read/write proxying end-to-end.
func (r *Runtime) RegisterMachineBundle(
	code string,
	def protocol.AgentDefinition,
	onTool func(
		name string,
		args json.RawMessage,
		secretFn func(string) (string, bool, error),
		fileFn func(protocol.MachineFileRequest) (*protocol.MachineFilePart, error),
	) protocol.CallOutcome,
) {
	sum := sha256.Sum256([]byte(code))
	hash := hex.EncodeToString(sum[:])
	bundle := fakeexec.Bundle{
		Definition: def,
		Handle: func(ctx context.Context, op protocol.BundleOp, bctx protocol.BundleContext, host executors.BundleHost) (protocol.CallOutcome, error) {
			switch op.Op {
			case protocol.BundleOpConfigValidate:
				return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{}`)}, nil
			case protocol.BundleOpInstructionsMake:
				b, _ := json.Marshal("machine agent " + bctx.Agent.Name)
				return protocol.CallOutcome{OK: true, Value: b}, nil
			case protocol.BundleOpInputHandle:
				b, _ := json.Marshal("handled:" + op.Type + ":" + string(op.Payload))
				return protocol.CallOutcome{OK: true, Value: b}, nil
			case protocol.BundleOpToolExecute:
				if onTool != nil {
					return onTool(
						op.Name,
						op.Args,
						func(n string) (string, bool, error) { return host.Secret(ctx, n) },
						func(req protocol.MachineFileRequest) (*protocol.MachineFilePart, error) { return host.File(ctx, req) },
					), nil
				}
				return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}, nil
			default:
				return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}, nil
			}
		},
	}
	r.fakeExec.Register(hash, bundle)
	r.fakeExec.Register(code, bundle)
}

// The Boat template's start-up, as the engine puts it in a template.
var (
	BoatBootScript         = sandbox.BoatBootScript
	BoatSystemdUnit        = sandbox.BoatSystemdUnit
	BoatInstallCheckScript = sandbox.BoatInstallCheckScript
)

// SandboxTimes are how long the engine waits on sandboxes, and how often it looks at them.
type SandboxTimes struct {
	Wake, Margin, MinInterval, MaxInterval, Debounce, Retry, Stopping, TemplateOutput time.Duration
}

// DefaultSandboxTimes are the engine's own.
func DefaultSandboxTimes() SandboxTimes {
	d := machines.DefaultSandboxTimes
	return SandboxTimes{d.Wake, d.Margin, d.MinInterval, d.MaxInterval, d.Debounce, d.Retry, d.Stopping, d.TemplateOutput}
}

// SetSandboxTimes changes how long the engine waits on sandboxes.
func (r *Runtime) SetSandboxTimes(t SandboxTimes) {
	r.machineSvc.SetSandboxTimes(machines.SandboxTimes{
		Wake: t.Wake, Margin: t.Margin, MinInterval: t.MinInterval, MaxInterval: t.MaxInterval,
		Debounce: t.Debounce, Retry: t.Retry, Stopping: t.Stopping, TemplateOutput: t.TemplateOutput,
	})
}

// SetMachineSilence changes how long the engine keeps a connection its daemon says nothing on.
func (r *Runtime) SetMachineSilence(d time.Duration) {
	r.machineHub.SetSilenceTimeout(d)
}

// RecoverSandboxes runs what the server runs as it starts.
func (r *Runtime) RecoverSandboxes(t *testing.T) {
	t.Helper()
	if err := r.machineSvc.RecoverSandboxes(context.Background()); err != nil {
		t.Fatalf("RecoverSandboxes: %v", err)
	}
}

// WaitSandboxTemplate waits for a template's build to end, and is the template as it ended.
func (r *Runtime) WaitSandboxTemplate(t *testing.T, account, template string) protocol.SandboxTemplate {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var tpl protocol.SandboxTemplate
		resp := r.DoJSON(t, r.Client, http.MethodGet, "/v1/sandbox-accounts/"+account+"/templates/"+template, nil, "", &tpl)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET template %s/%s: %d", account, template, resp.StatusCode)
		}
		if tpl.Status != "building" {
			return tpl
		}
		if time.Now().After(deadline) {
			t.Fatalf("template %s/%s was still building after 30s: %+v", account, template, tpl)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// MachineConnectedSince is when the machine's current connection was made; false when it has none.
func (r *Runtime) MachineConnectedSince(id string) (time.Time, bool) {
	return r.machineHub.OnlineSince(id)
}

// StopSandboxBuilds stops the template builds under way, and waits for them to end, as the
// server does as it stops.
func (r *Runtime) StopSandboxBuilds() {
	r.machineSvc.Close()
}

// DropMachineConnection closes a machine's connection from the engine's side, as a network that
// drops it would: the daemon connects again on its own.
func (r *Runtime) DropMachineConnection(id string) {
	r.machineHub.Disconnect(id)
}

var (
	versionedBinMu sync.Mutex
	versionedBins  = map[string]string{}
)

// MachineBinaryOfVersion builds cmd/acentric-machine once per test run as version, for a daemon
// that runs as its own process and reports it.
func MachineBinaryOfVersion(t *testing.T, version string) string {
	t.Helper()
	versionedBinMu.Lock()
	defer versionedBinMu.Unlock()
	if path, ok := versionedBins[version]; ok {
		return path
	}
	dir, err := os.MkdirTemp("", "acentric-machine-v-*")
	if err != nil {
		t.Fatalf("make a folder for the machine program: %v", err)
	}
	out := filepath.Join(dir, "acentric-machine")
	cmd := exec.Command("go", "build", "-o", out,
		"-ldflags", "-X github.com/acentricai/acentric-runtime/internal/protocol.Version="+version,
		"github.com/acentricai/acentric-runtime/cmd/acentric-machine")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build acentric-machine %s: %v: %s", version, err, b)
	}
	versionedBins[version] = out
	return out
}
