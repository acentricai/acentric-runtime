package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// ActorService manages actor creation, updates, sealed sub-resources, lifecycle, inputs,
// messages, store KV, blobs, and whole-message SSE event subscriptions.
type ActorService struct {
	store    Store
	blobs    BlobStore
	bus      EventBus
	sealer   Sealer
	executor Executor
	registry *ProviderRegistry
	audit    AuditRecorder
	now      func() time.Time
	onWake   func(actorID string)
	// handleInput is what the agent's code makes of an input as it is sent ([ACT-010]).
	handleInput func(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, typ string, payload json.RawMessage) (json.RawMessage, error)
	settings    *SettingsService
	observing   observing
}

// SetSettings attaches the server settings actors are checked against: the fallback search.
func (s *ActorService) SetSettings(settings *SettingsService) { s.settings = settings }

// SetAudit attaches an immutable audit recorder for actor mutations.
func (s *ActorService) SetAudit(audit AuditRecorder) { s.audit = audit }

// SetInputHandler registers what runs an input's handler as it is sent.
func (s *ActorService) SetInputHandler(fn func(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, typ string, payload json.RawMessage) (json.RawMessage, error)) {
	s.handleInput = fn
}

// SetWakeHook registers a callback invoked whenever a non-quiet input wakes an actor.
func (s *ActorService) SetWakeHook(fn func(actorID string)) {
	s.onWake = fn
}

// NewActorService constructs an ActorService.
func NewActorService(store Store, blobs BlobStore, bus EventBus, sealer Sealer, executor Executor, registry *ProviderRegistry, now func() time.Time) *ActorService {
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
	agent, err := s.store.GetAgent(ctx, agentIDOrName)
	if err != nil {
		return protocol.CreateActorResponse{}, err
	}
	if !canAgentByIDOrName(p, protocol.PermActorsWrite, agent.ID, agent.Name) {
		return protocol.CreateActorResponse{}, fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
	}

	// Idempotent externalId lookup before any side effects.
	if req.ExternalID != nil {
		ext := strings.TrimSpace(*req.ExternalID)
		if ext == "" || len(ext) > 256 {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: externalId must be 1..256 chars", ErrInvalidRequest)
		}
		existing, err := s.store.GetActorByExternalID(ctx, agent.ID, ext)
		if err == nil {
			dto, err := s.toActorDTO(ctx, *existing)
			if err != nil {
				return protocol.CreateActorResponse{}, err
			}
			return protocol.CreateActorResponse{Actor: dto, Created: false}, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return protocol.CreateActorResponse{}, err
		}
		req.ExternalID = &ext
	}

	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if !isValidSlug(n) {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: invalid actor name %q", ErrInvalidRequest, *req.Name)
		}
		req.Name = &n
	}

	// Resolve target deployment (pinned or active).
	var (
		dep    *DeploymentRecord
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
		envRecs    []SealedSecretRecord
	)
	nowMs := s.now().UnixMilli()
	if dep.Definition.Machine {
		if req.Machine == nil {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: machine is required for this agent", ErrInvalidRequest)
		}
		mid := strings.TrimSpace(req.Machine.ID)
		cwd := strings.TrimSpace(req.Machine.Cwd)
		if mid == "" || (!strings.HasPrefix(cwd, "/") && !strings.HasPrefix(cwd, "~")) {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: machine.id and absolute/home machine.cwd are required", ErrInvalidRequest)
		}
		if mid, err = s.resolveMachine(ctx, mid, agent.ID); err != nil {
			return protocol.CreateActorResponse{}, err
		}
		machineID = &mid
		machineCwd = &cwd
		for k, v := range req.Machine.Env {
			if !secretNameRe.MatchString(k) {
				return protocol.CreateActorResponse{}, fmt.Errorf("%w: invalid env variable name %q", ErrInvalidRequest, k)
			}
			sealed, err := s.sealer.Seal([]byte(v))
			if err != nil {
				return protocol.CreateActorResponse{}, err
			}
			envRecs = append(envRecs, SealedSecretRecord{Name: k, SealedValue: sealed, UpdatedAt: nowMs})
		}
	} else if req.Machine != nil {
		return protocol.CreateActorResponse{}, fmt.Errorf("%w: agent does not declare machine: true", ErrUnsupportedFeature)
	}

	// Validate secrets against declared agent secrets.
	var secretRecs []SealedSecretRecord
	for k, v := range req.Secrets {
		if !slices.Contains(dep.Definition.Secrets, k) {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: secret %q is not declared by this agent", ErrInvalidRequest, k)
		}
		sealed, err := s.sealer.Seal([]byte(v))
		if err != nil {
			return protocol.CreateActorResponse{}, err
		}
		secretRecs = append(secretRecs, SealedSecretRecord{Name: k, SealedValue: sealed, UpdatedAt: nowMs})
	}

	// Validate MCPs.
	var mcpRecs []ActorMCPRecord
	if len(req.MCPs) > 0 {
		if !dep.Definition.MCP {
			return protocol.CreateActorResponse{}, fmt.Errorf("%w: agent does not declare mcp: true", ErrUnsupportedFeature)
		}
		for name, cfg := range req.MCPs {
			rec, err := s.buildMCPRecord(name, cfg, nowMs)
			if err != nil {
				return protocol.CreateActorResponse{}, err
			}
			mcpRecs = append(mcpRecs, rec)
		}
	}

	// Validate configuration via bundle operation.
	code, err := s.loadDeploymentCode(ctx, dep)
	if err != nil {
		return protocol.CreateActorResponse{}, err
	}
	validatedConfig, err := s.validateConfiguration(ctx, dep, code, req.Configuration)
	if err != nil {
		return protocol.CreateActorResponse{}, err
	}

	idHex, err := randomHex(13)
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
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.Actor{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}
	return s.toActorDTO(ctx, *actor)
}

