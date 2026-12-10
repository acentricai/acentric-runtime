package kit

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

var (
	slugRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	secretNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	mcpNameRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

	reservedIDPrefixes = []string{"agt_", "dep_", "act_", "acc_", "mch_", "key_", "ses_", "sin_", "inp_"}
)

// HashToken returns the lowercase SHA-256 hex digest of a bearer/enrollment token.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeEqual compares two strings in constant time.
func ConstantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// RandomHex returns nBytes of cryptographically random bytes encoded as lowercase hex.
func RandomHex(nBytes int) (string, error) {
	if nBytes < 0 {
		return "", fmt.Errorf("invalid random byte count %d", nBytes)
	}
	var stack [32]byte
	var b []byte
	if nBytes <= len(stack) {
		b = stack[:nBytes]
	} else {
		b = make([]byte, nBytes)
	}
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// IsValidSlug reports whether s is a valid resource slug (not colliding with reserved ID prefixes).
func IsValidSlug(s string) bool {
	if !slugRe.MatchString(s) {
		return false
	}
	for _, p := range reservedIDPrefixes {
		if strings.HasPrefix(s, p) {
			return false
		}
	}
	return true
}

// IsValidSecretName reports whether s is a valid secret/env identifier.
func IsValidSecretName(s string) bool {
	return secretNameRe.MatchString(s)
}

// IsValidMCPName reports whether s is a valid MCP server identifier.
func IsValidMCPName(s string) bool {
	return mcpNameRe.MatchString(s)
}

// CanAgentByIDOrName checks agent-scoped permission against either agent ID or agent name.
func CanAgentByIDOrName(p protocol.Principal, perm protocol.Permission, agentID, agentName string) bool {
	return p.CanAgent(perm, agentID) || p.CanAgent(perm, agentName)
}

// CanActorByAgent checks actor-scoped permission against either agent ID or agent name.
func CanActorByAgent(p protocol.Principal, perm protocol.Permission, agentID, agentName, actorID string) bool {
	return p.CanActor(perm, agentID, actorID) || p.CanActor(perm, agentName, actorID)
}

// ClampLimit normalizes pagination limits to the standard [1..200] window (default 50).
func ClampLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 200 {
		return 200
	}
	return limit
}
