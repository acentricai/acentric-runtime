package agents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const maxBundleBytes = 20 << 20 // 20 MiB

// Service manages agents, immutable deployments, and sealed agent secrets.
type Service struct {
	store     Store
	blobs     kit.BlobStore
	sealer    kit.Sealer
	inspector BundleInspector
	audit     kit.AuditRecorder
	now       func() time.Time
}

// SetAudit attaches an immutable audit recorder for deploy/agent/secret mutations.
func (s *Service) SetAudit(audit kit.AuditRecorder) { s.audit = audit }

// NewService constructs an agents Service.
func NewService(store Store, blobs kit.BlobStore, sealer kit.Sealer, inspector BundleInspector, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{
		store:     store,
		blobs:     blobs,
		sealer:    sealer,
		inspector: inspector,
		now:       now,
	}
}

// Deploy inspects, persists, and optionally activates an immutable agent deployment.
func (s *Service) Deploy(ctx context.Context, p protocol.Principal, req protocol.DeployRequest) (protocol.DeployResponse, error) {
	name := strings.TrimSpace(req.Agent)
	if !kit.IsValidSlug(name) {
		return protocol.DeployResponse{}, fmt.Errorf("%w: invalid agent name %q", kit.ErrInvalidRequest, req.Agent)
	}
	if req.Manifest.Protocol != protocol.BundleProtocolVersion {
		return protocol.DeployResponse{}, fmt.Errorf("%w: bundle protocol %d is not supported (expected %d)", kit.ErrUnsupportedProtocol, req.Manifest.Protocol, protocol.BundleProtocolVersion)
	}
	if req.Code == "" {
		return protocol.DeployResponse{}, fmt.Errorf("%w: bundle code is required", kit.ErrInvalidRequest)
	}
	if len(req.Code) > maxBundleBytes {
		return protocol.DeployResponse{}, fmt.Errorf("%w: bundle code exceeds 20 MiB limit", kit.ErrInvalidRequest)
	}

	if !checkAgentKeyAccess(p, protocol.PermAgentsDeploy) {
		return protocol.DeployResponse{}, fmt.Errorf("%w: requires agents:deploy permission", kit.ErrForbidden)
	}

	existing, err := s.store.GetAgent(ctx, name)
	if err != nil && !errors.Is(err, kit.ErrNotFound) {
		return protocol.DeployResponse{}, err
	}
	if existing != nil {
		if !kit.CanAgentByIDOrName(p, protocol.PermAgentsDeploy, existing.ID, existing.Name) {
			return protocol.DeployResponse{}, fmt.Errorf("%w: requires agents:deploy permission", kit.ErrForbidden)
		}
	} else {
		if !p.CanAgent(protocol.PermAgentsDeploy, name) {
			return protocol.DeployResponse{}, fmt.Errorf("%w: requires agents:deploy permission", kit.ErrForbidden)
		}
	}

	h := sha256.New()
	_, _ = io.WriteString(h, req.Code)
	hash := hex.EncodeToString(h.Sum(nil))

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

	def, err := s.inspector.Inspect(ctx, hash, req.Code)
	if err != nil {
		return protocol.DeployResponse{}, fmt.Errorf("%w: %v", kit.ErrInvalidAgent, err)
	}

	digest, err := s.blobs.Put(ctx, []byte(req.Code))
	if err != nil {
		return protocol.DeployResponse{}, err
	}

	depHex, err := kit.RandomHex(13)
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
		created  = true
	)
	if existing == nil {
		agtHex, err := kit.RandomHex(13)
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
			if !errors.Is(err, kit.ErrNameTaken) && !errors.Is(err, kit.ErrConflict) {
				return protocol.DeployResponse{}, err
			}
			// Another concurrent Deploy created the agent first; fall through to atomic AddDeployment.
			raced, gErr := s.store.GetAgent(ctx, name)
			if gErr != nil {
				return protocol.DeployResponse{}, gErr
			}
			if !kit.CanAgentByIDOrName(p, protocol.PermAgentsDeploy, raced.ID, raced.Name) {
				return protocol.DeployResponse{}, fmt.Errorf("%w: requires agents:deploy permission", kit.ErrForbidden)
			}
			depRec.AgentID = raced.ID
			depRec.Version = 0
			agentRec, depRec, created, err = s.store.AddDeployment(ctx, depRec, activate)
			if err != nil {
				return protocol.DeployResponse{}, err
			}
		}
	} else {
		depRec = DeploymentRecord{
			ID:         "dep_" + depHex,
			AgentID:    existing.ID,
			Hash:       hash,
			BlobDigest: digest,
			Manifest:   req.Manifest,
			Definition: def,
			CreatedAt:  nowMs,
		}
		agentRec, depRec, created, err = s.store.AddDeployment(ctx, depRec, activate)
		if err != nil {
			return protocol.DeployResponse{}, err
		}
	}

	unset, err := s.computeUnsetSecrets(ctx, agentRec.ID, depRec.Definition.Secrets)
	if err != nil {
		return protocol.DeployResponse{}, err
	}
	if created && s.audit != nil {
		s.audit.RecordAudit(ctx, p, "deployment.create", "agent", agentRec.ID, agentRec.Name, map[string]any{
			"deployment": depRec.ID,
			"version":    depRec.Version,
			"activate":   activate,
		})
	}
	return protocol.DeployResponse{
		Agent:        toAgentDTO(agentRec),
		Deployment:   toDeploymentDTO(depRec),
		Created:      created,
		UnsetSecrets: unset,
	}, nil
}

