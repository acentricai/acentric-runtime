package protocol

// ErrorCode identifies a stable machine-readable API error condition.
type ErrorCode string

const (
	ErrInvalidRequest       ErrorCode = "invalid_request"
	ErrUnauthorized         ErrorCode = "unauthorized"
	ErrForbidden            ErrorCode = "forbidden"
	ErrNotFound             ErrorCode = "not_found"
	ErrConflict             ErrorCode = "conflict"
	ErrNameTaken            ErrorCode = "name_taken"
	ErrProviderFailed       ErrorCode = "provider_failed"
	ErrUnavailable          ErrorCode = "unavailable"
	ErrUnsupportedProtocol  ErrorCode = "unsupported_protocol"
	ErrInvalidAgent         ErrorCode = "invalid_agent"
	ErrUnsupportedFeature   ErrorCode = "unsupported_feature"
	ErrInvalidConfiguration ErrorCode = "invalid_configuration"
	ErrActorBusy            ErrorCode = "actor_busy"
	ErrActorArchived        ErrorCode = "actor_archived"
	ErrUnknownInput         ErrorCode = "unknown_input"
	ErrInvalidInput         ErrorCode = "invalid_input"
	ErrMachineOffline       ErrorCode = "machine_offline"
	ErrMachineRefused       ErrorCode = "machine_refused"
	ErrSandboxProviderError ErrorCode = "sandbox_provider_failed"
	ErrTooLarge             ErrorCode = "too_large"
	ErrRateLimited          ErrorCode = "rate_limited"
	ErrInternal             ErrorCode = "internal_error"
)

// ErrorBody is the inner payload of all /v1 JSON error responses.
type ErrorBody struct {
	Code    ErrorCode      `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
	// RequestID is the request's, as its X-Request-Id header says ([SRV-038]).
	RequestID string `json:"requestId,omitempty"`
}

// ErrorEnvelope is the canonical /v1 HTTP error response shape.
type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

// Readiness is returned by GET /health and GET /health/live ([SRV-038]): Problems are what
// keep the server from taking requests now, and only /health has any.
type Readiness struct {
	OK       bool     `json:"ok"`
	Version  string   `json:"version"`
	Problems []string `json:"problems,omitempty"`
}

// HealthResponse is returned by GET /v1/health.
type HealthResponse struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
	Channel string `json:"channel"`
}
