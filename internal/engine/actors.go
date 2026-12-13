package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// ActorService manages actor creation, updates, sealed sub-resources, lifecycle, inputs,
// messages, store KV, blobs, and whole-message SSE event subscriptions.
type ActorService struct {
	store          Store
	blobs          kit.BlobStore
	bus            kit.EventBus
	sealer         kit.Sealer
	executor       executors.Executor
	registry       *providers.Registry
	audit          kit.AuditRecorder
	now            func() time.Time
	onWake         func(actorID string)
	onBeforeDelete func(ctx context.Context, actorID string)
	// handleInput is what the agent's code makes of an input as it is sent ([ACT-010]).
	handleInput func(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, typ string, payload json.RawMessage) (json.RawMessage, error)
	settings    SearchSettings
	observing   kit.Observing

	bundleMu    sync.RWMutex
	bundleCache map[string]string
}

// SetSettings attaches the server settings actors are checked against: the fallback search.
func (s *ActorService) SetSettings(settings SearchSettings) { s.settings = settings }

// SetAudit attaches an immutable audit recorder for actor mutations.
func (s *ActorService) SetAudit(audit kit.AuditRecorder) { s.audit = audit }

// SetInputHandler registers what runs an input's handler as it is sent.
func (s *ActorService) SetInputHandler(fn func(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, typ string, payload json.RawMessage) (json.RawMessage, error)) {
	s.handleInput = fn
}

// SetWakeHook registers a callback invoked whenever a non-quiet input wakes an actor.
func (s *ActorService) SetWakeHook(fn func(actorID string)) {
	s.onWake = fn
}

// SetBeforeDeleteHook registers a callback invoked before deleting an actor so active
// turns and detached background tasks are stopped cleanly before DB rows are removed.
func (s *ActorService) SetBeforeDeleteHook(fn func(ctx context.Context, actorID string)) {
	s.onBeforeDelete = fn
}

// NewActorService constructs an ActorService.
func NewActorService(store Store, blobs kit.BlobStore, bus kit.EventBus, sealer kit.Sealer, executor executors.Executor, registry *providers.Registry, now func() time.Time) *ActorService {
	if now == nil {
		now = time.Now
	}
	return &ActorService{
		store:    store,
		blobs:    blobs,
		bus:      bus,
		sealer:   sealer,
		executor: executor,
		registry: registry,
		now:      now,
	}
}

// CreateActor creates a new durable actor in idle state (or returns existing by externalId).
func (s *ActorService) CreateActor(ctx context.Context, p protocol.Principal, agentIDOrName string, req protocol.CreateActorRequest) (protocol.CreateActorResponse, error) {
	if !checkAgentAccess(p, protocol.PermActorsWrite) {
		return protocol.CreateActorResponse{}, fmt.Errorf("%w: requires actors:write permission", kit.ErrForbidden)
	}
	agent, err := s.store.GetAgent(ctx, agentIDOrName)
	if err != nil {
		if errors.Is(err, kit.ErrNotFound) && p.Kind == protocol.PrincipalKey && p.Scope != nil && p.Scope.Kind == protocol.ScopeAgent && p.Scope.Agent != agentIDOrName {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: requires actors:write permission", kit.ErrForbidden)
		}
		return protocol.CreateActorResponse{}, err
	}
	if !kit.CanAgentByIDOrName(p, protocol.PermActorsWrite, agent.ID, agent.Name) {
		return protocol.CreateActorResponse{}, fmt.Errorf("%w: requires actors:write permission", kit.ErrForbidden)
	}

	// Idempotent externalId lookup before any side effects.
	if req.ExternalID != nil {
		ext := strings.TrimSpace(*req.ExternalID)
		if ext == "" || len(ext) > 256 {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: externalId must be 1..256 chars", kit.ErrInvalidRequest)
		}
		existing, err := s.store.GetActorByExternalID(ctx, agent.ID, ext)
		if err == nil {
			dto, err := s.toActorDTO(ctx, *existing)
			if err != nil {
				return protocol.CreateActorResponse{}, err
			}
			return protocol.CreateActorResponse{Actor: dto, Created: false}, nil
		}
		if !errors.Is(err, kit.ErrNotFound) {
			return protocol.CreateActorResponse{}, err
		}
		req.ExternalID = &ext
	}

	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if !kit.IsValidSlug(n) {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: invalid actor name %q", kit.ErrInvalidRequest, *req.Name)
		}
		req.Name = &n
	}

	// Resolve target deployment (pinned or active).
	var (
		dep    *agents.DeploymentRecord
		pinned bool
	)
	if req.Version != nil {
		dep, err = s.store.GetDeploymentByVersion(ctx, agent.ID, *req.Version)
		pinned = true
	} else {
		dep, err = s.store.GetDeployment(ctx, agent.ID, agent.ActiveDeployID)
	}
	if err != nil {
		return protocol.CreateActorResponse{}, err
	}

	if err := s.validateActorModel(dep.Definition, req.Model); err != nil {
		return protocol.CreateActorResponse{}, err
	}
	if err := s.checkWebSearch(ctx, dep.Definition, req.Model.Provider); err != nil {
		return protocol.CreateActorResponse{}, err
	}

	accounts, err := s.resolveAccountBindings(ctx, req.Accounts)
	if err != nil {
		return protocol.CreateActorResponse{}, err
	}

	// Validate machine requirement.
	var (
		machineID  *string
		machineCwd *string
		envRecs    []kit.SealedSecretRecord
	)
	nowMs := s.now().UnixMilli()
	if dep.Definition.Machine {
		if req.Machine == nil {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: machine is required for this agent", kit.ErrInvalidRequest)
		}
		mid := strings.TrimSpace(req.Machine.ID)
		cwd := strings.TrimSpace(req.Machine.Cwd)
		if mid == "" || (!strings.HasPrefix(cwd, "/") && !strings.HasPrefix(cwd, "~")) {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: machine.id and absolute/home machine.cwd are required", kit.ErrInvalidRequest)
		}
		if mid, err = s.resolveMachine(ctx, mid, agent.ID); err != nil {
			return protocol.CreateActorResponse{}, err
		}
		machineID = &mid
		machineCwd = &cwd
		for k, v := range req.Machine.Env {
			if !kit.IsValidSecretName(k) {
				return protocol.CreateActorResponse{}, fmt.Errorf("%w: invalid env variable name %q", kit.ErrInvalidRequest, k)
			}
			sealed, err := s.sealer.Seal([]byte(v))
			if err != nil {
				return protocol.CreateActorResponse{}, err
			}
			envRecs = append(envRecs, kit.SealedSecretRecord{Name: k, SealedValue: sealed, UpdatedAt: nowMs})
		}
	} else if req.Machine != nil {
		return protocol.CreateActorResponse{}, fmt.Errorf("%w: agent does not declare machine: true", kit.ErrUnsupportedFeature)
	}

	// Validate secrets against declared agent secrets.
	var secretRecs []kit.SealedSecretRecord
	for k, v := range req.Secrets {
		if !slices.Contains(dep.Definition.Secrets, k) {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: secret %q is not declared by this agent", kit.ErrInvalidRequest, k)
		}
		sealed, err := s.sealer.Seal([]byte(v))
		if err != nil {
			return protocol.CreateActorResponse{}, err
		}
		secretRecs = append(secretRecs, kit.SealedSecretRecord{Name: k, SealedValue: sealed, UpdatedAt: nowMs})
	}

	// Validate MCPs.
	var mcpRecs []ActorMCPRecord
	if len(req.MCPs) > 0 {
		if !dep.Definition.MCP {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: agent does not declare mcp: true", kit.ErrUnsupportedFeature)
		}
		for name, cfg := range req.MCPs {
			rec, err := s.buildMCPRecord(name, cfg, nowMs)
			if err != nil {
				return protocol.CreateActorResponse{}, err
			}
			mcpRecs = append(mcpRecs, rec)
		}
	}

	// Validate configuration via bundle operation (only load bundle code when needed).
	var code string
	if dep.Definition.Configuration != nil || dep.Definition.Instructions.Kind != "static" {
		code, err = s.loadDeploymentCode(ctx, dep)
		if err != nil {
			return protocol.CreateActorResponse{}, err
		}
	}
	validatedConfig, err := s.validateConfiguration(ctx, dep, code, req.Configuration)
	if err != nil {
		return protocol.CreateActorResponse{}, err
	}

	idHex, err := kit.RandomHex(13)
	if err != nil {
		return protocol.CreateActorResponse{}, err
	}
	actorRec := ActorRecord{
		ID:                "act_" + idHex,
		Name:              req.Name,
		ExternalID:        req.ExternalID,
		AgentID:           agent.ID,
		DeploymentID:      dep.ID,
		DeploymentVersion: dep.Version,
		Pinned:            pinned,
		Model:             req.Model,
		Accounts:          accounts,
		Configuration:     validatedConfig,
		MachineID:         machineID,
		MachineCwd:        machineCwd,
		Status:            protocol.ActorIdle,
		Epoch:             1,
		CreatedAt:         nowMs,
	}

	// Evaluate static or dynamic instructions.
	instr, err := s.evalInstructions(ctx, agent, dep, code, actorRec)
	if err != nil {
		return protocol.CreateActorResponse{}, err
	}
	actorRec.CachedInstructions = instr

	saved, err := s.store.CreateActor(ctx, actorRec, secretRecs, mcpRecs, envRecs)
	if err != nil {
		// Reconcile concurrent CreateActor race on the same (agent, externalId) idempotently ([ACT-004]).
		if errors.Is(err, kit.ErrConflict) && req.ExternalID != nil {
			if existing, gErr := s.store.GetActorByExternalID(ctx, agent.ID, *req.ExternalID); gErr == nil {
				dto, dErr := s.toActorDTO(ctx, *existing)
				if dErr != nil {
					return protocol.CreateActorResponse{}, dErr
				}
				return protocol.CreateActorResponse{Actor: dto, Created: false}, nil
			}
		}
		return protocol.CreateActorResponse{}, err
	}
	dto, err := s.toActorDTO(ctx, saved)
	if err != nil {
		return protocol.CreateActorResponse{}, err
	}
	return protocol.CreateActorResponse{Actor: dto, Created: true}, nil
}

