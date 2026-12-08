package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/machine/daemon"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// BundleMachineBinary registers a binary payload for os/arch on the server's /downloads/machine endpoint.
func (r *Runtime) BundleMachineBinary(osName, arch string, data []byte) string {
	return r.binaryProv.Put(osName, arch, data)
}

// HostPlatform returns the local test runner's (GOOS, GOARCH).
func HostPlatform() (string, string) {
	return runtime.GOOS, runtime.GOARCH
}

// StartOutdatedLoopbackDaemon starts a real loopback daemon reporting an older version (e.g.
// "0.0.1-old"). Its program is a copy of the built one, which an upgrade replaces; once replaced,
// the daemon starts again on its folder, in place of becoming the new program, as the version
// the engine hands out.
func (r *Runtime) StartOutdatedLoopbackDaemon(t *testing.T, machineID, token, version string) *LoopbackDaemon {
	t.Helper()
	bin := MachineBinaryPath(t)
	program := filepath.Join(t.TempDir(), "acentric-machine")
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("read the machine program: %v", err)
	}
	if err := os.WriteFile(program, data, 0o755); err != nil {
		t.Fatalf("copy the machine program: %v", err)
	}
	ld := &LoopbackDaemon{StateDir: t.TempDir(), Program: program}
	var start func(version string, prov *daemon.Provision)
	start = func(version string, prov *daemon.Provision) {
		ctx, cancel := context.WithCancel(context.Background())
		d, err := daemon.Start(ctx, daemon.Options{
			StateDir:   ld.StateDir,
			BinaryPath: bin,
			Program:    program,
			Version:    version,
			Provision:  prov,
			OnReplaced: func() {
				go func() {
					ld.Stop()
					start(protocol.Version, nil)
				}()
			},
		})
		if err != nil {
			cancel()
			t.Errorf("start outdated daemon: %v", err)
			return
		}
		ld.set(d, cancel)
	}
	start(version, &daemon.Provision{ServerURL: r.BaseURL, MachineID: machineID, Token: token})
	t.Cleanup(ld.Stop)
	waitCtx, wCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wCancel()
	if err := ld.current().WaitConnected(waitCtx); err != nil {
		t.Fatalf("outdated daemon WaitConnected: %v", err)
	}
	return ld
}

// SetReleases updates the runtime's deterministic release feed for /v1/updates?refresh=true tests.
func (r *Runtime) SetReleases(releases []protocol.ReleaseInfo) {
	r.releaseFeed.SetReleases(releases)
}

// ReleaseFeedFetchCount returns how many times the release feed has been fetched.
func (r *Runtime) ReleaseFeedFetchCount() int {
	return r.releaseFeed.FetchCount()
}

// EnableFakeS3Backups installs deterministic S3 verify/upload hooks to verify S3 secret sealing & verification.
func (r *Runtime) EnableFakeS3Backups(expectedSecret string) {
	r.backupExec.SetS3Hooks(
		func(_ context.Context, dest core.BackupDestConfig) error {
			if dest.S3SecretKey.Expose() != expectedSecret {
				return errors.New("invalid s3 credentials")
			}
			return nil
		},
		func(_ context.Context, dest core.BackupDestConfig, key string, _ []byte, _ string) (string, error) {
			return "s3://" + dest.S3Bucket + "/" + key, nil
		},
	)
}