// ListActors lists actors applying scope and query filters.
func (s *ActorService) ListActors(ctx context.Context, p protocol.Principal, filter ActorListFilter, limit int, cursor string) (protocol.ActorListResponse, error) {
	// Resolve agent slug filter to agent ID if provided.
	if filter.AgentID != "" {
		if ag, err := s.store.GetAgent(ctx, filter.AgentID); err == nil {
			filter.AgentID = ag.ID
		} else if errors.Is(err, ErrNotFound) {
			return protocol.ActorListResponse{Items: []protocol.Actor{}}, nil
		} else {
			return protocol.ActorListResponse{}, err
		}
	}

	// Enforce scope visibility.
	if p.Kind == protocol.PrincipalKey && p.Scope != nil {
		if !slices.Contains(p.Permissions, protocol.PermActorsRead) {
			return protocol.ActorListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
		}
		switch p.Scope.Kind {
		case protocol.ScopeAgent:
			ag, err := s.store.GetAgent(ctx, p.Scope.Agent)
			if errors.Is(err, ErrNotFound) {
				return protocol.ActorListResponse{Items: []protocol.Actor{}}, nil
			}
			if err != nil {
				return protocol.ActorListResponse{}, err
			}
			if filter.AgentID != "" && filter.AgentID != ag.ID {
				return protocol.ActorListResponse{}, fmt.Errorf("%w: key is scoped to agent %q", ErrForbidden, p.Scope.Agent)
			}
			filter.AgentID = ag.ID
		case protocol.ScopeActor:
			rec, err := s.store.GetActor(ctx, p.Scope.Actor)
			if errors.Is(err, ErrNotFound) {
				return protocol.ActorListResponse{Items: []protocol.Actor{}}, nil
			}
			if err != nil {
				return protocol.ActorListResponse{}, err
			}
			dto, err := s.toActorDTO(ctx, *rec)
			if err != nil {
				return protocol.ActorListResponse{}, err
			}
			return protocol.ActorListResponse{Items: []protocol.Actor{dto}}, nil
		}
	} else if !p.CanEngine(protocol.PermActorsRead) {
		return protocol.ActorListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}

	limit = clampLimit(limit)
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
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsWrite, agent.ID, agent.Name, actor.ID) {
		return protocol.Actor{}, fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.Actor{}, fmt.Errorf("%w: cannot update an archived actor", ErrActorArchived)
	}

	hasBetweenTurnChange := req.Name.Set || req.Model != nil || len(req.Configuration) > 0 || len(req.Version) > 0
	if hasBetweenTurnChange && actor.Status == protocol.ActorWorking {
		return protocol.Actor{}, fmt.Errorf("%w: cannot modify name, model, configuration, or version while actor is working", ErrActorBusy)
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
			if !isValidSlug(n) {
				return protocol.Actor{}, fmt.Errorf("%w: invalid actor name %q", ErrInvalidRequest, *req.Name.Value)
			}
			updated.Name = &n
		}
	}

	// Resolve target deployment if version changed.
	dep, err := s.store.GetDeployment(ctx, agent.ID, updated.DeploymentID)
	if err != nil {
		return protocol.Actor{}, err
	}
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
			return protocol.Actor{}, fmt.Errorf("%w: version must be a positive integer or \"active\"", ErrInvalidRequest)
		}
		updated.DeploymentID = dep.ID
		updated.DeploymentVersion = dep.Version
		updated.Behind = nil
	}

	if req.Model != nil {
		m := updated.Model
		if req.Model.Provider != nil && *req.Model.Provider != m.Provider {
			if req.Model.ID == nil || strings.TrimSpace(*req.Model.ID) == "" {
				return protocol.Actor{}, fmt.Errorf("%w: changing model.provider requires model.id", ErrInvalidRequest)
			}
			m.Provider = *req.Model.Provider
		}
		if req.Model.ID != nil {
			m.ID = strings.TrimSpace(*req.Model.ID)
		}
		if req.Model.Reasoning != nil {
			m.Reasoning = *req.Model.Reasoning
		}
		if err := s.validateActorModel(dep.Definition, m); err != nil {
			return protocol.Actor{}, err
		}
		if err := s.checkWebSearch(ctx, dep.Definition, m.Provider); err != nil {
			return protocol.Actor{}, err
		}
		updated.Model = m
	}

	if len(req.Configuration) > 0 || len(req.Version) > 0 {
		var candidate map[string]any
		if len(req.Configuration) > 0 {
			if string(req.Configuration) != "null" {
				if err := json.Unmarshal(req.Configuration, &candidate); err != nil {
					return protocol.Actor{}, fmt.Errorf("%w: configuration must be a JSON object", ErrInvalidConfiguration)
				}
			}
		} else {
			candidate = updated.Configuration
		}
		code, err := s.loadDeploymentCode(ctx, dep)
		if err != nil {
			return protocol.Actor{}, err
		}
		validatedCfg, err := s.validateConfiguration(ctx, dep, code, candidate)
		if err != nil {
			return protocol.Actor{}, err
		}
		updated.Configuration = validatedCfg
	}

	if hasBetweenTurnChange {
		code, err := s.loadDeploymentCode(ctx, dep)
		if err != nil {
			return protocol.Actor{}, err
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
	var changer ReasoningChanger
	if prov, ok := s.registry.Get(after.Model.Provider); ok && levelInPlace(prov, after.Model.ID) {
		changer, _ = prov.(ReasoningChanger)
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
	if before.Model.Provider != after.Model.Provider {
		// Its calls are sent with its own level again: what was kept is lost with the switch.
		if rec, err := s.store.GetActorReasoning(ctx, after.ID); err == nil && rec.Sent != "" {
			rec.Sent = ""
			if err := s.store.PutActorReasoning(ctx, *rec); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if changer == nil {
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
	if errors.Is(err, ErrNotFound) {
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
		if keeper, ok := prov.(SessionKeeper); ok {
			keeper.DropSession(actorID)
		}
	}
}

// ArchiveActor archives an idle actor.
func (s *ActorService) ArchiveActor(ctx context.Context, p protocol.Principal, actorID string) (protocol.Actor, error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsWrite, agent.ID, agent.Name, actor.ID) {
		return protocol.Actor{}, fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorWorking {
		return protocol.Actor{}, fmt.Errorf("%w: cannot archive a working actor", ErrActorBusy)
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
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsWrite, agent.ID, agent.Name, actor.ID) {
		return protocol.Actor{}, fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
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
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return err
	}
	if !canActorByAgent(p, protocol.PermActorsWrite, agent.ID, agent.Name, actor.ID) {
		return fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
	}
	if actor.Status != protocol.ActorArchived && !force {
		return fmt.Errorf("%w: actor must be archived before deletion (or pass ?force=true)", ErrConflict)
	}
	if err := s.store.DeleteActor(ctx, actor.ID); err != nil {
		return err
	}
	s.dropSession(actor.Model.Provider, actor.ID)
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "actor.delete", "actor", actor.ID, derefStr(actor.Name), map[string]any{"force": force})
	}
	return nil
}

// --- Sealed actor sub-resources ---

func (s *ActorService) ListActorSecrets(ctx context.Context, p protocol.Principal, actorID string) (protocol.SecretListResponse, error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.SecretListResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.SecretListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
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
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return err
	}
	if !canActorByAgent(p, protocol.PermSecretsWrite, agent.ID, agent.Name, actor.ID) {
		return fmt.Errorf("%w: requires secrets:write permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}
	dep, err := s.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return err
	}
	if !slices.Contains(dep.Definition.Secrets, name) {
		return fmt.Errorf("%w: secret %q is not declared by this agent", ErrInvalidRequest, name)
	}
	sealed, err := s.sealer.Seal([]byte(value))
	if err != nil {
		return err
	}
	if err := s.store.SetActorSecret(ctx, actor.ID, SealedSecretRecord{Name: name, SealedValue: sealed, UpdatedAt: s.now().UnixMilli()}); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "actor.secret.set", "actor", actor.ID, derefStr(actor.Name), map[string]any{"secret": name})
	}
	return nil
}

func (s *ActorService) DeleteActorSecret(ctx context.Context, p protocol.Principal, actorID, name string) error {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return err
	}
	if !canActorByAgent(p, protocol.PermSecretsWrite, agent.ID, agent.Name, actor.ID) {
		return fmt.Errorf("%w: requires secrets:write permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", ErrActorArchived)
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
	} else if !errors.Is(err, ErrNotFound) {
		return "", false, err
	}
	if sec, err := s.store.GetAgentSecret(ctx, actor.AgentID, name); err == nil {
		raw, err := s.sealer.Open(sec.SealedValue)
		if err != nil {
			return "", false, err
		}
		return string(raw), true, nil
	} else if !errors.Is(err, ErrNotFound) {
		return "", false, err
	}
	return "", false, nil
}