// GetActor reads one actor.
func (s *ActorService) GetActor(ctx context.Context, p protocol.Principal, actorID string) (protocol.Actor, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	return s.toActorDTO(ctx, *actor)
}

// ListActors lists actors applying scope and query filters.
func (s *ActorService) ListActors(ctx context.Context, p protocol.Principal, filter ActorListFilter, limit int, cursor string) (protocol.ActorListResponse, error) {
	// Enforce permission & scope BEFORE resolving filter.AgentID to avoid agent-existence oracles.
	if p.Kind == protocol.PrincipalKey {
		if p.Scope == nil || !slices.Contains(p.Permissions, protocol.PermActorsRead) {
			return protocol.ActorListResponse{}, fmt.Errorf("%w: requires actors:read permission", kit.ErrForbidden)
		}
		switch p.Scope.Kind {
		case protocol.ScopeEngine:
			// Allowed to query all agents; resolve filter.AgentID below.
		case protocol.ScopeAgent:
			ag, err := s.store.GetAgent(ctx, p.Scope.Agent)
			if errors.Is(err, kit.ErrNotFound) {
				if filter.AgentID != "" && filter.AgentID != p.Scope.Agent {
					return protocol.ActorListResponse{}, fmt.Errorf("%w: key is scoped to agent %q", kit.ErrForbidden, p.Scope.Agent)
				}
				return protocol.ActorListResponse{Items: []protocol.Actor{}}, nil
			}
			if err != nil {
				return protocol.ActorListResponse{}, err
			}
			if filter.AgentID != "" && filter.AgentID != ag.ID && filter.AgentID != ag.Name {
				return protocol.ActorListResponse{}, fmt.Errorf("%w: key is scoped to agent %q", kit.ErrForbidden, p.Scope.Agent)
			}
			filter.AgentID = ag.ID
		case protocol.ScopeActor:
			if cursor != "" {
				return protocol.ActorListResponse{Items: []protocol.Actor{}}, nil
			}
			rec, err := s.store.GetActor(ctx, p.Scope.Actor)
			if errors.Is(err, kit.ErrNotFound) {
				return protocol.ActorListResponse{Items: []protocol.Actor{}}, nil
			}
			if err != nil {
				return protocol.ActorListResponse{}, err
			}
			if !s.matchesActorFilter(ctx, *rec, filter) {
				return protocol.ActorListResponse{Items: []protocol.Actor{}}, nil
			}
			dto, err := s.toActorDTO(ctx, *rec)
			if err != nil {
				return protocol.ActorListResponse{}, err
			}
			return protocol.ActorListResponse{Items: []protocol.Actor{dto}}, nil
		default:
			return protocol.ActorListResponse{}, fmt.Errorf("%w: unsupported key scope", kit.ErrForbidden)
		}
	} else if !p.CanEngine(protocol.PermActorsRead) {
		return protocol.ActorListResponse{}, fmt.Errorf("%w: requires actors:read permission", kit.ErrForbidden)
	}

	// Resolve agent slug filter to agent ID if provided (and not already resolved by ScopeAgent).
	if filter.AgentID != "" && !(p.Kind == protocol.PrincipalKey && p.Scope != nil && p.Scope.Kind == protocol.ScopeAgent) {
		if ag, err := s.store.GetAgent(ctx, filter.AgentID); err == nil {
			filter.AgentID = ag.ID
		} else if errors.Is(err, kit.ErrNotFound) {
			return protocol.ActorListResponse{Items: []protocol.Actor{}}, nil
		} else {
			return protocol.ActorListResponse{}, err
		}
	}

	limit = kit.ClampLimit(limit)
	recs, next, err := s.store.ListActors(ctx, filter, limit, cursor)
	if err != nil {
		return protocol.ActorListResponse{}, err
	}
	items := make([]protocol.Actor, 0, len(recs))
	for _, r := range recs {
		dto, err := s.toActorDTO(ctx, r)
		if err != nil {
			return protocol.ActorListResponse{}, err
		}
		items = append(items, dto)
	}
	return protocol.ActorListResponse{Items: items, NextCursor: next}, nil
}

