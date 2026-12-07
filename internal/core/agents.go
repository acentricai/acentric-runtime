package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

var (
	slugRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	secretNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	mcpNameRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

	reservedIDPrefixes = []string{"agt_", "dep_", "act_", "acc_", "mch_", "key_", "ses_", "sin_", "inp_"}
)

const maxBundleBytes = 20 << 20 // 20 MiB

// AgentService manages agents, immutable deployments, and sealed agent secrets.
type AgentService struct {
	store    Store
	blobs    BlobStore
	sealer   Sealer
	executor Executor
	audit    AuditRecorder
	now      func() time.Time
}

// SetAudit attaches an immutable audit recorder for deploy/agent/secret mutations.
func (s *AgentService) SetAudit(audit AuditRecorder) { s.audit = audit }

// NewAgentService constructs an AgentService.
func NewAgentService(store Store, blobs BlobStore, sealer Sealer, executor Executor, now func() time.Time) *AgentService {
	if now == nil {
		now = time.Now
	}
	return &AgentService{
		store:    store,
		blobs:    blobs,
		sealer:   sealer,
		executor: executor,
		now:      now,
	}
}

// Deploy inspects, persists, and optionally activates an immutable agent deployment.
func (s *AgentService) Deploy(ctx context.Context, p protocol.Principal, req protocol.DeployRequest) (protocol.DeployResponse, error) {
	name := strings.TrimSpace(req.Agent)
	if !isValidSlug(name) {
		return protocol.DeployResponse{}, fmt.Errorf("%w: invalid agent name %q", ErrInvalidRequest, req.Agent)
	}
	if req.Manifest.Protocol != protocol.BundleProtocolVersion {
		return protocol.DeployResponse{}, fmt.Errorf("%w: bundle protocol %d is not supported (expected %d)", ErrUnsupportedProtocol, req.Manifest.Protocol, protocol.BundleProtocolVersion)
	}
	if req.Code == "" {
		return protocol.DeployResponse{}, fmt.Errorf("%w: bundle code is required", ErrInvalidRequest)
	}
	if len(req.Code) > maxBundleBytes {
		return protocol.DeployResponse{}, fmt.Errorf("%w: bundle code exceeds 20 MiB limit", ErrInvalidRequest)
	}

	existing, err := s.store.GetAgent(ctx, name)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return protocol.DeployResponse{}, err
	}
	if existing != nil {
		if !canAgentByIDOrName(p, protocol.PermAgentsDeploy, existing.ID, existing.Name) {
			return protocol.DeployResponse{}, fmt.Errorf("%w: requires agents:deploy permission", ErrForbidden)
		}
	} else {
		if !p.CanAgent(protocol.PermAgentsDeploy, name) {
			return protocol.DeployResponse{}, fmt.Errorf("%w: requires agents:deploy permission", ErrForbidden)
		}
	}

	sum := sha256.Sum256([]byte(req.Code))
	hash := hex.EncodeToString(sum[:])

	// Deduplicate identical latest hash cleanly.
	if existing != nil {
		latest, err := s.store.GetDeployment(ctx, existing.ID, existing.LatestDeployID)
		if err != nil {
			return protocol.DeployResponse{}, err
		}
		if latest.Hash == hash {
			unset, err := s.computeUnsetSecrets(ctx, existing.ID, latest.Definition.Secrets)
			if err != nil {
				return protocol.DeployResponse{}, err
			}
			return protocol.DeployResponse{
				Agent:        toAgentDTO(*existing),
				Deployment:   toDeploymentDTO(*latest),
				Created:      false,
				UnsetSecrets: unset,
			}, nil
		}
	}

	def, err := s.executor.Inspect(ctx, hash, req.Code)
	if err != nil {
		return protocol.DeployResponse{}, fmt.Errorf("%w: %v", ErrInvalidAgent, err)
	}

	digest, err := s.blobs.Put(ctx, []byte(req.Code))
	if err != nil {
		return protocol.DeployResponse{}, err
	}

	depHex, err := randomHex(13)
	if err != nil {
		return protocol.DeployResponse{}, err
	}
	nowMs := s.now().UnixMilli()

	activate := true
	if req.Activate != nil {
		activate = *req.Activate
	}

	var (
		agentRec AgentRecord
		depRec   DeploymentRecord
	)
	if existing == nil {
		agtHex, err := randomHex(13)
		if err != nil {
			return protocol.DeployResponse{}, err
		}
		agentID := "agt_" + agtHex
		depID := "dep_" + depHex
		agentRec = AgentRecord{
			ID:             agentID,
			Name:           name,
			ActiveVersion:  1,
			ActiveDeployID: depID,
			LatestVersion:  1,
			LatestDeployID: depID,
			CreatedAt:      nowMs,
		}
		depRec = DeploymentRecord{
			ID:         depID,
			AgentID:    agentID,
			Version:    1,
			Hash:       hash,
			BlobDigest: digest,
			Manifest:   req.Manifest,
			Definition: def,
			CreatedAt:  nowMs,
		}
		if err := s.store.CreateAgentWithDeployment(ctx, agentRec, depRec); err != nil {
			return protocol.DeployResponse{}, err
		}
	} else {
		depRec = DeploymentRecord{
			ID:         "dep_" + depHex,
			AgentID:    existing.ID,
			Version:    existing.LatestVersion + 1,
			Hash:       hash,
			BlobDigest: digest,
			Manifest:   req.Manifest,
			Definition: def,
			CreatedAt:  nowMs,
		}
		agentRec, err = s.store.AddDeployment(ctx, depRec, activate)
		if err != nil {
			return protocol.DeployResponse{}, err
		}
	}

	unset, err := s.computeUnsetSecrets(ctx, agentRec.ID, def.Secrets)
	if err != nil {
		return protocol.DeployResponse{}, err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "deployment.create", "agent", agentRec.ID, agentRec.Name, map[string]any{
			"deployment": depRec.ID,
			"version":    depRec.Version,
			"activate":   activate,
		})
	}
	return protocol.DeployResponse{
		Agent:        toAgentDTO(agentRec),
		Deployment:   toDeploymentDTO(depRec),
		Created:      true,
		UnsetSecrets: unset,
	}, nil
}

