// Package core holds Acentric's domain engine and actor harness logic during the
// modular refactor. Shared kernel types live in internal/kit.
package core

import "github.com/acentricai/acentric-runtime/internal/kit"

// BlobStore and EventBus are re-exported from internal/kit during modular extraction.
type (
	BlobStore = kit.BlobStore
	EventBus  = kit.EventBus
)
