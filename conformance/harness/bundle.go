package harness

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	fakeexec "github.com/acentricai/acentric-runtime/internal/executor/fake"
	"github.com/acentricai/acentric-runtime/internal/executor/workerd"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// BundleHostFuncs provides simple function callbacks for a test BundleHost.
type BundleHostFuncs struct {
	Secrets map[string]string
	mu      sync.Mutex
	Files   map[string][]byte
}

func (h *BundleHostFuncs) Secret(_ context.Context, name string) (string, bool, error) {
	if h == nil || h.Secrets == nil {
		return "", false, nil
	}
	v, ok := h.Secrets[name]
	return v, ok, nil
}

func (h *BundleHostFuncs) File(_ context.Context, req protocol.MachineFileRequest) (*protocol.MachineFilePart, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.Files == nil {
		h.Files = make(map[string][]byte)
	}
	switch req.Op {
	case "read":
		data, ok := h.Files[req.Path]
		if !ok {
			return nil, errors.New("file not found: " + req.Path)
		}
		if req.From >= int64(len(data)) {
			return &protocol.MachineFilePart{Size: int64(len(data)), Data: ""}, nil
		}
		end := min(req.From+int64(protocol.BundleFilePartBytes), int64(len(data)))
		return &protocol.MachineFilePart{
			Size: int64(len(data)),
			Data: base64.StdEncoding.EncodeToString(data[req.From:end]),
		}, nil
	case "write":
		chunk, err := base64.StdEncoding.DecodeString(req.Data)
		if err != nil {
			return nil, err
		}
		if req.From == 0 {
			h.Files[req.Path] = append([]byte(nil), chunk...)
		} else {
			buf := h.Files[req.Path]
			needed := int(req.From) + len(chunk)
			if len(buf) < needed {
				grown := make([]byte, needed)
				copy(grown, buf)
				buf = grown
			}
			copy(buf[req.From:], chunk)
			h.Files[req.Path] = buf
		}
		return nil, nil
	default:
		return nil, errors.New("unknown file op: " + req.Op)
	}
}

// GuardedSecretCheck verifies engine-side core.GuardedHost secret enforcement.
func GuardedSecretCheck(allowed []string, secrets map[string]string, name string) (string, bool, error) {
	host := core.NewGuardedHost(&BundleHostFuncs{Secrets: secrets}, allowed, false)
	return host.Secret(context.Background(), name)
}

// GuardedFileCheck verifies engine-side core.GuardedHost machine file bounds.
func GuardedFileCheck(hasMachine bool, req protocol.MachineFileRequest) error {
	host := core.NewGuardedHost(&BundleHostFuncs{Files: map[string][]byte{"a.txt": []byte("ok")}}, nil, hasMachine)
	_, err := host.File(context.Background(), req)
	return err
}

// WorkerdHandle wraps a real supervised workerd Executor for black-box conformance tests.
type WorkerdHandle struct {
	exec *workerd.Executor
}

// StartWorkerd launches a real workerd Executor if a workerd binary is available.
// Returns nil if workerd is not installed (unless ACENTRIC_REQUIRE_WORKERD=1, in which case it fails).
func StartWorkerd(t *testing.T) *WorkerdHandle {
	t.Helper()
	bin := findWorkerdBinary()
	if bin == "" {
		if os.Getenv("ACENTRIC_REQUIRE_WORKERD") == "1" {
			t.Fatalf("workerd binary not found (set ACENTRIC_WORKERD_BIN or install workerd)")
		}
		return nil
	}
	ex, err := workerd.New(workerd.Options{
		Binary:  bin,
		Network: workerd.NetworkPolicy{AllowAny: true},
	})
	if err != nil {
		t.Fatalf("init workerd executor: %v", err)
	}
	t.Cleanup(func() { _ = ex.Close() })
	return &WorkerdHandle{exec: ex}
}

func (w *WorkerdHandle) Inspect(ctx context.Context, key, code string) (protocol.AgentDefinition, error) {
	return w.exec.Inspect(ctx, key, code)
}

func (w *WorkerdHandle) Call(ctx context.Context, key, code string, allowedSecrets []string, op protocol.BundleOp, bctx protocol.BundleContext, host *BundleHostFuncs) (protocol.CallOutcome, error) {
	return w.exec.Call(ctx, core.BundleCallParams{
		Key:            key,
		Code:           code,
		AllowedSecrets: allowedSecrets,
		Op:             op,
		Context:        bctx,
		Host:           host,
	})
}

func (w *WorkerdHandle) Ping(ctx context.Context) (loaded, loading, queued int, err error) {
	tel, err := w.exec.Ping(ctx)
	return tel.Loaded, tel.Loading, tel.Queued, err
}

func (w *WorkerdHandle) KillProcess() error {
	pid := w.exec.PID()
	if pid <= 0 {
		return errors.New("no running workerd process")
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Kill(); err != nil {
		return err
	}
	// Allow OS exit notification to propagate cleanly.
	time.Sleep(100 * time.Millisecond)
	return nil
}

// NewFakeExecutorBundleCall exercises the fake Executor + GuardedHost path cleanly.
func FakeExecutorInspect(t *testing.T, key string, def protocol.AgentDefinition) protocol.AgentDefinition {
	t.Helper()
	fe := fakeexec.New()
	fe.Register(key, fakeexec.Bundle{Definition: def})
	got, err := fe.Inspect(context.Background(), key, "")
	if err != nil {
		t.Fatalf("fake Inspect: %v", err)
	}
	return got
}

// RepoRoot locates the repository root directory from conformance/.
func RepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate go.mod from %s", dir)
		}
		dir = parent
	}
}

func findWorkerdBinary() string {
	if env := os.Getenv("ACENTRIC_WORKERD_BIN"); env != "" {
		if _, err := os.Stat(env); err == nil {
			return env
		}
	}
	if p, err := exec.LookPath("workerd"); err == nil {
		return p
	}
	// Check sibling legacy workspace native workerd binary during local development.
	home, _ := os.UserHomeDir()
	candidates, _ := filepath.Glob(filepath.Join(home, "Desktop", "acentric", "acentric", "node_modules", ".pnpm", "@cloudflare+workerd-*", "node_modules", "@cloudflare", "workerd-*", "bin", "workerd"))
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

// WorkerdBinary is a workerd program found on this machine, or "" when there is none.
func WorkerdBinary() string { return findWorkerdBinary() }
