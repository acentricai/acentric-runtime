package core

import "github.com/acentricai/acentric-runtime/internal/kit"

// Sealer types and constructors re-exported from internal/kit during modular extraction.
type (
	Sealer             = kit.Sealer
	SealedSecretRecord = kit.SealedSecretRecord
	AESGCMSealer       = kit.AESGCMSealer
	MultiKeySealer     = kit.MultiKeySealer
	NoKeySealer        = kit.NoKeySealer
)

var (
	ErrNoSecretKey    = kit.ErrNoSecretKey
	NewAESGCMSealer   = kit.NewAESGCMSealer
	NewMultiKeySealer = kit.NewMultiKeySealer
)
