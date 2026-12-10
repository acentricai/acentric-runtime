package httpcall

import (
	"encoding/json"
	"unicode/utf8"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// Kind is why a call failed as a provider's errors say it, finer than the engine's kinds: each
// is read as one of those, and says whether the same call may work made again later.
type Kind int

const (
	// RateLimited is too many calls: the same call may work later.
	RateLimited Kind = iota
	// Overloaded is a provider that cannot take the call now.
	Overloaded
	// Network is a call that did not reach the provider, or whose answer did not come back.
	Network
	// Timeout is a provider that took too long, or went quiet.
	Timeout
	// ProviderError is a provider that failed in a way that is its own.
	ProviderError
	// InvalidResponse is an answer that is not one.
	InvalidResponse
	// Auth is a credential that was refused.
	Auth
	// Quota is an account that has used what it may: the call is refused until that changes.
	Quota
	// InvalidRequest is a call refused as it is: the same call will be refused again.
	InvalidRequest
	// ContextOverflow is a conversation longer than the model reads.
	ContextOverflow
	// Policy is a call refused for what it asks.
	Policy
	// NotFound is a model, or another thing the call names, that there is none of.
	NotFound
	// StaleReasoning is reasoning tied to what has changed since: the call without it is taken.
	StaleReasoning
)

// engineKind is each kind as the engine reads it, and whether a call that failed so may be
// made again. A quota is a rate limit that lasts, and is not waited out.
var engineKind = map[Kind]struct {
	kind      protocol.FailureKind
	retryable bool
}{
	RateLimited:     {protocol.FailureRateLimit, true},
	Overloaded:      {protocol.FailureOverloaded, true},
	Network:         {protocol.FailureNetwork, true},
	Timeout:         {protocol.FailureNetwork, true},
	ProviderError:   {protocol.FailureOther, true},
	InvalidResponse: {protocol.FailureOther, false},
	Auth:            {protocol.FailureAuth, false},
	Quota:           {protocol.FailureRateLimit, false},
	InvalidRequest:  {protocol.FailureInvalidRequest, false},
	ContextOverflow: {protocol.FailureContextLength, false},
	Policy:          {protocol.FailureInvalidRequest, false},
	NotFound:        {protocol.FailureInvalidRequest, false},
	StaleReasoning:  {protocol.FailureStaleReasoning, false},
}

// Fail is a failure of a kind, with the retry the kind means.
func Fail(kind Kind, message string) *providers.ProviderError {
	k := engineKind[kind]
	return &providers.ProviderError{Kind: k.kind, Message: message, Retryable: k.retryable}
}

// KindForStatus is the kind an HTTP status means when nothing more is known.
func KindForStatus(status int) Kind {
	switch {
	case status == 401 || status == 403:
		return Auth
	case status == 402:
		return Quota
	case status == 404:
		return NotFound
	case status == 408 || status == 504:
		return Timeout
	case status == 429:
		return RateLimited
	case status == 503 || status == 529:
		return Overloaded
	case status >= 500:
		return ProviderError
	default:
		return InvalidRequest
	}
}

// Shown is an error as a provider wrote it, cut to 500 bytes on a UTF-8 boundary, for a
// failure's message when nothing better says it.
func Shown(text []byte) string {
	if len(text) <= 500 {
		return string(text)
	}
	cut := 500
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return string(text[:cut])
}

// Object is v when it is a JSON object, else nil.
func Object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// String is v when it is a string, else "".
func String(v any) string {
	s, _ := v.(string)
	return s
}

// Tokens is a count of tokens, or 0 when v is not a whole number that is not negative.
func Tokens(v any) int {
	switch n := v.(type) {
	case float64:
		if n >= 0 && n == float64(int(n)) {
			return int(n)
		}
	case json.Number:
		if i, err := n.Int64(); err == nil && i >= 0 {
			return int(i)
		}
	}
	return 0
}