// UpdateActor updates actor fields respecting the strict between-turn vs anytime mutability boundary.
func (s *ActorService) UpdateActor(ctx context.Context, p protocol.Principal, actorID string, req protocol.UpdateActorRequest) (protocol.Actor, error) {
	actor, agent, err := s.resolveActor(ctx, p, protocol.PermActorsWrite, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.Actor{}, fmt.Errorf("%w: cannot update an archived actor", kit.ErrActorArchived)
	}

	hasBetweenTurnChange := req.Name.Set || req.Model != nil || len(req.Configuration) > 0 || len(req.Version) > 0
	if hasBetweenTurnChange && actor.Status == protocol.ActorWorking {
		return protocol.Actor{}, fmt.Errorf("%w: cannot modify name, model, configuration, or version while actor is working", kit.ErrActorBusy)
	}

	updated := *actor
	updated.Accounts = cloneStringMap(actor.Accounts)

	// Anytime field: accounts merge.
	for provID, rawAcc := range req.Accounts {
		if rawAcc == nil {
			delete(updated.Accounts, provID)
			continue
		}
		resolved, err := s.resolveSingleAccount(ctx, provID, *rawAcc)
		if err != nil {
			return protocol.Actor{}, err
		}
		updated.Accounts[provID] = resolved
	}

	// Between-turn fields:
	if req.Name.Set {
		if req.Name.Value == nil {
			updated.Name = nil
		} else {
			n := strings.TrimSpace(*req.Name.Value)
			if !kit.IsValidSlug(n) {
				return protocol.Actor{}, fmt.Errorf("%w: invalid actor name %q", kit.ErrInvalidRequest, *req.Name.Value)
			}
			updated.Name = &n
		}
	}

	// Load target deployment only when a between-turn change needs it.
	var dep *agents.DeploymentRecord
	if hasBetweenTurnChange {
		if len(req.Version) > 0 {
			var verStr string
			var verInt int
			if err := json.Unmarshal(req.Version, &verStr); err == nil && verStr == "active" {
				dep, err = s.store.GetDeployment(ctx, agent.ID, agent.ActiveDeployID)
				if err != nil {
					return protocol.Actor{}, err
				}
				updated.Pinned = false
			} else if err := json.Unmarshal(req.Version, &verInt); err == nil && verInt > 0 {
				dep, err = s.store.GetDeploymentByVersion(ctx, agent.ID, verInt)
				if err != nil {
					return protocol.Actor{}, err
				}
				updated.Pinned = true
			} else {
				return protocol.Actor{}, fmt.Errorf("%w: version must be a positive integer or \"active\"", kit.ErrInvalidRequest)
			}
			updated.DeploymentID = dep.ID
			updated.DeploymentVersion = dep.Version
			updated.Behind = nil
		} else {
			dep, err = s.store.GetDeployment(ctx, agent.ID, updated.DeploymentID)
			if err != nil {
				return protocol.Actor{}, err
			}
		}

		if req.Model != nil {
			m := updated.Model
			if req.Model.Provider != nil && *req.Model.Provider != m.Provider {
				if req.Model.ID == nil || strings.TrimSpace(*req.Model.ID) == "" {
					return protocol.Actor{}, fmt.Errorf("%w: changing model.provider requires model.id", kit.ErrInvalidRequest)
				}
				m.Provider = *req.Model.Provider
			}
			if req.Model.ID != nil {
				m.ID = strings.TrimSpace(*req.Model.ID)
			}
			if req.Model.Reasoning != nil {
				m.Reasoning = *req.Model.Reasoning
				m.ReasoningMode = ""
			}
			if req.Model.ReasoningMode != nil {
				if req.Model.Reasoning != nil || *req.Model.ReasoningMode != protocol.ReasoningPersistent {
					return protocol.Actor{}, fmt.Errorf("%w: set reasoning or reasoningMode persistent", kit.ErrInvalidRequest)
				}
				m.ReasoningMode = *req.Model.ReasoningMode
				m.Reasoning = ""
			}
			updated.Model = m
		}

		if req.Model != nil || len(req.Version) > 0 {
			if err := s.validateActorModel(dep.Definition, updated.Model); err != nil {
				return protocol.Actor{}, err
			}
			if err := s.checkWebSearch(ctx, dep.Definition, updated.Model.Provider); err != nil {
				return protocol.Actor{}, err
			}
		}
		if len(req.Version) > 0 && dep.Definition.Machine && updated.MachineID == nil {
			return protocol.Actor{}, fmt.Errorf("%w: target deployment requires a machine, but this actor has none", kit.ErrInvalidRequest)
		}

		var code string
		needConfigValidate := len(req.Configuration) > 0 || len(req.Version) > 0
		if (needConfigValidate && dep.Definition.Configuration != nil) || dep.Definition.Instructions.Kind != "static" {
			code, err = s.loadDeploymentCode(ctx, dep)
			if err != nil {
				return protocol.Actor{}, err
			}
		}

		if needConfigValidate {
			var candidate map[string]any
			if len(req.Configuration) > 0 {
				if string(req.Configuration) != "null" {
					if err := json.Unmarshal(req.Configuration, &candidate); err != nil {
						return protocol.Actor{}, fmt.Errorf("%w: configuration must be a JSON object", kit.ErrInvalidConfiguration)
					}
				}
			} else {
				candidate = updated.Configuration
			}
			validatedCfg, err := s.validateConfiguration(ctx, dep, code, candidate)
			if err != nil {
				return protocol.Actor{}, err
			}
			updated.Configuration = validatedCfg
		}

		instr, err := s.evalInstructions(ctx, agent, dep, code, updated)
		if err != nil {
			return protocol.Actor{}, err
		}
		updated.CachedInstructions = instr
	}

	saved, err := s.store.UpdateActor(ctx, updated, actor.Epoch)
	if err != nil {
		return protocol.Actor{}, err
	}
	if saved.Model.Provider != actor.Model.Provider {
		// The session the provider it left kept is not gone on with: one it comes back to
		// starts afresh, with the conversation handed over as from any other provider.
		s.dropSession(actor.Model.Provider, actor.ID)
		if err := s.store.ClearSessionLog(ctx, actor.ID); err != nil {
			return protocol.Actor{}, err
		}
	}
	if err := s.changeLevel(ctx, *actor, saved); err != nil {
		return protocol.Actor{}, err
	}
	return s.toActorDTO(ctx, saved)
}

