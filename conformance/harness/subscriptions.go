package harness

import (
	"context"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/chatgpt"
	"github.com/acentricai/acentric-runtime/internal/providers/claude"
)

// ValidateSubscriptionConfig exposes the rule that plans run only on SQLite to black-box conformance tests.
func ValidateSubscriptionConfig(storageBackend string, enableChatGPT, enableClaude bool) error {
	var enabled []protocol.Provider
	if enableChatGPT {
		enabled = append(enabled, chatgpt.Description())
	}
	if enableClaude {
		enabled = append(enabled, claude.Description())
	}
	return providers.ValidateProviderStorage(kit.StorageBackend(storageBackend), enabled)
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
