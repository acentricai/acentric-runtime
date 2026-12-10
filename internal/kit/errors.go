package kit

import (
	"errors"
	"fmt"
	"time"
)

// Domain sentinel errors translated cleanly to HTTP status codes in internal/server.
var (
	ErrInvalidRequest       = errors.New("invalid request")
	ErrUnauthorized         = errors.New("unauthorized")
	ErrForbidden            = errors.New("forbidden")
	ErrNotFound             = errors.New("not found")
	ErrConflict             = errors.New("conflict")
	ErrNameTaken            = errors.New("name taken")
	ErrProviderFailed       = errors.New("provider failed")
	ErrUnavailable          = errors.New("provider unavailable")
	ErrUnsupportedProtocol  = errors.New("unsupported protocol")
	ErrInvalidAgent         = errors.New("invalid agent")
	ErrUnsupportedFeature   = errors.New("unsupported feature")
	ErrInvalidConfiguration = errors.New("invalid configuration")
	ErrActorBusy            = errors.New("actor busy")
	ErrActorArchived        = errors.New("actor archived")
	ErrUnknownInput         = errors.New("unknown input")
	ErrInvalidInput         = errors.New("invalid input")
	ErrMachineOffline       = errors.New("machine offline")
	ErrMachineRefused       = errors.New("machine refused")
	// ErrCommandLost is a command its machine no longer has, nor an ending of: the machine
	// restarted, the command was killed from outside, or the machine was removed (machines/daemon.md).
	ErrCommandLost          = errors.New("command lost")
	ErrSandboxProviderError = errors.New("sandbox provider failed")
	ErrTooLarge             = errors.New("payload too large")
	// ErrSearchKeyRejected is a search provider refusing the key it was called with.
	ErrSearchKeyRejected = errors.New("search key rejected")
	// ErrRateLimited is a request refused for a while, as after too many failed sign-ins.
	ErrRateLimited = errors.New("rate limited")
	// ErrNoSecretKey is what a server started without a key for secrets answers each secret with.
	ErrNoSecretKey = fmt.Errorf("%w: the server was started without a key for secrets (ACENTRIC_SECRET_KEY), so it keeps none", ErrUnavailable)
)

// Waiter is an error that says how long to wait before trying again: the API says it in
// Retry-After ([SRV-038]).
type Waiter interface {
	RetryAfter() time.Duration
}