// changeLevel says a change of an actor's reasoning level in its conversation, where its
// provider can change the level from a place in a conversation on ([HAR-033]): the provider's
// message that does is put at the conversation's end, and its calls go on being sent with the
// level they were sent with, so that what the provider keeps of the conversation stays good.
//
// Nothing is said when the level is the same, when the provider takes a level only with a
// call, or when its model has not been called since the actor came to it, so that nothing is
// kept to lose. An actor that comes to a provider whose own level messages are in its
// conversation from before has the provider's message for its level put at the end, so that
// an earlier one does not set the level from where it is.
func (s *ActorService) changeLevel(ctx context.Context, before, after ActorRecord) error {
	if s.registry == nil {
		return nil
	}
	// A level is changed by a message in the conversation only on a model its provider says
	// takes one.
	var changer providers.ReasoningChanger
	if prov, ok := s.registry.Get(after.Model.Provider); ok && levelInPlace(prov, after.Model.ID) {
		changer, _ = prov.(providers.ReasoningChanger)
	}
	say := func(level protocol.Reasoning) error {
		data, err := json.Marshal(map[string]any{
			"provider": after.Model.Provider,
			"message":  changer.ReasoningChange(after.Model.ID, level),
		})
		if err != nil {
			return err
		}
		_, err = s.AppendMessage(ctx, after.ID, itemNative, data)
		return err
	}
	if before.Model.Provider != after.Model.Provider || before.Model.ReasoningMode != after.Model.ReasoningMode {
		// Its calls are sent with its own level again: what was kept is lost with the switch.
		if rec, err := s.store.GetActorReasoning(ctx, after.ID); err == nil && rec.Sent != "" {
			rec.Sent = ""
			if err := s.store.PutActorReasoning(ctx, *rec); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, kit.ErrNotFound) {
			return err
		}
		if changer == nil || after.Model.ReasoningMode != "" {
			return nil
		}
		said, err := s.hasNative(ctx, after.ID, after.Model.Provider)
		if err != nil || !said {
			return err
		}
		return say(after.Model.Reasoning)
	}
	if changer == nil || before.Model.Reasoning == after.Model.Reasoning {
		return nil
	}
	rec, err := s.store.GetActorReasoning(ctx, after.ID)
	if errors.Is(err, kit.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if rec.Provider != after.Model.Provider {
		return nil
	}
	if err := say(after.Model.Reasoning); err != nil {
		return err
	}
	if rec.Sent == "" {
		rec.Sent = before.Model.Reasoning
		return s.store.PutActorReasoning(ctx, *rec)
	}
	return nil
}

// hasNative says whether an actor's conversation holds a message of provider's own.
func (s *ActorService) hasNative(ctx context.Context, actorID, provider string) (bool, error) {
	var after int64
	for {
		page, next, err := s.store.ListMessages(ctx, actorID, after, 0, true, 1000)
		if err != nil {
			return false, err
		}
		for _, e := range page {
			if e.Role != itemNative {
				continue
			}
			var m struct {
				Provider string `json:"provider"`
			}
			if json.Unmarshal(e.Data, &m) == nil && m.Provider == provider {
				return true, nil
			}
		}
		if next == nil || len(page) == 0 {
			return false, nil
		}
		after = page[len(page)-1].Seq
	}
}

// dropSession stops the live session a provider keeps of an actor, if it keeps one.
func (s *ActorService) dropSession(provider, actorID string) {
	if s.registry == nil {
		return
	}
	if prov, ok := s.registry.Get(provider); ok {
		if keeper, ok := prov.(providers.SessionKeeper); ok {
			keeper.DropSession(actorID)
		}
	}
}

// ArchiveActor archives an idle actor.
func (s *ActorService) ArchiveActor(ctx context.Context, p protocol.Principal, actorID string) (protocol.Actor, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsWrite, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if actor.Status == protocol.ActorWorking {
		return protocol.Actor{}, fmt.Errorf("%w: cannot archive a working actor", kit.ErrActorBusy)
	}
	if actor.Status == protocol.ActorArchived {
		return s.toActorDTO(ctx, *actor)
	}
	nowMs := s.now().UnixMilli()
	updated := *actor
	updated.Status = protocol.ActorArchived
	updated.ArchivedAt = &nowMs
	saved, err := s.store.UpdateActor(ctx, updated, actor.Epoch)
	if err != nil {
		return protocol.Actor{}, err
	}
	s.publishStatus(ctx, saved)
	return s.toActorDTO(ctx, saved)
}

// UnarchiveActor returns an archived actor to idle.
func (s *ActorService) UnarchiveActor(ctx context.Context, p protocol.Principal, actorID string) (protocol.Actor, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsWrite, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if actor.Status != protocol.ActorArchived {
		return s.toActorDTO(ctx, *actor)
	}
	updated := *actor
	updated.Status = protocol.ActorIdle
	updated.ArchivedAt = nil
	saved, err := s.store.UpdateActor(ctx, updated, actor.Epoch)
	if err != nil {
		return protocol.Actor{}, err
	}
	s.publishStatus(ctx, saved)
	return s.toActorDTO(ctx, saved)
}

// DeleteActor deletes an archived actor (or active actor when force == true).
func (s *ActorService) DeleteActor(ctx context.Context, p protocol.Principal, actorID string, force bool) error {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsWrite, actorID)
	if err != nil {
		return err
	}
	if actor.Status != protocol.ActorArchived && !force {
		return fmt.Errorf("%w: actor must be archived before deletion (or pass ?force=true)", kit.ErrConflict)
	}
	descendants := s.collectDescendants(ctx, actor.ID)
	if s.onBeforeDelete != nil {
		for _, child := range descendants {
			s.onBeforeDelete(ctx, child.ID)
		}
		s.onBeforeDelete(ctx, actor.ID)
	}
	if !force {
		// Re-check archived state right before deletion to shrink TOCTOU window.
		if latest, gErr := s.store.GetActor(ctx, actor.ID); gErr == nil && latest.Status != protocol.ActorArchived {
			return fmt.Errorf("%w: actor must be archived before deletion (or pass ?force=true)", kit.ErrConflict)
		}
	}
	if err := s.store.DeleteActor(ctx, actor.ID); err != nil {
		return err
	}
	s.dropSession(actor.Model.Provider, actor.ID)
	for _, child := range descendants {
		s.dropSession(child.Model.Provider, child.ID)
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "actor.delete", "actor", actor.ID, derefStr(actor.Name), map[string]any{"force": force})
	}
	return nil
}