// ListAgents lists deployed agents accessible to the principal.
func (s *AgentService) ListAgents(ctx context.Context, p protocol.Principal, nameFilter string, limit int, cursor string) (protocol.AgentListResponse, error) {
	if p.Kind == protocol.PrincipalKey && p.Scope != nil && p.Scope.Kind == protocol.ScopeAgent {
		// Agent-scoped key can read only its own agent.
		if !slices.Contains(p.Permissions, protocol.PermAgentsRead) {
			return protocol.AgentListResponse{}, fmt.Errorf("%w: requires agents:read permission", ErrForbidden)
		}
		rec, err := s.store.GetAgent(ctx, p.Scope.Agent)
		if errors.Is(err, ErrNotFound) {
			return protocol.AgentListResponse{Items: []protocol.Agent{}}, nil
		}
		if err != nil {
			return protocol.AgentListResponse{}, err
		}
		if nameFilter != "" && rec.Name != nameFilter {
			return protocol.AgentListResponse{Items: []protocol.Agent{}}, nil
		}
		return protocol.AgentListResponse{Items: []protocol.Agent{toAgentDTO(*rec)}}, nil
	}
	if !p.CanEngine(protocol.PermAgentsRead) {
		return protocol.AgentListResponse{}, fmt.Errorf("%w: requires agents:read permission", ErrForbidden)
	}
	limit = clampLimit(limit)
	recs, next, err := s.store.ListAgents(ctx, nameFilter, limit, cursor)
	if err != nil {
		return protocol.AgentListResponse{}, err
	}
	items := make([]protocol.Agent, 0, len(recs))
	for _, r := range recs {
		items = append(items, toAgentDTO(r))
	}
	return protocol.AgentListResponse{Items: items, NextCursor: next}, nil
}

// GetAgent reads one agent by ID or name.
func (s *AgentService) GetAgent(ctx context.Context, p protocol.Principal, idOrName string) (protocol.Agent, error) {
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		return protocol.Agent{}, err
	}
	if !canAgentByIDOrName(p, protocol.PermAgentsRead, rec.ID, rec.Name) {
		return protocol.Agent{}, fmt.Errorf("%w: requires agents:read permission", ErrForbidden)
	}
	return toAgentDTO(*rec), nil
}

