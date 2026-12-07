// Package claude implements Claude on Claude plans ([PROV-018]): the calls of an account's
// actors are made by the Claude Agent SDK, with Claude Code signed in to the account's plan in a
// folder of the account's own.
//
// The SDK and its Claude Code are not part of the server. A server started with Claude installs
// the SDK from npm into <data>/claude/sdk the first time, and from then on runs it from there.
// What is installed is exactly what this version was built and tested with: sdk/ holds the SDK's
// version and a lockfile with every package's version and hash, Claude Code's own among them,
// and npm installs from that and checks each. A version of the server with another is what
// installs another; Claude Code does not update itself.
package claude

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// SDKPackage is the npm package installed on demand when ACENTRIC_CLAUDE=on.
const SDKPackage = "@anthropic-ai/claude-agent-sdk"

var (
	//go:embed sdk/package.json
	shippedManifest []byte
	//go:embed sdk/package-lock.json
	shippedLock []byte
)

// SDKVersion is the version of the Claude Agent SDK this server is built and tested with.
var SDKVersion = func() string {
	var manifest struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(shippedManifest, &manifest); err != nil || manifest.Dependencies[SDKPackage] == "" {
		panic("claude: sdk/package.json names no " + SDKPackage)
	}
	return manifest.Dependencies[SDKPackage]
}()

// installWait is how long installing the SDK may take: it is a few hundred megabytes.
const installWait = 10 * time.Minute

// BootstrapOptions configures where the Claude Agent SDK is, and how the provider runs.
type BootstrapOptions struct {
	DataDir        string
	SDKDirOverride string // ACENTRIC_CLAUDE_SDK: an SDK installed already; npm is not run
	BinaryOverride string // the `claude` program, in place of the one the SDK has
	NodeBinary     string // defaults to "node"
	NPMBinary      string // defaults to "npm"
	// IdleAfter is how long a conversation's session with nothing to do is kept before its
	// process is stopped (ACENTRIC_CLAUDE_IDLE). Zero is two minutes.
	IdleAfter time.Duration
	// MaxSessions is how many sessions' processes are kept at once (ACENTRIC_CLAUDE_SESSIONS).
	// Zero is one for each 600 MB of the host's memory, and two at least.
	MaxSessions int
	// Report is where what Claude Code said of a session that failed is written.
	Report func(line string)
	Now    func() time.Time
}

// SDKInstallation is a verified SDK folder and the `claude` program in it.
type SDKInstallation struct {
	HomeDir    string
	SDKDir     string
	BinaryPath string
	Version    string
	Installed  bool // npm ran during this EnsureSDK call
}

// EnsureSDK finds the Claude Agent SDK, installing it into <dataDir>/claude/sdk when that folder
// does not have what this server installs. It is only run for a server started with Claude.
func EnsureSDK(ctx context.Context, opts BootstrapOptions) (SDKInstallation, error) {
	homeDir := filepath.Join(opts.DataDir, "claude")
	for _, dir := range []string{"accounts", "work"} {
		if err := os.MkdirAll(filepath.Join(homeDir, dir), 0o700); err != nil {
			return SDKInstallation{}, fmt.Errorf("create claude %s folder: %w", dir, err)
		}
	}
	sdkDir := filepath.Join(homeDir, "sdk")
	ran := false
	if dir := strings.TrimSpace(opts.SDKDirOverride); dir != "" {
		sdkDir = dir
		if installedSDKVersion(sdkDir) == "" {
			return SDKInstallation{}, fmt.Errorf("ACENTRIC_CLAUDE_SDK has no %s installed in it: %s", SDKPackage, sdkDir)
		}
	} else if !installedHere(sdkDir) {
		if err := installSDK(ctx, sdkDir, opts.NPMBinary); err != nil {
			return SDKInstallation{}, err
		}
		ran = true
	}
	bin := opts.BinaryOverride
	if bin == "" {
		var err error
		if bin, err = resolveClaudeBinary(sdkDir); err != nil {
			return SDKInstallation{}, err
		}
	}
	return SDKInstallation{
		HomeDir:    homeDir,
		SDKDir:     sdkDir,
		BinaryPath: bin,
		Version:    installedSDKVersion(sdkDir),
		Installed:  ran,
	}, nil
}

