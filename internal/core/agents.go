package core

import (
	"regexp"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Agent service and record types re-exported from internal/agents during modular extraction.
type (
	AgentRecord      = agents.AgentRecord
	DeploymentRecord = agents.DeploymentRecord
	AgentService     = agents.Service
)

var NewAgentService = agents.NewService

// Transitional validation/authz wrappers for remaining legacy core files (retired in Phase 8).
var (
	secretNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	mcpNameRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

func isValidSlug(s string) bool { return kit.IsValidSlug(s) }

func canAgentByIDOrName(p protocol.Principal, perm protocol.Permission, agentID, agentName string) bool {
	return kit.CanAgentByIDOrName(p, perm, agentID, agentName)
}

func canActorByAgent(p protocol.Principal, perm protocol.Permission, agentID, agentName, actorID string) bool {
	return kit.CanActorByAgent(p, perm, agentID, agentName, actorID)
}

func clampLimit(limit int) int { return kit.ClampLimit(limit) }
