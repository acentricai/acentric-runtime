package harness

import (
	"context"

	"github.com/acentricai/acentric-runtime/internal/machines/sandbox"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// MapBoatState exposes BoatProvider's canonical Boat API state mapper for conformance verification.
func MapBoatState(state string) protocol.SandboxState {
	return sandbox.MapBoatState(state)
}

// BoatSandboxState queries a Boat API endpoint's GET /sandboxes/{id} state through BoatProvider.
func BoatSandboxState(ctx context.Context, baseURL, apiKey, sandboxID string) (protocol.SandboxState, error) {
	b := sandbox.NewBoatProvider(sandbox.BoatOptions{BaseURL: baseURL})
	return b.State(ctx, protocol.NewSecret(apiKey), nil, sandboxID)
}
