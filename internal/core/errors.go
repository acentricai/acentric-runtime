package core

import "github.com/acentricai/acentric-runtime/internal/kit"

// Domain sentinel errors re-exported from internal/kit during modular extraction.
var (
	ErrInvalidRequest       = kit.ErrInvalidRequest
	ErrUnauthorized         = kit.ErrUnauthorized
	ErrForbidden            = kit.ErrForbidden
	ErrNotFound             = kit.ErrNotFound
	ErrConflict             = kit.ErrConflict
	ErrNameTaken            = kit.ErrNameTaken
	ErrProviderFailed       = kit.ErrProviderFailed
	ErrUnavailable          = kit.ErrUnavailable
	ErrUnsupportedProtocol  = kit.ErrUnsupportedProtocol
	ErrInvalidAgent         = kit.ErrInvalidAgent
	ErrUnsupportedFeature   = kit.ErrUnsupportedFeature
	ErrInvalidConfiguration = kit.ErrInvalidConfiguration
	ErrActorBusy            = kit.ErrActorBusy
	ErrActorArchived        = kit.ErrActorArchived
	ErrUnknownInput         = kit.ErrUnknownInput
	ErrInvalidInput         = kit.ErrInvalidInput
	ErrMachineOffline       = kit.ErrMachineOffline
	ErrMachineRefused       = kit.ErrMachineRefused
	ErrCommandLost          = kit.ErrCommandLost
	ErrSandboxProviderError = kit.ErrSandboxProviderError
	ErrTooLarge             = kit.ErrTooLarge
	ErrSearchKeyRejected    = kit.ErrSearchKeyRejected
	ErrRateLimited          = kit.ErrRateLimited
)

// Waiter is re-exported from internal/kit during modular extraction.
type Waiter = kit.Waiter
