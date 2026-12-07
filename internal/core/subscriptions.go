package core

import (
	"fmt"
	"strings"
)

// StorageBackend identifies the persistence mode of an acentric-server instance.
type StorageBackend string

const (
	StorageSQLite   StorageBackend = "sqlite"
	StoragePostgres StorageBackend = "postgres"
)

// SubscriptionConfig describes per-provider feature flags and storage backend constraints ([PROV-015]).
type SubscriptionConfig struct {
	StorageBackend StorageBackend
	EnableChatGPT  bool
	EnableClaude   bool
}

// ParseFeatureToggle interprets common boolean/on-off environment flag values ("on", "true", "1", "yes").
func ParseFeatureToggle(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on", "true", "1", "yes":
		return true
	default:
		return false
	}
}

// ValidateSubscriptionConfig enforces that subscription sign-in providers (ChatGPT, Claude)
// are only enabled when running on single-node SQLite storage (never multi-server Postgres).
func ValidateSubscriptionConfig(cfg SubscriptionConfig) error {
	backend := cfg.StorageBackend
	if backend == "" {
		backend = StorageSQLite
	}
	if !cfg.EnableChatGPT && !cfg.EnableClaude {
		return nil
	}
	if backend != StorageSQLite {
		var enabled []string
		if cfg.EnableChatGPT {
			enabled = append(enabled, "chatgpt")
		}
		if cfg.EnableClaude {
			enabled = append(enabled, "claude")
		}
		return fmt.Errorf("%w: subscription providers (%s) are only supported with single-node sqlite storage, not %q",
			ErrInvalidRequest, strings.Join(enabled, ", "), backend)
	}
	return nil
}