func (s *ActorService) ListActorMCPs(ctx context.Context, p protocol.Principal, actorID string) (protocol.ActorMCPListResponse, error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.ActorMCPListResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.ActorMCPListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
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
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.ActorMCP{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsWrite, agent.ID, agent.Name, actor.ID) {
		return protocol.ActorMCP{}, fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.ActorMCP{}, fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}
	dep, err := s.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return protocol.ActorMCP{}, err
	}
	if !dep.Definition.MCP {
		return protocol.ActorMCP{}, fmt.Errorf("%w: agent does not declare mcp: true", ErrUnsupportedFeature)
	}
	rec, err := s.buildMCPRecord(name, req, s.now().UnixMilli())
	if err != nil {
		return protocol.ActorMCP{}, err
	}
	if err := s.store.UpsertActorMCP(ctx, actor.ID, rec); err != nil {
		return protocol.ActorMCP{}, err
	}
	desc := ""
	if rec.Description != nil && *rec.Description != "" {
		desc = ": " + *rec.Description
	}
	_ = s.enqueueQuietNotice(ctx, actor.ID, fmt.Sprintf("MCP server %q attached%s. Use searchTools() / listServers() to discover its tools.", name, desc))
	return toMCPDTO(rec), nil
}

func (s *ActorService) DeleteActorMCP(ctx context.Context, p protocol.Principal, actorID, name string) error {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return err
	}
	if !canActorByAgent(p, protocol.PermActorsWrite, agent.ID, agent.Name, actor.ID) {
		return fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}
	if err := s.store.DeleteActorMCP(ctx, actor.ID, name); err != nil {
		return err
	}
	_ = s.enqueueQuietNotice(ctx, actor.ID, fmt.Sprintf("MCP server %q removed.", name))
	return nil
}

