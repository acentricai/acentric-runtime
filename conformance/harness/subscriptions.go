package harness

import (
	"context"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/provider"
	"github.com/acentricai/acentric-runtime/internal/provider/chatgpt"
	"github.com/acentricai/acentric-runtime/internal/provider/claude"
)

// ValidateSubscriptionConfig exposes the single-node SQLite subscription gate to black-box conformance tests.
func ValidateSubscriptionConfig(storageBackend string, enableChatGPT, enableClaude bool) error {
	var enabled []provider.Provider
	if enableChatGPT {
		enabled = append(enabled, chatgpt.Description())
	}
	if enableClaude {
		enabled = append(enabled, claude.Description())
	}
	return core.ValidateProviderStorage(core.StorageBackend(storageBackend), enabled)
}

// EnsureClaudeSDK exposes the lazy Claude SDK installer for conformance verification.
func EnsureClaudeSDK(ctx context.Context, opts ClaudeOptions) (sdkDir, binaryPath, version string, ranInstall bool, err error) {
	inst, err := claude.EnsureSDK(ctx, claude.BootstrapOptions{
		DataDir:        opts.DataDir,
		SDKDirOverride: opts.SDKDirOverride,
		BinaryOverride: opts.BinaryOverride,
		NPMBinary:      opts.NPMBinary,
	})
	if err != nil {
		return "", "", "", false, err
	}
	return inst.SDKDir, inst.BinaryPath, inst.Version, inst.Installed, nil
}

// ClaudeSDKVersion returns the pinned @anthropic-ai/claude-agent-sdk version.
func ClaudeSDKVersion() string {
	return claude.SDKVersion
}

// ClaudeShippedLock is the lockfile the server installs the Claude Agent SDK from.
func ClaudeShippedLock() []byte {
	return claude.ShippedLock()
}