// installedHere says whether a folder has what this server installs: its lockfile, and the
// SDK at its version.
func installedHere(dir string) bool {
	lock, err := os.ReadFile(filepath.Join(dir, "package-lock.json"))
	return err == nil && bytes.Equal(lock, shippedLock) && installedSDKVersion(dir) == SDKVersion
}

// installedSDKVersion is the version of the SDK installed in a folder, or "" when none is.
func installedSDKVersion(sdkDir string) string {
	raw, err := os.ReadFile(filepath.Join(sdkDir, "node_modules", "@anthropic-ai", "claude-agent-sdk", "package.json"))
	if err != nil {
		return ""
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &manifest) != nil {
		return ""
	}
	return manifest.Version
}

// installSDK installs the SDK, as the shipped lockfile has it, into a folder of its own: each
// package at its version there, checked against its hash, what was installed before taken away
// first, and no script of any package run.
func installSDK(ctx context.Context, sdkDir, npmBin string) error {
	if err := os.MkdirAll(sdkDir, 0o700); err != nil {
		return fmt.Errorf("create claude sdk folder: %w", err)
	}
	for name, data := range map[string][]byte{"package.json": shippedManifest, "package-lock.json": shippedLock} {
		if err := os.WriteFile(filepath.Join(sdkDir, name), data, 0o600); err != nil {
			return fmt.Errorf("write claude sdk %s: %w", name, err)
		}
	}
	if npmBin == "" {
		npmBin = "npm"
	}
	installCtx, cancel := context.WithTimeout(ctx, installWait)
	defer cancel()
	cmd := exec.CommandContext(installCtx, npmBin, "ci", "--omit=dev", "--no-audit", "--no-fund", "--ignore-scripts")
	cmd.Dir = sdkDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("npm could not install %s %s: %w (%s)", SDKPackage, SDKVersion, err, lastChars(string(out), 2000))
	}
	if got := installedSDKVersion(sdkDir); got != SDKVersion {
		return fmt.Errorf("npm installed no %s %s, found %q: %s", SDKPackage, SDKVersion, got, lastChars(string(out), 500))
	}
	return nil
}

func lastChars(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// resolveClaudeBinary finds Claude Code as the SDK does: the package of this system's, the musl
// build first on a Linux without glibc.
func resolveClaudeBinary(sdkDir string) (string, error) {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	name := "claude"
	if runtime.GOOS == "windows" {
		name = "claude.exe"
	}
	pkg := func(suffix string) string {
		return filepath.Join(sdkDir, "node_modules", "@anthropic-ai", "claude-agent-sdk-"+suffix, name)
	}
	var candidates []string
	switch {
	case runtime.GOOS == "linux" && isMusl():
		candidates = []string{pkg("linux-" + arch + "-musl"), pkg("linux-" + arch)}
	case runtime.GOOS == "linux":
		candidates = []string{pkg("linux-" + arch), pkg("linux-" + arch + "-musl")}
	default:
		candidates = []string{pkg(runtime.GOOS + "-" + arch)}
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("Claude Code is not installed in %s for %s-%s", sdkDir, runtime.GOOS, arch)
}

// isMusl says whether this Linux's C library is musl: its dynamic loader is.
func isMusl() bool {
	matches, _ := filepath.Glob("/lib/ld-musl-*.so.1")
	if len(matches) > 0 {
		return true
	}
	glibc, _ := filepath.Glob("/lib*/ld-linux*.so*")
	if len(glibc) > 0 {
		return false
	}
	// musl's ldd says so, and exits 1, when asked its version.
	out, _ := exec.Command("ldd", "--version").CombinedOutput()
	return strings.Contains(strings.ToLower(string(out)), "musl")
}

// ShippedLock is the lockfile the SDK is installed from.
func ShippedLock() []byte { return append([]byte(nil), shippedLock...) }