// SetActiveVersion promotes or rolls back an agent's active deployment version.
func (s *AgentService) SetActiveVersion(ctx context.Context, p protocol.Principal, idOrName string, version int) (protocol.Agent, error) {
	if version <= 0 {
		return protocol.Agent{}, fmt.Errorf("%w: activeVersion must be a positive integer", ErrInvalidRequest)
	}
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		return protocol.Agent{}, err
	}
	if !canAgentByIDOrName(p, protocol.PermAgentsDeploy, rec.ID, rec.Name) {
		return protocol.Agent{}, fmt.Errorf("%w: requires agents:deploy permission", ErrForbidden)
	}
	updated, err := s.store.SetAgentActiveVersion(ctx, rec.ID, version)
	if err != nil {
		return protocol.Agent{}, err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "agent.update", "agent", updated.ID, updated.Name, map[string]any{"activeVersion": version})
	}
	return toAgentDTO(updated), nil
}

// DeleteAgent deletes an agent (refusing while actors exist unless force == true).
func (s *AgentService) DeleteAgent(ctx context.Context, p protocol.Principal, idOrName string, force bool) error {
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		return err
	}
	if !canAgentByIDOrName(p, protocol.PermAgentsDeploy, rec.ID, rec.Name) {
		return fmt.Errorf("%w: requires agents:deploy permission", ErrForbidden)
	}
	if err := s.store.DeleteAgent(ctx, rec.ID, force); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "agent.delete", "agent", rec.ID, rec.Name, map[string]any{"force": force})
	}
	return nil
}

// ListDeployments lists immutable deployments for an agent, newest first.
func (s *AgentService) ListDeployments(ctx context.Context, p protocol.Principal, idOrName string, limit int, cursor string) (protocol.DeploymentListResponse, error) {
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		return protocol.DeploymentListResponse{}, err
	}
	if !canAgentByIDOrName(p, protocol.PermAgentsRead, rec.ID, rec.Name) {
		return protocol.DeploymentListResponse{}, fmt.Errorf("%w: requires agents:read permission", ErrForbidden)
	}
	limit = clampLimit(limit)
	deps, next, err := s.store.ListDeployments(ctx, rec.ID, limit, cursor)
	if err != nil {
		return protocol.DeploymentListResponse{}, err
	}
	items := make([]protocol.DeploymentSummary, 0, len(deps))
	for _, d := range deps {
		items = append(items, toDeploymentSummary(d))
	}
	return protocol.DeploymentListResponse{Items: items, NextCursor: next}, nil
}

// GetDeployment reads one deployment and its extracted AgentDefinition.
func (s *AgentService) GetDeployment(ctx context.Context, p protocol.Principal, idOrName, deployID string) (protocol.Deployment, error) {
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		return protocol.Deployment{}, err
	}
	if !canAgentByIDOrName(p, protocol.PermAgentsRead, rec.ID, rec.Name) {
		return protocol.Deployment{}, fmt.Errorf("%w: requires agents:read permission", ErrForbidden)
	}
	dep, err := s.store.GetDeployment(ctx, rec.ID, deployID)
	if err != nil {
		return protocol.Deployment{}, err
	}
	return toDeploymentDTO(*dep), nil
}

// GetDeploymentCode reads the bundled ES module source of one deployment.
func (s *AgentService) GetDeploymentCode(ctx context.Context, p protocol.Principal, idOrName, deployID string) (string, error) {
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		return "", err
	}
	if !canAgentByIDOrName(p, protocol.PermAgentsRead, rec.ID, rec.Name) {
		return "", fmt.Errorf("%w: requires agents:read permission", ErrForbidden)
	}
	dep, err := s.store.GetDeployment(ctx, rec.ID, deployID)
	if err != nil {
		return "", err
	}
	raw, err := s.blobs.Get(ctx, dep.BlobDigest)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ListSecrets returns agent secret names and updated timestamps (never values).
