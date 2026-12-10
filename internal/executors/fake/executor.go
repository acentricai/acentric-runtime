// Package fake provides an in-process deterministic executors.Executor for fast
// tests that do not require an external workerd binary.
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Handler handles one BundleOp in a fake bundle.
type Handler func(ctx context.Context, op protocol.BundleOp, bctx protocol.BundleContext, host executors.BundleHost) (protocol.CallOutcome, error)

// Bundle defines one registered fake agent bundle.
type Bundle struct {
	Definition protocol.AgentDefinition
	Handle     Handler
}

// Executor implements executors.Executor in memory.
type Executor struct {
	mu      sync.RWMutex
	bundles map[string]Bundle
}

var _ executors.Executor = (*Executor)(nil)

// New creates an empty fake Executor.
func New() *Executor {
	return &Executor{bundles: make(map[string]Bundle)}
}

// Register binds bundle key (or exact code string) to a fake Bundle.
func (e *Executor) Register(key string, b Bundle) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.bundles[key] = b
}

func (e *Executor) Inspect(_ context.Context, key, code string) (protocol.AgentDefinition, error) {
	e.mu.RLock()
	b, ok := e.bundles[key]
	if !ok {
		b, ok = e.bundles[code]
	}
	e.mu.RUnlock()
	if !ok {
		// Allow inline JSON-encoded AgentDefinition in fast tests.
		var def protocol.AgentDefinition
		if err := json.Unmarshal([]byte(code), &def); err == nil && len(def.Providers) > 0 {
			return def, nil
		}
		return protocol.AgentDefinition{}, fmt.Errorf("%w: unknown fake bundle %q", kit.ErrInvalidRequest, key)
	}
	return b.Definition, nil
}

func (e *Executor) Call(ctx context.Context, params executors.BundleCallParams) (protocol.CallOutcome, error) {
	e.mu.RLock()
	b, ok := e.bundles[params.Key]
	if !ok {
		b, ok = e.bundles[params.Code]
	}
	e.mu.RUnlock()
	if !ok {
		return protocol.CallOutcome{}, fmt.Errorf("%w: unknown fake bundle %q", kit.ErrInvalidRequest, params.Key)
	}
	guarded := executors.NewGuardedHost(params.Host, params.AllowedSecrets, params.Context.Machine != nil)
	if b.Handle == nil {
		return protocol.CallOutcome{OK: true, Value: json.RawMessage("null")}, nil
	}
	return b.Handle(ctx, params.Op, params.Context, guarded)
}

func (e *Executor) Ping(_ context.Context) (executors.ExecutorTelemetry, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return executors.ExecutorTelemetry{Loaded: len(e.bundles)}, nil
}

func (e *Executor) Close() error { return nil }