func (s *ActorService) enqueueQuietNotice(ctx context.Context, actorID, text string) error {
	idHex, err := randomHex(13)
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
	if !secretNameRe.MatchString(name) {
		return fmt.Errorf("%w: invalid env variable name %q", ErrInvalidRequest, name)
	}
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return err
	}
	if !canActorByAgent(p, protocol.PermActorsWrite, agent.ID, agent.Name, actor.ID) {
		return fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}
	if actor.MachineID == nil {
		return fmt.Errorf("%w: actor has no machine attached", ErrUnsupportedFeature)
	}
	sealed, err := s.sealer.Seal([]byte(value))
	if err != nil {
		return err
	}
	return s.store.SetActorEnv(ctx, actor.ID, SealedSecretRecord{Name: name, SealedValue: sealed, UpdatedAt: s.now().UnixMilli()})
}

func (s *ActorService) DeleteActorEnv(ctx context.Context, p protocol.Principal, actorID, name string) error {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return err
	}
	if !canActorByAgent(p, protocol.PermActorsWrite, agent.ID, agent.Name, actor.ID) {
		return fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}
	return s.store.DeleteActorEnv(ctx, actor.ID, name)
}

// --- Inputs, Messages, Store, Blobs, Subagents & Events ---

// SendInput queues a typed external input in the actor's mailbox (deduped by externalId).
func (s *ActorService) SendInput(ctx context.Context, p protocol.Principal, actorID string, req protocol.SendInputRequest) (protocol.SendInputResponse, error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.SendInputResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsSend, agent.ID, agent.Name, actor.ID) {
		return protocol.SendInputResponse{}, fmt.Errorf("%w: requires actors:send permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.SendInputResponse{}, fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}
	dep, err := s.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return protocol.SendInputResponse{}, err
	}
	known := false
	for _, in := range dep.Definition.Inputs {
		if in.Type == req.Type {
			known = true
			break
		}
	}
	if !known {
		return protocol.SendInputResponse{}, fmt.Errorf("%w: input type %q is not declared by this agent", ErrUnknownInput, req.Type)
	}

	payload := req.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("null")
	}
	// Sent again, it is the input it was: nothing of the agent's is run for it.
	if req.ExternalID != nil && *req.ExternalID != "" {
		if known, err := s.store.FindActorInput(ctx, actor.ID, *req.ExternalID); err == nil {
			return protocol.SendInputResponse{Input: toInputDTO(known), Status: "duplicate"}, nil
		} else if !errors.Is(err, ErrNotFound) {
			return protocol.SendInputResponse{}, err
		}
	}
	// The agent's handler makes of it what the actor reads, now: what it refuses is not taken.
	var content json.RawMessage
	if s.handleInput != nil {
		if content, err = s.handleInput(ctx, actor, agent, dep, req.Type, payload); err != nil {
			return protocol.SendInputResponse{}, err
		}
	}
	idHex, err := randomHex(13)
	if err != nil {
		return protocol.SendInputResponse{}, err
	}
	rec, created, err := s.store.CreateActorInput(ctx, ActorInputRecord{
		ID:         "inp_" + idHex,
		ActorID:    actor.ID,
		Type:       req.Type,
		Payload:    payload,
		Content:    content,
		ExternalID: req.ExternalID,
		Status:     "pending",
		CreatedAt:  s.now().UnixMilli(),
	})
	if err != nil {
		return protocol.SendInputResponse{}, err
	}
	status := "duplicate"
	if created {
		status = "accepted"
		s.publishStatus(ctx, *actor)
		if s.onWake != nil {
			s.onWake(actor.ID)
		}
	}
	return protocol.SendInputResponse{
		Input:  toInputDTO(rec),
		Status: status,
	}, nil
}

