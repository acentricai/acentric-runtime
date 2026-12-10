package protocol

import (
	"fmt"
	"slices"
)

// KeyScopeKind identifies the authority tier of an API key.
type KeyScopeKind string

const (
	ScopeEngine KeyScopeKind = "engine"
	ScopeAgent  KeyScopeKind = "agent"
	ScopeActor  KeyScopeKind = "actor"
)

// KeyScope restricts an API key to the whole engine, a single agent, or a single actor.
type KeyScope struct {
	Kind  KeyScopeKind `json:"kind"`
	Agent string       `json:"agent,omitempty"`
	Actor string       `json:"actor,omitempty"`
}

// Validate checks that KeyScope has a valid kind and required target identifier.
func (s KeyScope) Validate() error {
	switch s.Kind {
	case ScopeEngine:
		if s.Agent != "" || s.Actor != "" {
			return fmt.Errorf("engine scope must not specify agent or actor")
		}
		return nil
	case ScopeAgent:
		if s.Agent == "" || s.Actor != "" {
			return fmt.Errorf("agent scope requires agent and must not specify actor")
		}
		return nil
	case ScopeActor:
		if s.Actor == "" || s.Agent != "" {
			return fmt.Errorf("actor scope requires actor and must not specify agent")
		}
		return nil
	default:
		return fmt.Errorf("invalid key scope kind %q", s.Kind)
	}
}

// Permission identifies a granular API capability granted to an API key.
type Permission string

const (
	PermAgentsRead     Permission = "agents:read"
	PermAgentsDeploy   Permission = "agents:deploy"
	PermSecretsWrite   Permission = "secrets:write"
	PermActorsRead     Permission = "actors:read"
	PermActorsWrite    Permission = "actors:write"
	PermActorsSend     Permission = "actors:send"
	PermActorsStop     Permission = "actors:stop"
	PermMachinesManage Permission = "machines:manage"
	PermMachinesRun    Permission = "machines:run"
	PermAccountsManage Permission = "accounts:manage"
	PermUsageRead      Permission = "usage:read"
	PermKeysManage     Permission = "keys:manage"
	PermAuditRead      Permission = "audit:read"
	PermOpsManage      Permission = "ops:manage"
)

var (
	enginePermissions = []Permission{
		PermAgentsRead, PermAgentsDeploy,
		PermSecretsWrite,
		PermActorsRead, PermActorsWrite, PermActorsSend, PermActorsStop,
		PermMachinesManage, PermMachinesRun,
		PermAccountsManage,
		PermUsageRead,
		PermKeysManage,
		PermAuditRead,
		PermOpsManage,
	}
	agentPermissions = []Permission{
		PermAgentsRead, PermAgentsDeploy,
		PermSecretsWrite,
		PermActorsRead, PermActorsWrite, PermActorsSend, PermActorsStop,
		PermUsageRead,
	}
	actorPermissions = []Permission{
		PermSecretsWrite,
		PermActorsRead, PermActorsWrite, PermActorsSend, PermActorsStop,
		PermUsageRead,
	}
)

// DefaultPermissions returns all valid permissions for a scope kind.
func DefaultPermissions(kind KeyScopeKind) ([]Permission, error) {
	switch kind {
	case ScopeEngine:
		return slices.Clone(enginePermissions), nil
	case ScopeAgent:
		return slices.Clone(agentPermissions), nil
	case ScopeActor:
		return slices.Clone(actorPermissions), nil
	default:
		return nil, fmt.Errorf("invalid key scope kind %q", kind)
	}
}

// ResolvePermissions validates requested permissions against the scope kind and
// deduplicates them. An empty slice resolves to all default permissions for the scope.
func ResolvePermissions(kind KeyScopeKind, requested []Permission) ([]Permission, error) {
	allowed, err := DefaultPermissions(kind)
	if err != nil {
		return nil, err
	}
	if len(requested) == 0 {
		return allowed, nil
	}
	seen := make(map[Permission]bool, len(requested))
	resolved := make([]Permission, 0, len(requested))
	for _, p := range requested {
		if !slices.Contains(allowed, p) {
			return nil, fmt.Errorf("permission %q is not valid for scope %q", p, kind)
		}
		if !seen[p] {
			seen[p] = true
			resolved = append(resolved, p)
		}
	}
	return resolved, nil
}

// Owner represents the single owner account of the runtime.
type Owner struct {
	Email     string `json:"email"`
	CreatedAt int64  `json:"createdAt"`
}