func (s *AgentService) ListSecrets(ctx context.Context, p protocol.Principal, idOrName string) (protocol.SecretListResponse, error) {
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		return protocol.SecretListResponse{}, err
	}
	if !canAgentByIDOrName(p, protocol.PermAgentsRead, rec.ID, rec.Name) {
		return protocol.SecretListResponse{}, fmt.Errorf("%w: requires agents:read permission", ErrForbidden)
	}
	secs, err := s.store.ListAgentSecrets(ctx, rec.ID)
	if err != nil {
		return protocol.SecretListResponse{}, err
	}
	items := make([]protocol.SecretEntry, 0, len(secs))
	for _, sec := range secs {
		items = append(items, protocol.SecretEntry{Name: sec.Name, UpdatedAt: sec.UpdatedAt})
	}
	return protocol.SecretListResponse{Items: items}, nil
}

// SetSecret seals and stores an agent-level secret.
func (s *AgentService) SetSecret(ctx context.Context, p protocol.Principal, idOrName, name, value string) error {
	if !secretNameRe.MatchString(name) {
		return fmt.Errorf("%w: invalid secret name %q", ErrInvalidRequest, name)
	}
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		return err
	}
	if !canAgentByIDOrName(p, protocol.PermSecretsWrite, rec.ID, rec.Name) {
		return fmt.Errorf("%w: requires secrets:write permission", ErrForbidden)
	}
	sealed, err := s.sealer.Seal([]byte(value))
	if err != nil {
		return err
	}
	if err := s.store.SetAgentSecret(ctx, rec.ID, SealedSecretRecord{
		Name:        name,
		SealedValue: sealed,
		UpdatedAt:   s.now().UnixMilli(),
	}); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "agent.secret.set", "agent", rec.ID, rec.Name, map[string]any{"secret": name})
	}
	return nil
}

// DeleteSecret removes an agent-level secret.
func (s *AgentService) DeleteSecret(ctx context.Context, p protocol.Principal, idOrName, name string) error {
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		return err
	}
	if !canAgentByIDOrName(p, protocol.PermSecretsWrite, rec.ID, rec.Name) {
		return fmt.Errorf("%w: requires secrets:write permission", ErrForbidden)
	}
	if err := s.store.DeleteAgentSecret(ctx, rec.ID, name); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "agent.secret.delete", "agent", rec.ID, rec.Name, map[string]any{"secret": name})
	}
	return nil
}

func (s *AgentService) computeUnsetSecrets(ctx context.Context, agentID string, declared []string) ([]string, error) {
	if len(declared) == 0 {
		return []string{}, nil
	}
	setRecs, err := s.store.ListAgentSecrets(ctx, agentID)
	if err != nil {
		return nil, err
	}
	setNames := make(map[string]bool, len(setRecs))
	for _, r := range setRecs {
		setNames[r.Name] = true
	}
	unset := []string{}
	for _, name := range declared {
		if !setNames[name] {
			unset = append(unset, name)
		}
	}
	return unset, nil
}

func toAgentDTO(r AgentRecord) protocol.Agent {
	return protocol.Agent{
		ID:               r.ID,
		Name:             r.Name,
		ActiveDeployment: protocol.DeploymentRef{ID: r.ActiveDeployID, Version: r.ActiveVersion},
		LatestDeployment: protocol.DeploymentRef{ID: r.LatestDeployID, Version: r.LatestVersion},
		CreatedAt:        r.CreatedAt,
	}
}

func toDeploymentSummary(d DeploymentRecord) protocol.DeploymentSummary {
	return protocol.DeploymentSummary{
		ID:        d.ID,
		Agent:     d.AgentID,
		Version:   d.Version,
		Hash:      d.Hash,
		Manifest:  d.Manifest,
		CreatedAt: d.CreatedAt,
	}
}

func toDeploymentDTO(d DeploymentRecord) protocol.Deployment {
	return protocol.Deployment{
		DeploymentSummary: toDeploymentSummary(d),
		Definition:        d.Definition,
	}
}

func isValidSlug(s string) bool {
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

func canAgentByIDOrName(p protocol.Principal, perm protocol.Permission, agentID, agentName string) bool {
	return p.CanAgent(perm, agentID) || p.CanAgent(perm, agentName)
}

func canActorByAgent(p protocol.Principal, perm protocol.Permission, agentID, agentName, actorID string) bool {
	return p.CanActor(perm, agentID, actorID) || p.CanActor(perm, agentName, actorID)
}

func clampLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 200 {
		return 200
	}
	return limit
}