func (s *ActorService) ListInputs(ctx context.Context, p protocol.Principal, actorID string, pendingOnly bool, limit int, cursor string) (protocol.InputListResponse, error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.InputListResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.InputListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}
	limit = clampLimit(limit)
	recs, next, err := s.store.ListActorInputs(ctx, actor.ID, pendingOnly, limit, cursor)
	if err != nil {
		return protocol.InputListResponse{}, err
	}
	items := make([]protocol.ActorInput, 0, len(recs))
	for _, r := range recs {
		items = append(items, toInputDTO(r))
	}
	return protocol.InputListResponse{Items: items, NextCursor: next}, nil
}

func (s *ActorService) ListMessages(ctx context.Context, p protocol.Principal, actorID string, afterSeq, beforeSeq int64, asc bool, limit int) (protocol.MessageListResponse, error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.MessageListResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.MessageListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}
	limit = clampLimit(limit)
	items, next, err := s.store.ListMessages(ctx, actor.ID, afterSeq, beforeSeq, asc, limit)
	if err != nil {
		return protocol.MessageListResponse{}, err
	}
	if items == nil {
		items = []protocol.ConversationEntry{}
	}
	return protocol.MessageListResponse{Items: items, NextCursor: next}, nil
}

// AppendMessage persists one whole ConversationEntry and publishes a `message` event on EventBus.
func (s *ActorService) AppendMessage(ctx context.Context, actorID, role string, data json.RawMessage) (protocol.ConversationEntry, error) {
	entry, err := s.store.AppendMessage(ctx, actorID, role, data, s.now().UnixMilli())
	if err != nil {
		return protocol.ConversationEntry{}, err
	}
	s.publishEvent(ctx, actorID, protocol.ActorEvent{Type: "message", Entry: &entry})
	return entry, nil
}