// --- Sealed actor sub-resources ---

func (s *ActorService) ListActorSecrets(ctx context.Context, p protocol.Principal, actorID string) (protocol.SecretListResponse, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.SecretListResponse{}, err
	}
	recs, err := s.store.ListActorSecrets(ctx, actor.ID)
	if err != nil {
		return protocol.SecretListResponse{}, err
	}
	items := make([]protocol.SecretEntry, 0, len(recs))
	for _, r := range recs {
		items = append(items, protocol.SecretEntry{Name: r.Name, UpdatedAt: r.UpdatedAt})
	}
	return protocol.SecretListResponse{Items: items}, nil
}

func (s *ActorService) SetActorSecret(ctx context.Context, p protocol.Principal, actorID, name, value string) error {
	actor, agent, err := s.resolveActor(ctx, p, protocol.PermSecretsWrite, actorID)
	if err != nil {
		return err
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	dep, err := s.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return err
	}
	if !slices.Contains(dep.Definition.Secrets, name) {
		return fmt.Errorf("%w: secret %q is not declared by this agent", kit.ErrInvalidRequest, name)
	}
	sealed, err := s.sealer.Seal([]byte(value))
	if err != nil {
		return err
	}
	if err := s.store.SetActorSecret(ctx, actor.ID, kit.SealedSecretRecord{Name: name, SealedValue: sealed, UpdatedAt: s.now().UnixMilli()}); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "actor.secret.set", "actor", actor.ID, derefStr(actor.Name), map[string]any{"secret": name})
	}
	return nil
}

func (s *ActorService) DeleteActorSecret(ctx context.Context, p protocol.Principal, actorID, name string) error {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermSecretsWrite, actorID)
	if err != nil {
		return err
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	if err := s.store.DeleteActorSecret(ctx, actor.ID, name); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "actor.secret.delete", "actor", actor.ID, derefStr(actor.Name), map[string]any{"secret": name})
	}
	return nil
}

// ResolveSecret resolves `actor secret ?? agent secret` for runtime execution (unsealed).
func (s *ActorService) ResolveSecret(ctx context.Context, actorID, name string) (string, bool, error) {
	actor, err := s.store.GetActor(ctx, actorID)
	if err != nil {
		return "", false, err
	}
	if sec, err := s.store.GetActorSecret(ctx, actor.ID, name); err == nil {
		raw, err := s.sealer.Open(sec.SealedValue)
		if err != nil {
			return "", false, err
		}
		return string(raw), true, nil
	} else if !errors.Is(err, kit.ErrNotFound) {
		return "", false, err
	}
	if sec, err := s.store.GetAgentSecret(ctx, actor.AgentID, name); err == nil {
		raw, err := s.sealer.Open(sec.SealedValue)
		if err != nil {
			return "", false, err
		}
		return string(raw), true, nil
	} else if !errors.Is(err, kit.ErrNotFound) {
		return "", false, err
	}
	return "", false, nil
}

func (s *ActorService) ListActorMCPs(ctx context.Context, p protocol.Principal, actorID string) (protocol.ActorMCPListResponse, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.ActorMCPListResponse{}, err
	}
	recs, err := s.store.ListActorMCPs(ctx, actor.ID)
	if err != nil {
		return protocol.ActorMCPListResponse{}, err
	}
	items := make([]protocol.ActorMCP, 0, len(recs))
	for _, r := range recs {
		items = append(items, toMCPDTO(r))
	}
	return protocol.ActorMCPListResponse{Items: items}, nil
}

func (s *ActorService) UpsertActorMCP(ctx context.Context, p protocol.Principal, actorID, name string, req protocol.UpsertMCPRequest) (protocol.ActorMCP, error) {
	actor, agent, err := s.resolveActor(ctx, p, protocol.PermActorsWrite, actorID)
	if err != nil {
		return protocol.ActorMCP{}, err
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.ActorMCP{}, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	dep, err := s.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return protocol.ActorMCP{}, err
	}
	if !dep.Definition.MCP {
		return protocol.ActorMCP{}, fmt.Errorf("%w: agent does not declare mcp: true", kit.ErrUnsupportedFeature)
	}
	rec, err := s.buildMCPRecord(name, req, s.now().UnixMilli())
	if err != nil {
		return protocol.ActorMCP{}, err
	}
	if err := s.store.UpsertActorMCP(ctx, actor.ID, rec); err != nil {
		return protocol.ActorMCP{}, err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "actor.mcp.set", "actor", actor.ID, derefStr(actor.Name), map[string]any{"mcp": name, "url": rec.URL})
	}
	desc := ""
	if rec.Description != nil && *rec.Description != "" {
		desc = ": " + *rec.Description
	}
	hint := "Use searchTools() / listServers() to discover its tools."
	if dep.Definition.Machine {
		hint = "Use `tools servers` / `tools search <q>` to discover its tools."
	}
	_ = s.enqueueQuietNotice(ctx, actor.ID, fmt.Sprintf("MCP server %q attached%s. %s", name, desc, hint))
	return toMCPDTO(rec), nil
}

func (s *ActorService) DeleteActorMCP(ctx context.Context, p protocol.Principal, actorID, name string) error {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsWrite, actorID)
	if err != nil {
		return err
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	if err := s.store.DeleteActorMCP(ctx, actor.ID, name); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "actor.mcp.delete", "actor", actor.ID, derefStr(actor.Name), map[string]any{"mcp": name})
	}
	_ = s.enqueueQuietNotice(ctx, actor.ID, fmt.Sprintf("MCP server %q removed.", name))
	return nil
}

