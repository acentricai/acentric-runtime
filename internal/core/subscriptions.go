package core

import (
	"fmt"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"sort"
	"strings"
)

// StorageBackend identifies the persistence mode of an acentric-server instance.
type StorageBackend string

const (
	StorageSQLite   StorageBackend = "sqlite"
	StoragePostgres StorageBackend = "postgres"
)

// ParseFeatureToggle interprets common boolean/on-off environment flag values ("on", "true", "1", "yes").
func ParseFeatureToggle(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on", "true", "1", "yes":
		return true
	default:
		return false
	}
}

// ValidateProviderStorage says whether the providers enabled can be run on a storage backend: a
// plan only on SQLite. A plan's terms are for its owner's own use, and a server of one's own is
// one machine on SQLite; a server on Postgres is one set up to serve others, and one that moves
// between machines, each to install a plan's tools again (Claude's Agent SDK). This does not
// enforce the terms, and is not meant to: it keeps a plan out of the deployment that is not for
// it. Each provider is named by its ID.
func ValidateProviderStorage(backend StorageBackend, enabled []protocol.Provider) error {
	if backend == "" {
		backend = StorageSQLite
	}
	if backend == StorageSQLite {
		return nil
	}
	var plans []string
	for _, p := range enabled {
		if p.Plan {
			plans = append(plans, p.ID)
		}
	}
	if len(plans) == 0 {
		return nil
	}
	sort.Strings(plans)
	return fmt.Errorf("%w: plans (%s) are for a server of one's own, on SQLite, and not on %s: a plan is for its owner's use, not for serving others",
		ErrInvalidRequest, strings.Join(plans, ", "), backend)
}
