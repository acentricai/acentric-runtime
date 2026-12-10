package core

import (
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// StorageBackend, ParseFeatureToggle, and ValidateProviderStorage re-exported during modular extraction.
type StorageBackend = kit.StorageBackend

const (
	StorageSQLite   = kit.StorageSQLite
	StoragePostgres = kit.StoragePostgres
)

var (
	ParseFeatureToggle      = kit.ParseFeatureToggle
	ValidateProviderStorage = providers.ValidateProviderStorage
)