// Session represents an active owner dashboard session (never includes the raw token).
type Session struct {
	ID         string `json:"id"`
	CreatedAt  int64  `json:"createdAt"`
	ExpiresAt  int64  `json:"expiresAt"`
	LastUsedAt *int64 `json:"lastUsedAt"`
	Current    bool   `json:"current,omitempty"`
}

// APIKey represents API key metadata (never includes the full token or hash).
type APIKey struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Prefix      string       `json:"prefix"`
	Scope       KeyScope     `json:"scope"`
	Permissions []Permission `json:"permissions"`
	ExpiresAt   *int64       `json:"expiresAt"`
	LastUsedAt  *int64       `json:"lastUsedAt"`
	CreatedAt   int64        `json:"createdAt"`
}

// PrincipalKind distinguishes an interactive owner session from an API key.
type PrincipalKind string

const (
	PrincipalOwner PrincipalKind = "owner"
	PrincipalKey   PrincipalKind = "key"
	// PrincipalSystem is the server itself, in the audit log: what it does of its own, such as
	// a scheduled backup. No request is made as it.
	PrincipalSystem PrincipalKind = "system"
)

// Principal describes the authenticated caller returned by GET /v1/me.
type Principal struct {
	Kind        PrincipalKind `json:"kind"`
	Email       string        `json:"email,omitempty"`
	Session     string        `json:"session,omitempty"`
	ID          string        `json:"id,omitempty"`
	Name        string        `json:"name,omitempty"`
	Scope       *KeyScope     `json:"scope,omitempty"`
	Permissions []Permission  `json:"permissions,omitempty"`
}

// IsOwner reports whether the principal is an authenticated owner session.
func (p Principal) IsOwner() bool {
	return p.Kind == PrincipalOwner
}

// CanEngine reports whether the principal holds an engine-wide permission.
func (p Principal) CanEngine(perm Permission) bool {
	if p.IsOwner() {
		return true
	}
	if p.Kind != PrincipalKey || p.Scope == nil || p.Scope.Kind != ScopeEngine {
		return false
	}
	return slices.Contains(p.Permissions, perm)
}

// CanAgent reports whether the principal holds a permission on a specific agent.
func (p Principal) CanAgent(perm Permission, agent string) bool {
	if p.IsOwner() {
		return true
	}
	if p.Kind != PrincipalKey || p.Scope == nil || !slices.Contains(p.Permissions, perm) {
		return false
	}
	switch p.Scope.Kind {
	case ScopeEngine:
		return true
	case ScopeAgent:
		return agent != "" && p.Scope.Agent == agent
	default:
		return false
	}
}

// CanActor reports whether the principal holds a permission on a specific actor belonging to agent.
func (p Principal) CanActor(perm Permission, agent, actor string) bool {
	if p.IsOwner() {
		return true
	}
	if p.Kind != PrincipalKey || p.Scope == nil || !slices.Contains(p.Permissions, perm) {
		return false
	}
	switch p.Scope.Kind {
	case ScopeEngine:
		return true
	case ScopeAgent:
		return agent != "" && p.Scope.Agent == agent
	case ScopeActor:
		return actor != "" && p.Scope.Actor == actor
	default:
		return false
	}
}

// SetupRequest is the body of POST /v1/setup.
type SetupRequest struct {
	Token    string `json:"token"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

// SignInRequest is the body of POST /v1/sign-in.
type SignInRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// AuthResponse is returned by POST /v1/setup and POST /v1/sign-in.
type AuthResponse struct {
	Owner   Owner   `json:"owner"`
	Session Session `json:"session"`
}

// ChangePasswordRequest is the body of POST /v1/me/password.
type ChangePasswordRequest struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

// SessionListResponse is returned by GET /v1/sessions.
type SessionListResponse struct {
	Items []Session `json:"items"`
}

// CreateKeyRequest is the body of POST /v1/keys.
type CreateKeyRequest struct {
	Name        string       `json:"name"`
	Scope       KeyScope     `json:"scope"`
	Permissions []Permission `json:"permissions,omitempty"`
	ExpiresAt   *int64       `json:"expiresAt,omitempty"`
}

// CreateKeyResponse is returned once by POST /v1/keys.
type CreateKeyResponse struct {
	Key   APIKey `json:"key"`
	Token string `json:"token"`
}

// KeyListResponse is returned by GET /v1/keys.
type KeyListResponse struct {
	Items      []APIKey `json:"items"`
	NextCursor *string  `json:"nextCursor"`
}
