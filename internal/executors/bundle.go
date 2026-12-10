// Package executors defines Acentric's sandbox execution contracts for both
// deployed agent bundles (Executor, backed by workerd) and deterministic code-mode
// scripts (CodeRunner, backed by QuickJS).
//
// Architectural Law (enforced by tools/lint):
// internal/executors is an independent module. Its root package imports ONLY
// Go stdlib (no database/sql, net/http, os/exec), internal/protocol, and internal/kit.
package executors

import (
	"context"
	"fmt"
	"slices"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// BundleHost handles authorized callbacks from a running agent isolate back to the engine.
type BundleHost interface {
	// Secret resolves `actor secret ?? agent secret`, returning ("", false, nil) when unset.
	Secret(ctx context.Context, name string) (value string, ok bool, err error)
	// File proxies a chunked machine file read or write (max 8 MiB per call).
	File(ctx context.Context, req protocol.MachineFileRequest) (*protocol.MachineFilePart, error)
}

// GuardedHost wraps a BundleHost to enforce closed secret declarations and machine bounds
// on the engine side as defense in depth (independent of SDK-side checks).
type GuardedHost struct {
	inner          BundleHost
	allowedSecrets []string
	hasMachine     bool
}

// NewGuardedHost constructs a defense-in-depth BundleHost wrapper.
func NewGuardedHost(inner BundleHost, allowedSecrets []string, hasMachine bool) *GuardedHost {
	return &GuardedHost{
		inner:          inner,
		allowedSecrets: slices.Clone(allowedSecrets),
		hasMachine:     hasMachine,
	}
}

func (g *GuardedHost) Secret(ctx context.Context, name string) (string, bool, error) {
	if !slices.Contains(g.allowedSecrets, name) {
		return "", false, fmt.Errorf("%w: secret %q is not declared by this deployment", kit.ErrForbidden, name)
	}
	if g.inner == nil {
		return "", false, nil
	}
	return g.inner.Secret(ctx, name)
}

func (g *GuardedHost) File(ctx context.Context, req protocol.MachineFileRequest) (*protocol.MachineFilePart, error) {
	if !g.hasMachine {
		return nil, fmt.Errorf("%w: actor has no machine attached", kit.ErrForbidden)
	}
	if g.inner == nil {
		return nil, fmt.Errorf("%w: machine file host unavailable", kit.ErrUnavailable)
	}
	return g.inner.File(ctx, req)
}

// BundleCallParams specifies one Bundle Protocol v1 operation invocation.
type BundleCallParams struct {
	Key            string
	Code           string
	AllowedSecrets []string
	Op             protocol.BundleOp
	Context        protocol.BundleContext
	Host           BundleHost
}

// ExecutorTelemetry reports live isolate health from Ping().
type ExecutorTelemetry struct {
	Loaded  int
	Loading int
	Queued  int
}

// Executor runs deployed Web-standard ES module agent bundles inside isolated V8 workers.
type Executor interface {
	// Inspect loads a bundle and extracts its static AgentDefinition (verifying protocol == 1).
	Inspect(ctx context.Context, key, code string) (protocol.AgentDefinition, error)
	// Call executes one tagged BundleOp with cancellation propagation and guarded host RPCs.
	Call(ctx context.Context, params BundleCallParams) (protocol.CallOutcome, error)
	// Ping verifies isolate responsiveness and reports load counts.
	Ping(ctx context.Context) (ExecutorTelemetry, error)
	// Close shuts down the underlying isolate runtime cleanly.
	Close() error
}