// TransitionStatus atomically updates an actor's status using optimistic epoch checking and publishes `status`.
func (s *ActorService) TransitionStatus(ctx context.Context, actorID string, expectedEpoch int64, nextStatus protocol.ActorStatus, lastTurn *protocol.TurnEnd) (ActorRecord, error) {
	actor, err := s.store.GetActor(ctx, actorID)
	if err != nil {
		return ActorRecord{}, err
	}
	updated := *actor
	updated.Status = nextStatus
	if lastTurn != nil {
		updated.LastTurn = lastTurn
	}
	saved, err := s.store.UpdateActor(ctx, updated, expectedEpoch)
	if err != nil {
		return ActorRecord{}, err
	}
	s.publishStatus(ctx, saved)
	if actor.Status != protocol.ActorWorking && saved.Status == protocol.ActorWorking {
		s.observing.started(saved.ID, saved.AgentID, s.now())
	}
	if lastTurn != nil {
		s.observing.ended(saved.ID, saved.AgentID, lastTurn.End, lastTurn.Reason, s.now())
	}
	return saved, nil
}

// SubscribeEvents authorizes the caller, replays entries with seq > afterSeq + current status,
// and returns a live event channel + unsubscribe function.
func (s *ActorService) SubscribeEvents(ctx context.Context, p protocol.Principal, actorID string, afterSeq int64) ([]protocol.ActorEvent, <-chan []byte, func(), error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return nil, nil, nil, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return nil, nil, nil, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}

	// Subscribe BEFORE reading backlog so no live events are missed between replay and live stream.
	ch, unsub, err := s.bus.Subscribe(ctx, actorTopic(actor.ID))
	if err != nil {
		return nil, nil, nil, err
	}

	msgs, _, err := s.store.ListMessages(ctx, actor.ID, afterSeq, 0, true, 500)
	if err != nil {
		unsub()
		return nil, nil, nil, err
	}
	pending, _ := s.store.CountPendingInputs(ctx, actor.ID)

	replay := make([]protocol.ActorEvent, 0, len(msgs)+1)
	for i := range msgs {
		e := msgs[i]
		replay = append(replay, protocol.ActorEvent{Type: "message", Entry: &e})
	}
	replay = append(replay, protocol.ActorEvent{
		Type:          "status",
		Status:        actor.Status,
		LastTurn:      actor.LastTurn,
		PendingInputs: pending,
	})
	return replay, ch, unsub, nil
}