func (s *ActorService) enqueueQuietNotice(ctx context.Context, actorID, text string) error {
	idHex, err := kit.RandomHex(13)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{"text": text, "quiet": true})
	_, _, err = s.store.CreateActorInput(ctx, ActorInputRecord{
		ID:        "inp_" + idHex,
		ActorID:   actorID,
		Type:      "notice",
		Payload:   payload,
		Status:    "quiet",
		CreatedAt: s.now().UnixMilli(),
	})
	return err
}

func (s *ActorService) SetActorEnv(ctx context.Context, p protocol.Principal, actorID, name, value string) error {
	if !kit.IsValidSecretName(name) {
		return fmt.Errorf("%w: invalid env variable name %q", kit.ErrInvalidRequest, name)
	}
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsWrite, actorID)
	if err != nil {
		return err
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	if actor.MachineID == nil {
		return fmt.Errorf("%w: actor has no machine attached", kit.ErrUnsupportedFeature)
	}
	sealed, err := s.sealer.Seal([]byte(value))
	if err != nil {
		return err
	}
	if err := s.store.SetActorEnv(ctx, actor.ID, kit.SealedSecretRecord{Name: name, SealedValue: sealed, UpdatedAt: s.now().UnixMilli()}); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "actor.env.set", "actor", actor.ID, derefStr(actor.Name), map[string]any{"env": name})
	}
	return nil
}

func (s *ActorService) DeleteActorEnv(ctx context.Context, p protocol.Principal, actorID, name string) error {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsWrite, actorID)
	if err != nil {
		return err
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	if err := s.store.DeleteActorEnv(ctx, actor.ID, name); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "actor.env.delete", "actor", actor.ID, derefStr(actor.Name), map[string]any{"env": name})
	}
	return nil
}

// SetObserver gives the engine what it tells of its turns and tool calls ([SRV-038]).
func (s *ActorService) SetObserver(o kit.Observer) {
	s.observing.Set(o)
}

// --- Internal helpers ---

func checkAgentAccess(p protocol.Principal, perm protocol.Permission) bool {
	if p.Kind == protocol.PrincipalOwner {
		return true
	}
	if p.Kind != protocol.PrincipalKey || p.Scope == nil || p.Scope.Kind == protocol.ScopeActor {
		return false
	}
	return slices.Contains(p.Permissions, perm)
}

func checkActorKeyAccess(p protocol.Principal, perm protocol.Permission, actorID string) bool {
	if p.Kind == protocol.PrincipalOwner {
		return true
	}
	if p.Kind != protocol.PrincipalKey || p.Scope == nil || !slices.Contains(p.Permissions, perm) {
		return false
	}
	switch p.Scope.Kind {
	case protocol.ScopeEngine, protocol.ScopeAgent:
		return true
	case protocol.ScopeActor:
		return actorID == "" || p.Scope.Actor == actorID
	default:
		return false
	}
}

func (s *ActorService) resolveActor(ctx context.Context, p protocol.Principal, perm protocol.Permission, actorID string) (*ActorRecord, *agents.AgentRecord, error) {
	if !checkActorKeyAccess(p, perm, actorID) {
		return nil, nil, fmt.Errorf("%w: requires %s permission", kit.ErrForbidden, perm)
	}
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return nil, nil, err
	}
	if !kit.CanActorByAgent(p, perm, agent.ID, agent.Name, actor.ID) {
		return nil, nil, fmt.Errorf("%w: requires %s permission", kit.ErrForbidden, perm)
	}
	return actor, agent, nil
}

func (s *ActorService) matchesActorFilter(ctx context.Context, rec ActorRecord, filter ActorListFilter) bool {
	if filter.AgentID != "" && rec.AgentID != filter.AgentID {
		ag, err := s.store.GetAgent(ctx, rec.AgentID)
		if err != nil || ag.Name != filter.AgentID {
			return false
		}
	}
	if filter.Provider != "" && rec.Model.Provider != filter.Provider {
		return false
	}
	if filter.Status != "" && string(rec.Status) != filter.Status {
		return false
	}
	if filter.Name != "" && (rec.Name == nil || *rec.Name != filter.Name) {
		return false
	}
	if filter.ExternalID != "" && (rec.ExternalID == nil || *rec.ExternalID != filter.ExternalID) {
		return false
	}
	if filter.ParentID != "" && (rec.ParentID == nil || *rec.ParentID != filter.ParentID) {
		return false
	}
	return true
}

func (s *ActorService) collectDescendants(ctx context.Context, rootID string) []ActorRecord {
	seen := map[string]bool{rootID: true}
	queue := []string{rootID}
	var out []ActorRecord
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		cursor := ""
		for {
			children, next, err := s.store.ListActors(ctx, ActorListFilter{ParentID: parent}, 200, cursor)
			if err != nil {
				break
			}
			for _, c := range children {
				if !seen[c.ID] {
					seen[c.ID] = true
					out = append(out, c)
					queue = append(queue, c.ID)
				}
			}
			if next == nil || *next == "" {
				break
			}
			cursor = *next
		}
	}
	return out
}

func (s *ActorService) loadActorAndAgent(ctx context.Context, actorID string) (*ActorRecord, *agents.AgentRecord, error) {
	actor, err := s.store.GetActor(ctx, actorID)
	if err != nil {
		return nil, nil, err
	}
	agent, err := s.store.GetAgent(ctx, actor.AgentID)
	if err != nil {
		return nil, nil, err
	}
	return actor, agent, nil
}

const maxCachedBundles = 64

func (s *ActorService) loadDeploymentCode(ctx context.Context, dep *agents.DeploymentRecord) (string, error) {
	if dep.BlobDigest != "" {
		s.bundleMu.RLock()
		cached, ok := s.bundleCache[dep.BlobDigest]
		s.bundleMu.RUnlock()
		if ok {
			return cached, nil
		}
	}
	raw, err := s.blobs.Get(ctx, dep.BlobDigest)
	if err != nil {
		return "", err
	}
	code := string(raw)
	if dep.BlobDigest != "" {
		s.bundleMu.Lock()
		if s.bundleCache == nil {
			s.bundleCache = make(map[string]string, 8)
		} else if len(s.bundleCache) >= maxCachedBundles {
			clear(s.bundleCache)
		}
		s.bundleCache[dep.BlobDigest] = code
		s.bundleMu.Unlock()
	}
	return code, nil
}