// ListAgents lists deployed agents accessible to the principal.
func (s *Service) ListAgents(ctx context.Context, p protocol.Principal, nameFilter string, limit int, cursor string) (protocol.AgentListResponse, error) {
	if p.Kind == protocol.PrincipalKey && p.Scope != nil && p.Scope.Kind == protocol.ScopeAgent {
		// Agent-scoped key can read only its own agent.
		if !slices.Contains(p.Permissions, protocol.PermAgentsRead) {
			return protocol.AgentListResponse{}, fmt.Errorf("%w: requires agents:read permission", kit.ErrForbidden)
		}
		rec, err := s.store.GetAgent(ctx, p.Scope.Agent)
		if errors.Is(err, kit.ErrNotFound) {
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
		return protocol.AgentListResponse{}, fmt.Errorf("%w: requires agents:read permission", kit.ErrForbidden)
	}
	limit = kit.ClampLimit(limit)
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
func (s *Service) GetAgent(ctx context.Context, p protocol.Principal, idOrName string) (protocol.Agent, error) {
	rec, err := s.resolveAgent(ctx, p, protocol.PermAgentsRead, idOrName)
	if err != nil {
		return protocol.Agent{}, err
	}
	return toAgentDTO(*rec), nil
}

// SetActiveVersion promotes or rolls back an agent's active deployment version.
func (s *Service) SetActiveVersion(ctx context.Context, p protocol.Principal, idOrName string, version int) (protocol.Agent, error) {
	if version <= 0 {
		return protocol.Agent{}, fmt.Errorf("%w: activeVersion must be a positive integer", kit.ErrInvalidRequest)
	}
	rec, err := s.resolveAgent(ctx, p, protocol.PermAgentsDeploy, idOrName)
	if err != nil {
		return protocol.Agent{}, err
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
func (s *Service) DeleteAgent(ctx context.Context, p protocol.Principal, idOrName string, force bool) error {
	rec, err := s.resolveAgent(ctx, p, protocol.PermAgentsDeploy, idOrName)
	if err != nil {
		return err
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
func (s *Service) ListDeployments(ctx context.Context, p protocol.Principal, idOrName string, limit int, cursor string) (protocol.DeploymentListResponse, error) {
	rec, err := s.resolveAgent(ctx, p, protocol.PermAgentsRead, idOrName)
	if err != nil {
		return protocol.DeploymentListResponse{}, err
	}
	limit = kit.ClampLimit(limit)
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
func (s *Service) GetDeployment(ctx context.Context, p protocol.Principal, idOrName, deployID string) (protocol.Deployment, error) {
	rec, err := s.resolveAgent(ctx, p, protocol.PermAgentsRead, idOrName)
	if err != nil {
		return protocol.Deployment{}, err
	}
	dep, err := s.store.GetDeployment(ctx, rec.ID, deployID)
	if err != nil {
		return protocol.Deployment{}, err
	}
	return toDeploymentDTO(*dep), nil
}

// GetDeploymentCode reads the bundled ES module source of one deployment.
func (s *Service) GetDeploymentCode(ctx context.Context, p protocol.Principal, idOrName, deployID string) (string, error) {
	rec, err := s.resolveAgent(ctx, p, protocol.PermAgentsRead, idOrName)
	if err != nil {
		return "", err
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
func (s *Service) ListSecrets(ctx context.Context, p protocol.Principal, idOrName string) (protocol.SecretListResponse, error) {
	rec, err := s.resolveAgent(ctx, p, protocol.PermAgentsRead, idOrName)
	if err != nil {
		return protocol.SecretListResponse{}, err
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
func (s *Service) SetSecret(ctx context.Context, p protocol.Principal, idOrName, name, value string) error {
	if !kit.IsValidSecretName(name) {
		return fmt.Errorf("%w: invalid secret name %q", kit.ErrInvalidRequest, name)
	}
	rec, err := s.resolveAgent(ctx, p, protocol.PermSecretsWrite, idOrName)
	if err != nil {
		return err
	}
	sealed, err := s.sealer.Seal([]byte(value))
	if err != nil {
		return err
	}
	if err := s.store.SetAgentSecret(ctx, rec.ID, kit.SealedSecretRecord{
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
func (s *Service) DeleteSecret(ctx context.Context, p protocol.Principal, idOrName, name string) error {
	rec, err := s.resolveAgent(ctx, p, protocol.PermSecretsWrite, idOrName)
	if err != nil {
		return err
	}
	if err := s.store.DeleteAgentSecret(ctx, rec.ID, name); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "agent.secret.delete", "agent", rec.ID, rec.Name, map[string]any{"secret": name})
	}
	return nil
}

// checkAgentKeyAccess rejects principals that cannot hold an agent-level permission
// before hitting persistence, preventing agent-existence probing by unauthorized keys.
func checkAgentKeyAccess(p protocol.Principal, perm protocol.Permission) bool {
	if p.Kind == protocol.PrincipalOwner {
		return true
	}
	if p.Kind != protocol.PrincipalKey || p.Scope == nil || p.Scope.Kind == protocol.ScopeActor {
		return false
	}
	return slices.Contains(p.Permissions, perm)
}

func (s *Service) resolveAgent(ctx context.Context, p protocol.Principal, perm protocol.Permission, idOrName string) (*AgentRecord, error) {
	if !checkAgentKeyAccess(p, perm) {
		return nil, fmt.Errorf("%w: requires %s permission", kit.ErrForbidden, perm)
	}
	rec, err := s.store.GetAgent(ctx, idOrName)
	if err != nil {
		if errors.Is(err, kit.ErrNotFound) && p.Kind == protocol.PrincipalKey && p.Scope != nil && p.Scope.Kind == protocol.ScopeAgent && p.Scope.Agent != idOrName {
			return nil, fmt.Errorf("%w: requires %s permission", kit.ErrForbidden, perm)
		}
		return nil, err
	}
	if !kit.CanAgentByIDOrName(p, perm, rec.ID, rec.Name) {
		return nil, fmt.Errorf("%w: requires %s permission", kit.ErrForbidden, perm)
	}
	return rec, nil
}

func (s *Service) computeUnsetSecrets(ctx context.Context, agentID string, declared []string) ([]string, error) {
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
			setNames[name] = true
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