func (s *ActorService) ListStore(ctx context.Context, p protocol.Principal, actorID, keyFilter string) (protocol.StoreListResponse, error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.StoreListResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.StoreListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}
	items, err := s.store.ListActorStoreKV(ctx, actor.ID, keyFilter)
	if err != nil {
		return protocol.StoreListResponse{}, err
	}
	return protocol.StoreListResponse{Items: items}, nil
}

// PutStoreKV writes one KV entry to an actor's durable code-mode store.
func (s *ActorService) PutStoreKV(ctx context.Context, actorID, key string, value json.RawMessage) error {
	return s.store.SetActorStoreKV(ctx, actorID, key, value, s.now().UnixMilli())
}

// PutActorBlob stores raw bytes in BlobStore and links the digest to actorID.
func (s *ActorService) PutActorBlob(ctx context.Context, actorID, mediaType string, data []byte) (string, error) {
	digest, err := s.blobs.Put(ctx, data)
	if err != nil {
		return "", err
	}
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	if err := s.store.LinkActorBlob(ctx, actorID, digest, mediaType, int64(len(data))); err != nil {
		return "", err
	}
	return digest, nil
}

// GetActorBlob serves raw blob bytes only if linked to actorID.
func (s *ActorService) GetActorBlob(ctx context.Context, p protocol.Principal, actorID, digest string) ([]byte, string, error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return nil, "", err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return nil, "", fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}
	mediaType, linked, err := s.store.HasActorBlob(ctx, actor.ID, digest)
	if err != nil {
		return nil, "", err
	}
	if !linked {
		return nil, "", ErrNotFound
	}
	data, err := s.blobs.Get(ctx, digest)
	if err != nil {
		return nil, "", err
	}
	return data, mediaType, nil
}

func (s *ActorService) ListSubagents(ctx context.Context, p protocol.Principal, actorID string) (protocol.ActorListResponse, error) {
	actor, agent, err := s.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.ActorListResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.ActorListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}
	recs, _, err := s.store.ListActors(ctx, ActorListFilter{ParentID: actor.ID}, 200, "")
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
	return protocol.ActorListResponse{Items: items}, nil
}

// --- Internal helpers ---

