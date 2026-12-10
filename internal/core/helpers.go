package core

import "github.com/acentricai/acentric-runtime/internal/kit"

// Transitional helper wrappers delegating to internal/kit for remaining legacy core files.
func hashToken(raw string) string { return kit.HashToken(raw) }

func constantTimeEqual(a, b string) bool { return kit.ConstantTimeEqual(a, b) }

func randomHex(nBytes int) (string, error) { return kit.RandomHex(nBytes) }