func (s *ActorService) validateActorModel(def protocol.AgentDefinition, m protocol.ActorModel) error {
	if strings.TrimSpace(m.Provider) == "" || strings.TrimSpace(m.ID) == "" {
		return fmt.Errorf("%w: model.provider and model.id are required", kit.ErrInvalidRequest)
	}
	switch m.Reasoning {
	case "":
		if m.ReasoningMode != protocol.ReasoningPersistent {
			return fmt.Errorf("%w: choose a reasoning level or persistent reasoning", kit.ErrInvalidRequest)
		}
	case protocol.ReasoningLow, protocol.ReasoningMedium, protocol.ReasoningHigh, protocol.ReasoningXHigh, protocol.ReasoningMax:
		if m.ReasoningMode != "" {
			return fmt.Errorf("%w: cannot combine reasoning and reasoningMode", kit.ErrInvalidRequest)
		}
	default:
		return fmt.Errorf("%w: invalid reasoning level %q", kit.ErrInvalidRequest, m.Reasoning)
	}
	declared := false
	for _, p := range def.Providers {
		if p.ID == m.Provider {
			declared = true
			break
		}
	}
	if !declared {
		return fmt.Errorf("%w: provider %q is not declared by this agent", kit.ErrInvalidRequest, m.Provider)
	}
	if s.registry != nil {
		if prov, ok := s.registry.Get(m.Provider); ok {
			model, ok := prov.Describe().Model(m.ID)
			if !ok {
				return fmt.Errorf("%w: %q is not one of %s's models", kit.ErrInvalidRequest, m.ID, m.Provider)
			}
			if m.ReasoningMode == "" || model.Reasoning.Persistent {
				return nil
			}
		}
	}
	if m.ReasoningMode != "" {
		return fmt.Errorf("%w: %s/%s does not support persistent reasoning", kit.ErrInvalidRequest, m.Provider, m.ID)
	}
	return nil
}

// levelInPlace says whether a provider's model has its level changed by a message in its
// conversation.
func levelInPlace(prov providers.ModelProvider, model string) bool {
	m, ok := prov.Describe().Model(model)
	return ok && m.Reasoning.LevelInPlace
}

// checkWebSearch refuses an actor of an agent that searches the web on a provider with no search
// of its own, when the server has no search to fall back on ([ACT-016]).
func (s *ActorService) checkWebSearch(ctx context.Context, def protocol.AgentDefinition, providerID string) error {
	if !def.WebSearch {
		return nil
	}
	if s.registry != nil {
		if prov, ok := s.registry.Get(providerID); ok && prov.Describe().WebSearch {
			return nil
		}
	}
	if s.settings != nil {
		_, _, ok, err := s.settings.ResolveSearch(ctx)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return fmt.Errorf("%w: the agent searches the web, and %s has no search of its own: a fallback search provider is to be set first (PUT /v1/settings/search)", kit.ErrUnavailable, providerID)
}

// resolveMachine is the ID of the machine named by its ID or its name ([ACT-015]).
// resolveMachine is the machine an actor of the agent is created on, by ID or name: whoever
// creates it, the machine says for which agents it is (machines/engine.md).
func (s *ActorService) resolveMachine(ctx context.Context, idOrName, agentID string) (string, error) {
	m, err := s.store.GetMachine(ctx, idOrName)
	if errors.Is(err, kit.ErrNotFound) {
		return "", fmt.Errorf("%w: there is no machine %s", kit.ErrNotFound, idOrName)
	}
	if err != nil {
		return "", err
	}
	if !m.Agents.Allows(agentID) {
		return "", fmt.Errorf("%w: the machine %s is not for the agent %s: whoever keeps the machines says which agents work on it", kit.ErrInvalidRequest, m.Name, agentID)
	}
	return m.ID, nil
}

func (s *ActorService) resolveAccountBindings(ctx context.Context, raw map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(raw))
	for provID, ref := range raw {
		resolved, err := s.resolveSingleAccount(ctx, provID, ref)
		if err != nil {
			return nil, err
		}
		out[provID] = resolved
	}
	return out, nil
}

func (s *ActorService) resolveSingleAccount(ctx context.Context, provID, ref string) (string, error) {
	acc, err := s.store.GetAccount(ctx, ref)
	if errors.Is(err, kit.ErrNotFound) {
		acc, err = s.store.GetAccountByName(ctx, ref)
	}
	if err != nil {
		if errors.Is(err, kit.ErrNotFound) {
			return "", fmt.Errorf("%w: account %q not found", kit.ErrNotFound, ref)
		}
		return "", err
	}
	if acc.Provider != provID {
		return "", fmt.Errorf("%w: account %q belongs to provider %q, not %q", kit.ErrInvalidRequest, ref, acc.Provider, provID)
	}
	return acc.ID, nil
}

func (s *ActorService) validateConfiguration(ctx context.Context, dep *agents.DeploymentRecord, code string, raw map[string]any) (map[string]any, error) {
	if dep.Definition.Configuration == nil {
		if len(raw) > 0 {
			return nil, fmt.Errorf("%w: agent declares no configuration schema", kit.ErrInvalidConfiguration)
		}
		return nil, nil
	}
	valJSON := json.RawMessage("null")
	if raw != nil {
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", kit.ErrInvalidConfiguration, err)
		}
		valJSON = b
	}
	outcome, err := s.executor.Call(ctx, executors.BundleCallParams{
		Key:  dep.Hash,
		Code: code,
		Op:   protocol.BundleOp{Op: protocol.BundleOpConfigValidate, Value: valJSON},
	})
	if err != nil {
		return nil, err
	}
	if !outcome.OK {
		msg := "invalid configuration"
		if len(outcome.Issues) > 0 {
			msg = outcome.Issues[0].Message
		} else if outcome.Error != nil {
			msg = outcome.Error.Message
		}
		return nil, fmt.Errorf("%w: %s", kit.ErrInvalidConfiguration, msg)
	}
	if len(outcome.Value) == 0 || string(outcome.Value) == "null" {
		return nil, nil
	}
	var out map[string]any
	if err := json.Unmarshal(outcome.Value, &out); err != nil {
		return nil, fmt.Errorf("%w: validated configuration must be a JSON object", kit.ErrInvalidConfiguration)
	}
	return out, nil
}

