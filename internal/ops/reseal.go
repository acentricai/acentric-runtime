package ops

import (
	"context"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

// Reseal seals every sealed value of the store again with current, opening each with current or
// any of old, in one transaction: a value that opens with none leaves everything as it was
// ([SRV-027]). After it, the old keys seal nothing, and may go.
func Reseal(ctx context.Context, store ResealStore, current []byte, old ...[]byte) (int, error) {
	newSealer, err := kit.NewAESGCMSealer(current)
	if err != nil {
		return 0, err
	}
	oldSealer, err := kit.NewMultiKeySealer(current, old...)
	if err != nil {
		return 0, err
	}
	return store.ResealAll(ctx, oldSealer, newSealer)
}
