package core

import "errors"

// Domain sentinel errors translated cleanly to HTTP status codes in internal/server.
var (
	ErrInvalidRequest = errors.New("invalid request")
	ErrUnauthorized   = errors.New("unauthorized")
	ErrForbidden      = errors.New("forbidden")
	ErrNotFound       = errors.New("not found")
	ErrConflict       = errors.New("conflict")
	ErrNameTaken      = errors.New("name taken")
	ErrProviderFailed = errors.New("provider failed")
	ErrUnavailable    = errors.New("provider unavailable")
)
