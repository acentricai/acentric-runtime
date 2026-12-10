package protocol

import "log/slog"

const (
	redactedValue = "[REDACTED]"
	redactedJSON  = `"[REDACTED]"`
)

// Secret wraps sensitive material (API keys, actor secrets, MCP headers, tokens)
// so it can never accidentally leak via fmt, slog, JSON marshaling, or error wrapping.
// Call Expose() only at the exact boundary where the raw value is required (encryption,
// outbound HTTP header, or authorized isolate RPC).
type Secret struct {
	value string
}

// NewSecret wraps a raw string in a Secret.
func NewSecret(raw string) Secret {
	return Secret{value: raw}
}

// Expose returns the raw underlying secret value.
func (s Secret) Expose() string {
	return s.value
}

// IsEmpty reports whether the secret contains no value.
func (s Secret) IsEmpty() bool {
	return s.value == ""
}

// String implements fmt.Stringer and always redacts the secret.
func (s Secret) String() string {
	return redactedValue
}

// GoString implements fmt.GoStringer and always redacts the secret.
func (s Secret) GoString() string {
	return redactedValue
}

// LogValue implements slog.LogValuer and always redacts the secret.
func (s Secret) LogValue() slog.Value {
	return slog.StringValue(redactedValue)
}

// MarshalText implements encoding.TextMarshaler and always redacts the secret.
func (s Secret) MarshalText() ([]byte, error) {
	return []byte(redactedValue), nil
}

// MarshalJSON implements json.Marshaler and always redacts the secret.
func (s Secret) MarshalJSON() ([]byte, error) {
	return []byte(redactedJSON), nil
}
