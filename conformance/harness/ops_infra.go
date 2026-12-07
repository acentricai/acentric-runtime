package harness

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/ops"
)

// NewMultiKeySealer exposes core.NewMultiKeySealer to black-box conformance tests.
func NewMultiKeySealer(currentKey []byte, oldKeys ...[]byte) (Sealer, error) {
	return core.NewMultiKeySealer(currentKey, oldKeys...)
}

// TickScheduledBackups triggers one backup-cron evaluation at the runtime's deterministic clock.
func (r *Runtime) TickScheduledBackups(t *testing.T) bool {
	t.Helper()
	ran, err := r.opsSvc.TickScheduledBackups(context.Background())
	if err != nil {
		t.Fatalf("TickScheduledBackups: %v", err)
	}
	return ran
}

// RetentionPolicy mirrors core.RetentionPolicy for conformance tests.
type RetentionPolicy struct {
	ArchivedActorTTL time.Duration
	AuditTTL         time.Duration
	UsageTTL         time.Duration
}

// RetentionResult mirrors core.RetentionResult for conformance tests.
type RetentionResult struct {
	ExpiredSessions int
	ArchivedActors  int
	AuditEvents     int
	UsageCalls      int
}

// SweepRetention triggers one retention sweep at the runtime's deterministic clock.
func (r *Runtime) SweepRetention(t *testing.T, policy RetentionPolicy) RetentionResult {
	t.Helper()
	res, err := r.opsSvc.SweepRetention(context.Background(), core.RetentionPolicy{
		ArchivedActorTTL: policy.ArchivedActorTTL,
		AuditTTL:         policy.AuditTTL,
		UsageTTL:         policy.UsageTTL,
	})
	if err != nil {
		t.Fatalf("SweepRetention: %v", err)
	}
	return RetentionResult{
		ExpiredSessions: res.ExpiredSessions,
		ArchivedActors:  res.ArchivedActors,
		AuditEvents:     res.AuditEvents,
		UsageCalls:      res.UsageCalls,
	}
}

// RestoreArchive exposes ops.RestoreArchive for backup restoration conformance tests.
func RestoreArchive(archivePath, targetDataDir, expectedSHA256 string, force bool) (ops.RestoreResult, error) {
	return ops.RestoreArchive(archivePath, targetDataDir, ops.RestoreOptions{
		ExpectedSHA256: expectedSHA256,
		Force:          force,
	})
}

// ResealStore re-encrypts all sealed rows in this runtime's SQLite store from oldSealer to newSealer.
func (r *Runtime) ResealStore(oldSealer, newSealer Sealer) (int, error) {
	return r.store.ResealAll(context.Background(), oldSealer, newSealer)
}

var (
	buildServerOnce sync.Once
	serverBinPath   string
	serverBinErr    error
)

// ServerBinaryPath compiles cmd/acentric-server once per test run for CLI subcommand verification.
func ServerBinaryPath(t *testing.T) string {
	t.Helper()
	buildServerOnce.Do(func() {
		dir, err := os.MkdirTemp("", "acentric-server-bin-*")
		if err != nil {
			serverBinErr = err
			return
		}
		out := filepath.Join(dir, "acentric-server")
		cmd := exec.Command("go", "build", "-o", out, "../cmd/acentric-server")
		if b, err := cmd.CombinedOutput(); err != nil {
			serverBinErr = execError(string(b), err)
			return
		}
		serverBinPath = out
	})
	if serverBinErr != nil {
		t.Fatalf("build acentric-server binary: %v", serverBinErr)
	}
	return serverBinPath
}
