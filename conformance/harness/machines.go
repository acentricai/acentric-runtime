package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	fakeexec "github.com/acentricai/acentric-runtime/internal/executor/fake"
	"github.com/acentricai/acentric-runtime/internal/machine/daemon"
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
		cmd := exec.Command("go", "build", "-o", out, "../cmd/acentric-machine")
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
	d        *daemon.Daemon
	cancel   context.CancelFunc
}

// Stop disconnects and shuts down the loopback daemon cleanly (releasing flock).
func (ld *LoopbackDaemon) Stop() {
	if ld == nil {
		return
	}
	if ld.cancel != nil {
		ld.cancel()
	}
	if ld.d != nil {
		_ = ld.d.Close()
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
	bin := MachineBinaryPath(t)
	ctx, cancel := context.WithCancel(context.Background())
	d, err := daemon.Start(ctx, daemon.Options{
		StateDir:   stateDir,
		BinaryPath: bin,
		Provision:  prov,
	})
	if err != nil {
		cancel()
		t.Fatalf("start loopback daemon: %v", err)
	}
	ld := &LoopbackDaemon{StateDir: stateDir, d: d, cancel: cancel}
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

// EnableAutoSandboxDaemons hooks the fake-cloud provider so newly created sandboxes automatically boot
// a real loopback acentric-machine daemon, stop releases it on Stop(), and Start() restarts it from
// its persisted Ed25519 identity directory (simulating real cloud sandbox sleep/wake!).
func (r *Runtime) EnableAutoSandboxDaemons(t *testing.T) {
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

	startFrom := func(e *sbEntry, prov *daemon.Provision) {
		ctx, cancel := context.WithCancel(context.Background())
		d, err := daemon.Start(ctx, daemon.Options{
			StateDir:   e.stateDir,
			BinaryPath: bin,
			Provision:  prov,
		})
		if err != nil {
			cancel()
			return
		}
		mu.Lock()
		e.ld = &LoopbackDaemon{StateDir: e.stateDir, d: d, cancel: cancel}
		mu.Unlock()
	}

	r.fakeSandbox.SetHooks(
		func(params core.SandboxCreateParams) {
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
			go startFrom(e, prov)
		},
		func(provID string) {
			mu.Lock()
			e := entries[provID]
			mu.Unlock()
			if e == nil {
				return
			}
			go startFrom(e, nil)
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
		Handle: func(ctx context.Context, op protocol.BundleOp, bctx protocol.BundleContext, host core.BundleHost) (protocol.CallOutcome, error) {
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
