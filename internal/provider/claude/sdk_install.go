// Package claude implements the Claude Plan provider backed by a lazily installed
// @anthropic-ai/claude-agent-sdk and isolated per-account Claude Code homes ([PROV-018]).
package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// SDKPackage is the npm package installed on demand when ACENTRIC_CLAUDE=on.
	SDKPackage = "@anthropic-ai/claude-agent-sdk"
	// SDKVersion is the pinned version installed into <dataDir>/claude/sdk.
	SDKVersion = "0.3.332"
)

// BootstrapOptions configures lazy installation and location of the Claude Agent SDK.
type BootstrapOptions struct {
	DataDir              string
	SDKDirOverride       string // ACENTRIC_CLAUDE_SDK: pre-installed directory; skips npm install
	BinaryOverride       string // Optional explicit path to claude CLI binary
	NodeBinary           string // Defaults to "node"
	NPMBinary            string // Defaults to "npm"
	BridgeScriptOverride string // Optional override for Node NDJSON bridge script
	Now                  func() time.Time
}

// SDKInstallation records the verified local SDK directory and claude CLI binary.
type SDKInstallation struct {
	HomeDir    string
	SDKDir     string
	BinaryPath string
	Version    string
	Installed  bool // true if npm ran during this EnsureSDK call
}

// EnsureSDK verifies or lazily installs @anthropic-ai/claude-agent-sdk into <dataDir>/claude/sdk.
// It is ONLY invoked when ACENTRIC_CLAUDE=on / --enable-claude is explicitly enabled.
func EnsureSDK(ctx context.Context, opts BootstrapOptions) (SDKInstallation, error) {
	homeDir := filepath.Join(opts.DataDir, "claude")
	if err := os.MkdirAll(filepath.Join(homeDir, "accounts"), 0o700); err != nil {
		return SDKInstallation{}, fmt.Errorf("create claude accounts dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(homeDir, "work"), 0o700); err != nil {
		return SDKInstallation{}, fmt.Errorf("create claude work dir: %w", err)
	}

	// Explicit pre-installed SDK directory (ACENTRIC_CLAUDE_SDK): never runs npm.
	if strings.TrimSpace(opts.SDKDirOverride) != "" {
		sdkDir := opts.SDKDirOverride
		ver := installedSDKVersion(sdkDir)
		if ver == "" {
			return SDKInstallation{}, fmt.Errorf("ACENTRIC_CLAUDE_SDK (%s) does not contain %s", sdkDir, SDKPackage)
		}
		bin := opts.BinaryOverride
		if bin == "" {
			var err error
			bin, err = resolveClaudeBinary(sdkDir)
			if err != nil {
				return SDKInstallation{}, err
			}
		}
		return SDKInstallation{
			HomeDir:    homeDir,
			SDKDir:     sdkDir,
			BinaryPath: bin,
			Version:    ver,
			Installed:  false,
		}, nil
	}

	sdkDir := filepath.Join(homeDir, "sdk")
	ranInstall := false
	if installedSDKVersion(sdkDir) != SDKVersion {
		if err := installSDK(ctx, sdkDir, opts.NPMBinary); err != nil {
			return SDKInstallation{}, err
		}
		ranInstall = true
	}

	bin := opts.BinaryOverride
	if bin == "" {
		var err error
		bin, err = resolveClaudeBinary(sdkDir)
		if err != nil {
			return SDKInstallation{}, err
		}
	}
	return SDKInstallation{
		HomeDir:    homeDir,
		SDKDir:     sdkDir,
		BinaryPath: bin,
		Version:    SDKVersion,
		Installed:  ranInstall,
	}, nil
}

func installedSDKVersion(sdkDir string) string {
	pkgPath := filepath.Join(sdkDir, "node_modules", "@anthropic-ai", "claude-agent-sdk", "package.json")
	raw, err := os.ReadFile(pkgPath)
	if err != nil {
		return ""
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return ""
	}
	return manifest.Version
}

func installSDK(ctx context.Context, sdkDir, npmBin string) error {
	if err := os.MkdirAll(sdkDir, 0o700); err != nil {
		return fmt.Errorf("create claude sdk dir: %w", err)
	}
	pkgJSON := fmt.Sprintf("{\n  \"name\": \"acentric-claude-sdk\",\n  \"private\": true,\n  \"dependencies\": {\n    %q: %q\n  }\n}\n", SDKPackage, SDKVersion)
	if err := os.WriteFile(filepath.Join(sdkDir, "package.json"), []byte(pkgJSON), 0o600); err != nil {
		return fmt.Errorf("write claude sdk package.json: %w", err)
	}

	if npmBin == "" {
		npmBin = "npm"
	}
	args := []string{"install", "--omit=dev", "--no-audit", "--no-fund", "--ignore-scripts", "--no-save"}
	if _, err := os.Stat(filepath.Join(sdkDir, "package-lock.json")); err == nil {
		args = []string{"ci", "--omit=dev", "--no-audit", "--no-fund", "--ignore-scripts"}
	}

	installCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(installCtx, npmBin, args...)
	cmd.Dir = sdkDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := strings.TrimSpace(string(out))
		if len(tail) > 1500 {
			tail = tail[len(tail)-1500:]
		}
		return fmt.Errorf("install %s@%s via %s: %w (%s)", SDKPackage, SDKVersion, npmBin, err, tail)
	}
	if got := installedSDKVersion(sdkDir); got != SDKVersion {
		return fmt.Errorf("expected %s@%s after npm install, found %q", SDKPackage, SDKVersion, got)
	}
	return nil
}

func resolveClaudeBinary(sdkDir string) (string, error) {
	goos := runtime.GOOS
	goarch := runtime.GOARCH
	nodeArch := goarch
	if goarch == "amd64" {
		nodeArch = "x64"
	}
	binName := "claude"
	if goos == "windows" {
		binName = "claude.exe"
	}
	candidates := []string{
		filepath.Join(sdkDir, "node_modules", "@anthropic-ai", fmt.Sprintf("claude-agent-sdk-%s-%s", goos, nodeArch), binName),
	}
	if goos == "linux" {
		candidates = append(candidates,
			filepath.Join(sdkDir, "node_modules", "@anthropic-ai", fmt.Sprintf("claude-agent-sdk-linux-%s-musl", nodeArch), binName),
		)
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("claude binary not found in %s for %s-%s", sdkDir, goos, nodeArch)
}