func (s *ActorService) loadActorAndAgent(ctx context.Context, actorID string) (*ActorRecord, *AgentRecord, error) {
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

func (s *ActorService) loadDeploymentCode(ctx context.Context, dep *DeploymentRecord) (string, error) {
	raw, err := s.blobs.Get(ctx, dep.BlobDigest)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (s *ActorService) validateActorModel(def protocol.AgentDefinition, m protocol.ActorModel) error {
	if strings.TrimSpace(m.Provider) == "" || strings.TrimSpace(m.ID) == "" {
		return fmt.Errorf("%w: model.provider and model.id are required", ErrInvalidRequest)
	}
	switch m.Reasoning {
	case protocol.ReasoningLow, protocol.ReasoningMedium, protocol.ReasoningHigh, protocol.ReasoningXHigh, protocol.ReasoningMax:
	default:
		return fmt.Errorf("%w: invalid reasoning level %q", ErrInvalidRequest, m.Reasoning)
	}
	declared := false
	for _, p := range def.Providers {
		if p.ID == m.Provider {
			declared = true
			break
		}
	}
	if !declared {
		return fmt.Errorf("%w: provider %q is not declared by this agent", ErrInvalidRequest, m.Provider)
	}
	if s.registry != nil {
		if prov, ok := s.registry.Get(m.Provider); ok {
			if _, ok := prov.Describe().Model(m.ID); !ok {
				return fmt.Errorf("%w: %q is not one of %s's models", ErrInvalidRequest, m.ID, m.Provider)
			}
		}
	}
	return nil
}

// levelInPlace says whether a provider's model has its level changed by a message in its
// conversation.
func levelInPlace(prov ModelProvider, model string) bool {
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
	return fmt.Errorf("%w: the agent searches the web, and %s has no search of its own: a fallback search provider is to be set first (PUT /v1/settings/search)", ErrUnavailable, providerID)
}

// resolveMachine is the ID of the machine named by its ID or its name ([ACT-015]).
// resolveMachine is the machine an actor of the agent is created on, by ID or name: whoever
// creates it, the machine says for which agents it is (machines/engine.md).
func (s *ActorService) resolveMachine(ctx context.Context, idOrName, agentID string) (string, error) {
	m, err := s.store.GetMachine(ctx, idOrName)
	if errors.Is(err, ErrNotFound) {
		return "", fmt.Errorf("%w: there is no machine %s", ErrNotFound, idOrName)
	}
	if err != nil {
		return "", err
	}
	if !m.Agents.Allows(agentID) {
		return "", fmt.Errorf("%w: the machine %s is not for the agent %s: whoever keeps the machines says which agents work on it", ErrInvalidRequest, m.Name, agentID)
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
	if errors.Is(err, ErrNotFound) {
		acc, err = s.store.GetAccountByName(ctx, ref)
	}
	if err != nil {
		return "", fmt.Errorf("%w: account %q not found", ErrNotFound, ref)
	}
	if acc.Provider != provID {
		return "", fmt.Errorf("%w: account %q belongs to provider %q, not %q", ErrInvalidRequest, ref, acc.Provider, provID)
	}
	return acc.ID, nil
}

func (s *ActorService) validateConfiguration(ctx context.Context, dep *DeploymentRecord, code string, raw map[string]any) (map[string]any, error) {
	if dep.Definition.Configuration == nil {
		if len(raw) > 0 {
			return nil, fmt.Errorf("%w: agent declares no configuration schema", ErrInvalidConfiguration)
		}
		return nil, nil
	}
	valJSON := json.RawMessage("null")
	if raw != nil {
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfiguration, err)
		}
		valJSON = b
	}
	outcome, err := s.executor.Call(ctx, BundleCallParams{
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
		return nil, fmt.Errorf("%w: %s", ErrInvalidConfiguration, msg)
	}
	if len(outcome.Value) == 0 || string(outcome.Value) == "null" {
		return nil, nil
	}
	var out map[string]any
	if err := json.Unmarshal(outcome.Value, &out); err != nil {
		return nil, fmt.Errorf("%w: validated configuration must be a JSON object", ErrInvalidConfiguration)
	}
	return out, nil
}

func (s *ActorService) evalInstructions(ctx context.Context, agent *AgentRecord, dep *DeploymentRecord, code string, actor ActorRecord) (string, error) {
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
			Provider:  actor.Model.Provider,
			ID:        actor.Model.ID,
			Reasoning: actor.Model.Reasoning,
		},
		Configuration: actor.Configuration,
		Machine:       mach,
	}
	outcome, err := s.executor.Call(ctx, BundleCallParams{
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
		return "", fmt.Errorf("%w: %s", ErrInvalidAgent, msg)
	}
	var text string
	if err := json.Unmarshal(outcome.Value, &text); err != nil {
		return "", fmt.Errorf("%w: instructions must return a string", ErrInvalidAgent)
	}
	return text, nil
}

func (s *ActorService) buildMCPRecord(name string, req protocol.UpsertMCPRequest, nowMs int64) (ActorMCPRecord, error) {
	if !mcpNameRe.MatchString(name) {
		return ActorMCPRecord{}, fmt.Errorf("%w: invalid MCP name %q", ErrInvalidRequest, name)
	}
	parsed, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ActorMCPRecord{}, fmt.Errorf("%w: MCP url must be http:// or https://", ErrInvalidRequest)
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
