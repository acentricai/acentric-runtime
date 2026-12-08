package core

import (
	"fmt"
	"sort"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/provider"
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
// provider that keeps sign-ins or sessions only one SQLite server can hold cannot be run on
// Postgres ([PROV-015]). Each is named by its ID.
func ValidateProviderStorage(backend StorageBackend, enabled map[string]provider.Rules) error {
	if backend == "" {
		backend = StorageSQLite
	}
	if backend == StorageSQLite {
		return nil
	}
	var needs []string
	for id, rules := range enabled {
		if rules.NeedsSQLite {
			needs = append(needs, id)
		}
	}
	if len(needs) == 0 {
		return nil
	}
	sort.Strings(needs)
	return fmt.Errorf("%w: subscription providers (%s) are only supported with single-node sqlite storage, not %q",
		ErrInvalidRequest, strings.Join(needs, ", "), backend)
}
