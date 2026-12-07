package harness

import (
	"context"
	"errors"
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

// StartOutdatedLoopbackDaemon starts a real loopback daemon reporting an older version (e.g. "0.0.1-old").
func (r *Runtime) StartOutdatedLoopbackDaemon(t *testing.T, machineID, token, version string) *LoopbackDaemon {
	t.Helper()
	bin := MachineBinaryPath(t)
	ctx, cancel := context.WithCancel(context.Background())
	d, err := daemon.Start(ctx, daemon.Options{
		StateDir:   t.TempDir(),
		BinaryPath: bin,
		Version:    version,
		Provision: &daemon.Provision{
			ServerURL: r.BaseURL,
			MachineID: machineID,
			Token:     token,
		},
	})
	if err != nil {
		cancel()
		t.Fatalf("start outdated daemon: %v", err)
	}
	ld := &LoopbackDaemon{StateDir: "", d: d, cancel: cancel}
	t.Cleanup(ld.Stop)
	waitCtx, wCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wCancel()
	if err := d.WaitConnected(waitCtx); err != nil {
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