func (s *ActorService) evalInstructions(ctx context.Context, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code string, actor ActorRecord) (string, error) {
	if dep.Definition.Instructions.Kind == "static" {
		return dep.Definition.Instructions.Text, nil
	}
	var mach *protocol.BundleMachineRef
	if actor.MachineID != nil && actor.MachineCwd != nil {
		mach = &protocol.BundleMachineRef{ID: *actor.MachineID, Cwd: *actor.MachineCwd}
	}
	bctx := protocol.BundleContext{
		Agent: protocol.BundleAgentRef{ID: agent.ID, Name: agent.Name},
		Actor: protocol.BundleActorRef{ID: actor.ID, Name: actor.Name, ExternalID: actor.ExternalID},
		Model: protocol.BundleModelRef{
			Provider:      actor.Model.Provider,
			ID:            actor.Model.ID,
			Reasoning:     actor.Model.Reasoning,
			ReasoningMode: actor.Model.ReasoningMode,
		},
		Configuration: actor.Configuration,
		Machine:       mach,
	}
	outcome, err := s.executor.Call(ctx, executors.BundleCallParams{
		Key:     dep.Hash,
		Code:    code,
		Op:      protocol.BundleOp{Op: protocol.BundleOpInstructionsMake},
		Context: bctx,
	})
	if err != nil {
		return "", err
	}
	if !outcome.OK {
		msg := "instructions function failed"
		if outcome.Error != nil {
			msg = outcome.Error.Message
		}
		return "", fmt.Errorf("%w: %s", kit.ErrInvalidAgent, msg)
	}
	var text string
	if err := json.Unmarshal(outcome.Value, &text); err != nil {
		return "", fmt.Errorf("%w: instructions must return a string", kit.ErrInvalidAgent)
	}
	return text, nil
}

func (s *ActorService) buildMCPRecord(name string, req protocol.UpsertMCPRequest, nowMs int64) (ActorMCPRecord, error) {
	if !kit.IsValidMCPName(name) {
		return ActorMCPRecord{}, fmt.Errorf("%w: invalid MCP name %q", kit.ErrInvalidRequest, name)
	}
	parsed, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ActorMCPRecord{}, fmt.Errorf("%w: MCP url must be http:// or https://", kit.ErrInvalidRequest)
	}
	names := make([]string, 0, len(req.Headers))
	for k := range req.Headers {
		names = append(names, k)
	}
	sort.Strings(names)

	var sealedHeaders []byte
	if len(req.Headers) > 0 {
		raw, err := json.Marshal(req.Headers)
		if err != nil {
			return ActorMCPRecord{}, err
		}
		sealedHeaders, err = s.sealer.Seal(raw)
		if err != nil {
			return ActorMCPRecord{}, err
		}
	}
	return ActorMCPRecord{
		Name:          name,
		URL:           strings.TrimSpace(req.URL),
		Description:   req.Description,
		HeaderNames:   names,
		SealedHeaders: sealedHeaders,
		UpdatedAt:     nowMs,
	}, nil
}

func (s *ActorService) toActorDTO(ctx context.Context, r ActorRecord) (protocol.Actor, error) {
	secRecs, err := s.store.ListActorSecrets(ctx, r.ID)
	if err != nil {
		return protocol.Actor{}, err
	}
	secNames := make([]string, 0, len(secRecs))
	for _, sr := range secRecs {
		secNames = append(secNames, sr.Name)
	}

	mcpRecs, err := s.store.ListActorMCPs(ctx, r.ID)
	if err != nil {
		return protocol.Actor{}, err
	}
	mcps := make([]protocol.ActorMCP, 0, len(mcpRecs))
	for _, mr := range mcpRecs {
		mcps = append(mcps, toMCPDTO(mr))
	}

	var mach *protocol.ActorMachine
	if r.MachineID != nil && r.MachineCwd != nil {
		envRecs, err := s.store.ListActorEnv(ctx, r.ID)
		if err != nil {
			return protocol.Actor{}, err
		}
		envNames := make([]string, 0, len(envRecs))
		for _, er := range envRecs {
			envNames = append(envNames, er.Name)
		}
		mach = &protocol.ActorMachine{
			ID:  *r.MachineID,
			Cwd: *r.MachineCwd,
			Env: envNames,
		}
	}

	var parent *protocol.ActorParent
	if r.ParentID != nil {
		pName := ""
		if r.ParentName != nil {
			pName = *r.ParentName
		}
		parent = &protocol.ActorParent{ID: *r.ParentID, Name: pName}
	}

	pending, err := s.store.CountPendingInputs(ctx, r.ID)
	if err != nil {
		return protocol.Actor{}, err
	}

	accounts := r.Accounts
	if accounts == nil {
		accounts = map[string]string{}
	}

	return protocol.Actor{
		ID:            r.ID,
		Name:          r.Name,
		ExternalID:    r.ExternalID,
		Agent:         r.AgentID,
		Deployment:    protocol.DeploymentRef{ID: r.DeploymentID, Version: r.DeploymentVersion},
		Pinned:        r.Pinned,
		Behind:        r.Behind,
		Model:         r.Model,
		Accounts:      accounts,
		Configuration: r.Configuration,
		Machine:       mach,
		Secrets:       secNames,
		MCPs:          mcps,
		Parent:        parent,
		Status:        r.Status,
		LastTurn:      r.LastTurn,
		PendingInputs: pending,
		CreatedAt:     r.CreatedAt,
		ArchivedAt:    r.ArchivedAt,
	}, nil
}

func (s *ActorService) publishStatus(ctx context.Context, actor ActorRecord) {
	pending, _ := s.store.CountPendingInputs(ctx, actor.ID)
	s.publishEvent(ctx, actor.ID, protocol.ActorEvent{
		Type:          "status",
		Status:        actor.Status,
		LastTurn:      actor.LastTurn,
		PendingInputs: pending,
	})
}

func (s *ActorService) publishEvent(ctx context.Context, actorID string, ev protocol.ActorEvent) {
	if s.bus == nil {
		return
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	_ = s.bus.Publish(ctx, actorTopic(actorID), raw)
}

func actorTopic(actorID string) string { return "actor:" + actorID }

func toMCPDTO(r ActorMCPRecord) protocol.ActorMCP {
	headers := r.HeaderNames
	if headers == nil {
		headers = []string{}
	}
	return protocol.ActorMCP{
		Name:        r.Name,
		URL:         r.URL,
		Description: r.Description,
		Headers:     headers,
		UpdatedAt:   r.UpdatedAt,
	}
}

func toInputDTO(r ActorInputRecord) protocol.ActorInput {
	return protocol.ActorInput{
		ID:          r.ID,
		Actor:       r.ActorID,
		Type:        r.Type,
		Payload:     json.RawMessage(r.Payload),
		ExternalID:  r.ExternalID,
		Status:      r.Status,
		CreatedAt:   r.CreatedAt,
		DeliveredAt: r.DeliveredAt,
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
