package machines

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	enrolTokenTTL     = 30 * time.Minute
	maxFileChunkBytes = protocol.BundleFilePartBytes // 8 MiB
)

type wakeFlight struct {
	done chan struct{}
	err  error
}

// MachineService manages connected machines, Ed25519 enrollment, direct commands/files,
// sandbox providers/accounts/templates/sandboxes, coalesced auto-wake, and idle sleep.
type MachineService struct {
	store     Store
	agents    AgentResolver
	sealer    kit.Sealer
	transport MachineTransport
	sandboxes *SandboxProviderRegistry
	binaries  kit.MachineBinaryProvider
	audit     kit.AuditRecorder
	serverURL string
	now       func() time.Time

	wakeMu  sync.Mutex
	waking  map[string]*wakeFlight
	stateMu sync.Mutex
	life    *sandboxLife
	// direct are the direct commands whose ending is waited for: each closed once it is stored.
	directMu sync.Mutex
	direct   map[string]chan struct{}
	// changing keeps one change of a direct command's row from undoing another.
	changing sync.Mutex
}

// NewMachineService constructs a MachineService.
func NewMachineService(
	store Store,
	sealer kit.Sealer,
	transport MachineTransport,
	sandboxes *SandboxProviderRegistry,
	serverURL string,
	now func() time.Time,
) *MachineService {
	if now == nil {
		now = time.Now
	}
	if sandboxes == nil {
		sandboxes = NewSandboxProviderRegistry()
	}
	var agents AgentResolver
	if ar, ok := store.(AgentResolver); ok {
		agents = ar
	}
	return &MachineService{
		store:     store,
		agents:    agents,
		sealer:    sealer,
		transport: transport,
		sandboxes: sandboxes,
		serverURL: serverURL,
		now:       now,
		waking:    make(map[string]*wakeFlight),
		life:      newSandboxLife(),
		direct:    make(map[string]chan struct{}),
	}
}

// SetAgentResolver attaches an explicit AgentResolver (otherwise derived from store when implemented).
func (s *MachineService) SetAgentResolver(r AgentResolver) { s.agents = r }

func (s *MachineService) resolveAgentID(ctx context.Context, idOrName string) (string, error) {
	if s.agents == nil {
		return "", fmt.Errorf("%w: agent lookup unavailable", kit.ErrUnavailable)
	}
	return s.agents.ResolveAgentID(ctx, idOrName)
}

// SetOps attaches audit logging and bundled machine binary downloads for daemon upgrades.
func (s *MachineService) SetOps(audit kit.AuditRecorder, binaries kit.MachineBinaryProvider) {
	s.audit = audit
	s.binaries = binaries
}

// --- Connected Machines & Enrollment ---

func (s *MachineService) CreateMachine(ctx context.Context, p protocol.Principal, req protocol.CreateMachineRequest) (protocol.MachineTokenResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.MachineTokenResponse{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	name := strings.TrimSpace(req.Name)
	if !kit.IsValidSlug(name) {
		return protocol.MachineTokenResponse{}, fmt.Errorf("%w: invalid machine name %q", kit.ErrInvalidRequest, req.Name)
	}
	agents, err := s.resolveAgents(ctx, req.Agents)
	if err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	idHex, err := kit.RandomHex(13)
	if err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	rawTok, err := kit.RandomHex(24)
	if err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	now := s.now()
	exp := now.Add(enrolTokenTTL).UnixMilli()
	rec := MachineRecord{
		ID:             "mch_" + idHex,
		Name:           name,
		Kind:           protocol.MachineConnected,
		Agents:         agents,
		EnrolTokenHash: kit.HashToken(rawTok),
		EnrolExpiresAt: &exp,
		CreatedAt:      now.UnixMilli(),
		LastActivityAt: now.UnixMilli(),
	}
	if err := s.store.CreateMachine(ctx, rec); err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "machine.create", "machine", rec.ID, rec.Name, map[string]any{"kind": rec.Kind})
	}
	return protocol.MachineTokenResponse{
		Machine:   s.toMachineDTO(rec),
		Token:     rawTok,
		ExpiresAt: exp,
	}, nil
}

func (s *MachineService) IssueToken(ctx context.Context, p protocol.Principal, idOrName string) (protocol.MachineTokenResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.MachineTokenResponse{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	if rec.Kind != protocol.MachineConnected {
		return protocol.MachineTokenResponse{}, fmt.Errorf("%w: enrollment tokens are only issued for connected machines", kit.ErrConflict)
	}
	rawTok, err := kit.RandomHex(24)
	if err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	exp := s.now().Add(enrolTokenTTL).UnixMilli()
	rec.EnrolTokenHash = kit.HashToken(rawTok)
	rec.EnrolExpiresAt = &exp
	if err := s.store.UpdateMachine(ctx, *rec); err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	return protocol.MachineTokenResponse{
		Machine:   s.toMachineDTO(*rec),
		Token:     rawTok,
		ExpiresAt: exp,
	}, nil
}

// Enrol verifies a one-time enrollment token and stores the daemon's Ed25519 public key.
// If the machine was already connected with a previous key, that connection is closed immediately.
func (s *MachineService) Enrol(ctx context.Context, idOrName string, req protocol.EnrolMachineRequest) (protocol.EnrolMachineResponse, error) {
	s.stateMu.Lock()
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		s.stateMu.Unlock()
		return protocol.EnrolMachineResponse{}, err
	}
	nowMs := s.now().UnixMilli()
	if rec.EnrolTokenHash == "" || req.Token == "" || !kit.ConstantTimeEqual(kit.HashToken(req.Token), rec.EnrolTokenHash) {
		s.stateMu.Unlock()
		return protocol.EnrolMachineResponse{}, fmt.Errorf("%w: invalid enrollment token", kit.ErrUnauthorized)
	}
	if rec.EnrolExpiresAt != nil && *rec.EnrolExpiresAt <= nowMs {
		s.stateMu.Unlock()
		return protocol.EnrolMachineResponse{}, fmt.Errorf("%w: enrollment token expired", kit.ErrUnauthorized)
	}
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.PublicKey))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		s.stateMu.Unlock()
		return protocol.EnrolMachineResponse{}, fmt.Errorf("%w: publicKey must be base64-encoded 32-byte Ed25519 key", kit.ErrInvalidRequest)
	}
	rec.Enrolled = true
	rec.PublicKey = pub
	rec.EnrolTokenHash = ""
	rec.EnrolExpiresAt = nil
	rec.EnrolledAt = &nowMs
	if err := s.store.UpdateMachine(ctx, *rec); err != nil {
		s.stateMu.Unlock()
		return protocol.EnrolMachineResponse{}, err
	}
	machineID := rec.ID
	s.stateMu.Unlock()
	if s.transport != nil {
		s.transport.Disconnect(machineID)
	}
	return protocol.EnrolMachineResponse{ID: machineID}, nil
}

// VerifyDaemonAuth validates an Ed25519 signature over nonce for machineID.
func (s *MachineService) VerifyDaemonAuth(ctx context.Context, idOrName, nonce, sigB64 string) (*MachineRecord, error) {
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	if !rec.Enrolled || len(rec.PublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: machine is not enrolled", kit.ErrUnauthorized)
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: malformed Ed25519 signature", kit.ErrUnauthorized)
	}
	if !ed25519.Verify(ed25519.PublicKey(rec.PublicKey), []byte(nonce), sig) {
		return nil, fmt.Errorf("%w: signature verification failed", kit.ErrUnauthorized)
	}
	return rec, nil
}

// MarkDaemonOnline updates persisted machine metadata when a daemon authenticates over WS.
func (s *MachineService) MarkDaemonOnline(ctx context.Context, machineID string, info protocol.DaemonInfo) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	rec, err := s.store.GetMachine(ctx, machineID)
	if err != nil {
		return err
	}
	nowMs := s.now().UnixMilli()
	rec.Online = true
	rec.OS = &info.OS
	rec.Arch = &info.Arch
	rec.Home = &info.Home
	rec.Hostname = &info.Hostname
	rec.Version = &info.Version
	rec.LastSeenAt = &nowMs
	rec.LastActivityAt = nowMs
	if rec.Sandbox != nil {
		rec.Sandbox.State = protocol.SandboxRunning
	}
	return s.store.UpdateMachine(ctx, *rec)
}

// MarkDaemonOffline marks a machine offline when its WebSocket disconnects.
func (s *MachineService) MarkDaemonOffline(ctx context.Context, machineID string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	rec, err := s.store.GetMachine(ctx, machineID)
	if err != nil {
		return
	}
	nowMs := s.now().UnixMilli()
	rec.Online = false
	rec.LastSeenAt = &nowMs
	_ = s.store.UpdateMachine(ctx, *rec)
}

// MachineFilter narrows a list of machines (machines/api.md).
type MachineFilter struct {
	Name, Kind, Account string
	// Agents and Actors keep only the machines the actors of these agents that are not archived,
	// or these actors, work on: of either, when both are given. By ID or name for an agent, by ID
	// for an actor.
	Agents, Actors []string
}

// machineListMax is the most agents or actors a list of machines is narrowed by.
const machineListMax = 100

func (s *MachineService) ListMachines(ctx context.Context, p protocol.Principal, f MachineFilter) (protocol.MachineListResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineListResponse{}, fmt.Errorf("%w: requires machines:manage or machines:run permission", kit.ErrForbidden)
	}
	if len(f.Agents) > machineListMax || len(f.Actors) > machineListMax {
		return protocol.MachineListResponse{}, fmt.Errorf("%w: at most %d agents and %d actors", kit.ErrInvalidRequest, machineListMax, machineListMax)
	}
	recs, err := s.store.ListMachines(ctx, f.Name, f.Kind, f.Account)
	if err != nil {
		return protocol.MachineListResponse{}, err
	}
	if len(f.Agents) > 0 || len(f.Actors) > 0 {
		agentIDs := make([]string, 0, len(f.Agents))
		for _, a := range f.Agents {
			agentID, err := s.resolveAgentID(ctx, a)
			if errors.Is(err, kit.ErrNotFound) {
				return protocol.MachineListResponse{}, fmt.Errorf("%w: there is no agent %s", kit.ErrNotFound, a)
			}
			if err != nil {
				return protocol.MachineListResponse{}, err
			}
			agentIDs = append(agentIDs, agentID)
		}
		used, err := s.store.MachinesOfActors(ctx, agentIDs, f.Actors)
		if err != nil {
			return protocol.MachineListResponse{}, err
		}
		keep := make(map[string]bool, len(used))
		for _, id := range used {
			keep[id] = true
		}
		kept := recs[:0]
		for _, r := range recs {
			if keep[r.ID] {
				kept = append(kept, r)
			}
		}
		recs = kept
	}
	items := make([]protocol.Machine, 0, len(recs))
	for _, r := range recs {
		items = append(items, s.toMachineDTO(r))
	}
	return protocol.MachineListResponse{Items: items}, nil
}

// resolveAgents is the agents a machine is said to be for, by ID: none when nothing is said.
// Each is an agent there is, by ID or name, once.
func (s *MachineService) resolveAgents(ctx context.Context, given *protocol.MachineAgents) (protocol.MachineAgents, error) {
	if given == nil {
		return protocol.MachineAgents{IDs: []string{}}, nil
	}
	if given.All {
		return *protocol.AllAgents(), nil
	}
	ids := make([]string, 0, len(given.IDs))
	seen := make(map[string]bool, len(given.IDs))
	for _, a := range given.IDs {
		agentID, err := s.resolveAgentID(ctx, strings.TrimSpace(a))
		if errors.Is(err, kit.ErrNotFound) {
			return protocol.MachineAgents{}, fmt.Errorf("%w: there is no agent %s", kit.ErrInvalidRequest, a)
		}
		if err != nil {
			return protocol.MachineAgents{}, err
		}
		if !seen[agentID] {
			seen[agentID] = true
			ids = append(ids, agentID)
		}
	}
	return protocol.MachineAgents{IDs: ids}, nil
}

func (s *MachineService) GetMachine(ctx context.Context, p protocol.Principal, idOrName string) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage or machines:run permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.Machine{}, err
	}
	return s.toMachineDTO(*rec), nil
}

func (s *MachineService) UpdateMachine(ctx context.Context, p protocol.Principal, idOrName string, req protocol.UpdateMachineRequest) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.Machine{}, err
	}
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if !kit.IsValidSlug(n) {
			return protocol.Machine{}, fmt.Errorf("%w: invalid machine name %q", kit.ErrInvalidRequest, *req.Name)
		}
		rec.Name = n
	}
	if req.Agents != nil {
		// Actors that are on it stay.
		agents, err := s.resolveAgents(ctx, req.Agents)
		if err != nil {
			return protocol.Machine{}, err
		}
		rec.Agents = agents
	}
	if req.IdleTimeoutSeconds != nil {
		if rec.Kind != protocol.MachineSandbox || rec.Sandbox == nil {
			return protocol.Machine{}, fmt.Errorf("%w: idleTimeoutSeconds applies only to sandboxes", kit.ErrInvalidRequest)
		}
		if err := checkIdle(*req.IdleTimeoutSeconds); err != nil {
			return protocol.Machine{}, err
		}
		rec.Sandbox.IdleTimeoutSeconds = *req.IdleTimeoutSeconds
	}
	if err := s.store.UpdateMachine(ctx, *rec); err != nil {
		return protocol.Machine{}, err
	}
	return s.toMachineDTO(*rec), nil
}

func (s *MachineService) DeleteMachine(ctx context.Context, p protocol.Principal, idOrName string, force bool) error {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return err
	}
	if rec.Kind == protocol.MachineSandbox && rec.Sandbox != nil {
		err := s.exclusive(rec.ID, func() error { return s.destroySandboxCompute(ctx, rec) })
		if err != nil && !force {
			return err
		}
		s.forgetSandbox(rec.ID)
	}
	if s.transport != nil {
		s.transport.Disconnect(rec.ID)
		// What was waited for there is lost with it.
		s.transport.Forget(rec.ID)
	}
	if err := s.store.DeleteMachine(ctx, rec.ID); err != nil {
		return err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "machine.delete", "machine", rec.ID, rec.Name, map[string]any{"kind": rec.Kind, "force": force})
	}
	return nil
}

// UpgradeMachine upgrades a single online machine daemon to the server's current version (machines/api.md).
func (s *MachineService) UpgradeMachine(ctx context.Context, p protocol.Principal, idOrName string) (protocol.MachineUpdate, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermOpsManage) {
		return protocol.MachineUpdate{}, fmt.Errorf("%w: requires machines:manage or ops:manage permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineUpdate{}, err
	}
	if s.transport == nil || !s.transport.IsOnline(rec.ID) {
		return protocol.MachineUpdate{}, fmt.Errorf("%w: machine %q is offline", kit.ErrMachineOffline, rec.Name)
	}
	upd := s.upgradeOneOnline(ctx, p, rec)
	return upd, nil
}

// BulkUpgradeMachines upgrades all outdated online machines to the server's current version (machines/api.md).
func (s *MachineService) BulkUpgradeMachines(ctx context.Context, p protocol.Principal) (protocol.BulkMachineUpgradeResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermOpsManage) {
		return protocol.BulkMachineUpgradeResponse{}, fmt.Errorf("%w: requires machines:manage or ops:manage permission", kit.ErrForbidden)
	}
	recs, err := s.store.ListMachines(ctx, "", "", "")
	if err != nil {
		return protocol.BulkMachineUpgradeResponse{}, err
	}
	var targets []*MachineRecord
	for i := range recs {
		r := &recs[i]
		if s.transport == nil || !s.transport.IsOnline(r.ID) {
			continue
		}
		if r.Version != nil && *r.Version == protocol.Version {
			continue
		}
		targets = append(targets, r)
	}
	items := make([]protocol.MachineUpdate, len(targets))
	const maxConcurrentUpgrades = 4
	sem := make(chan struct{}, maxConcurrentUpgrades)
	var wg sync.WaitGroup
	for i, r := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, rec *MachineRecord) {
			defer wg.Done()
			defer func() { <-sem }()
			items[idx] = s.upgradeOneOnline(ctx, p, rec)
		}(i, r)
	}
	wg.Wait()
	return protocol.BulkMachineUpgradeResponse{Items: items}, nil
}

func (s *MachineService) upgradeOneOnline(ctx context.Context, p protocol.Principal, rec *MachineRecord) protocol.MachineUpdate {
	fromVer := derefStr(rec.Version)
	upd := protocol.MachineUpdate{
		Machine:     rec.ID,
		Name:        rec.Name,
		FromVersion: fromVer,
		ToVersion:   protocol.Version,
	}
	if fromVer == protocol.Version {
		upd.Status = "current"
		return upd
	}
	osName := derefStr(rec.OS)
	arch := derefStr(rec.Arch)
	if osName == "" || arch == "" {
		msg := "machine did not report os/arch"
		upd.Status = "failed"
		upd.Error = &msg
		return upd
	}
	if s.binaries == nil {
		msg := "machine binary downloads not configured on server"
		upd.Status = "failed"
		upd.Error = &msg
		return upd
	}
	_, shaHex, err := s.binaries.GetBinary(osName, arch)
	if err != nil {
		msg := err.Error()
		upd.Status = "failed"
		upd.Error = &msg
		return upd
	}
	// A path: the daemon fetches it from the engine it enrolled with, which is where it reaches
	// this one, whatever this one was told its address is.
	dlURL := "/downloads/machine/" + osName + "/" + arch + "/acentric-machine"
	newVer, err := s.transport.Upgrade(ctx, rec.ID, protocol.Version, dlURL, shaHex)
	if err != nil {
		msg := err.Error()
		upd.Status = "failed"
		upd.Error = &msg
		return upd
	}
	if newVer == "" {
		newVer = protocol.Version
	}
	s.stateMu.Lock()
	if latest, gErr := s.store.GetMachine(ctx, rec.ID); gErr == nil {
		latest.Version = &newVer
		_ = s.store.UpdateMachine(ctx, *latest)
	}
	s.stateMu.Unlock()

	upd.ToVersion = newVer
	upd.Status = "upgraded"
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "machine.upgrade", "machine", rec.ID, rec.Name, map[string]any{
			"fromVersion": fromVer,
			"toVersion":   newVer,
		})
	}
	return upd
}

// --- Internal helpers ---

func (s *MachineService) ensureOnline(ctx context.Context, idOrName string) (*MachineRecord, error) {
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	// A sandbox that is not connected, or whose idle time is close to running out, is woken
	// first, and kept up (machines/engine.md). One that is connected, with an idle time far from
	// running out, is used as it is.
	if s.needsWake(rec) {
		if err := s.wakeSandbox(ctx, rec); err != nil {
			return nil, err
		}
	}
	if s.transport != nil && s.transport.IsOnline(rec.ID) {
		return rec, nil
	}
	if rec.Kind == protocol.MachineSandbox && rec.Sandbox != nil && rec.Sandbox.ProviderSandboxID == nil {
		return nil, asleepError(rec.Name, "is a sandbox that is still being made: nothing was run. Try again shortly.")
	}
	return nil, fmt.Errorf("%w: machine %q is offline", kit.ErrMachineOffline, rec.Name)
}

// wakeSandbox wakes a sandbox once for every command that asks at the same time, in its turn
// with whatever else is asked of its provider.
func (s *MachineService) wakeSandbox(ctx context.Context, rec *MachineRecord) error {
	s.wakeMu.Lock()
	if flight, inFlight := s.waking[rec.ID]; inFlight {
		s.wakeMu.Unlock()
		select {
		case <-flight.done:
			return flight.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	flight := &wakeFlight{done: make(chan struct{})}
	s.waking[rec.ID] = flight
	s.wakeMu.Unlock()

	err := s.exclusive(rec.ID, func() error { return s.doWakeSandbox(ctx, rec) })
	flight.err = err

	s.wakeMu.Lock()
	delete(s.waking, rec.ID)
	s.wakeMu.Unlock()
	close(flight.done)
	return err
}

// destroySandboxCompute deletes a sandbox at its provider, disk included. One whose create was
// never answered, though the provider may have made it, is found by its label. When the
// provider cannot be asked nothing is removed, to be deleted again; one whose account's
// credential the provider refuses is left at the provider.
func (s *MachineService) destroySandboxCompute(ctx context.Context, rec *MachineRecord) error {
	prov, acc, key, err := s.sandboxAccount(ctx, rec.Sandbox.Account)
	if errors.Is(err, kit.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var ids []string
	if rec.Sandbox.ProviderSandboxID != nil {
		ids = []string{*rec.Sandbox.ProviderSandboxID}
	} else {
		found, err := prov.List(ctx, key, acc.Config, LabelMachine, rec.ID)
		if err != nil && !errors.Is(err, ErrSandboxCredential) {
			return fmt.Errorf("%w: the sandbox could not be deleted at %s, and nothing was removed: try again (%v)", kit.ErrSandboxProviderError, prov.Describe().Name, err)
		}
		for _, sb := range found {
			if sb.Labels == nil || sb.Labels[LabelMachine] == rec.ID {
				ids = append(ids, sb.ID)
			}
		}
	}
	for _, id := range ids {
		if err := prov.Delete(ctx, key, acc.Config, id); err != nil && !errors.Is(err, ErrSandboxGone) {
			if errors.Is(err, ErrSandboxCredential) {
				slog.Warn("a sandbox was left at its provider: it refused the account's credential", "machine", rec.ID)
				continue
			}
			return fmt.Errorf("%w: the sandbox could not be deleted at %s, and nothing was removed: try again (%v)", kit.ErrSandboxProviderError, prov.Describe().Name, err)
		}
	}
	return nil
}

func (s *MachineService) runTemplateBuild(ctx context.Context, prov SandboxProvider, acc SandboxAccountRecord, rec SandboxTemplateRecord, snapName string, onOutput func(string)) (string, string, error) {
	key := s.openSandboxKey(acc.SealedAPIKey)
	tryKey, _ := kit.RandomHex(6)
	return prov.BuildTemplate(ctx, TemplateBuildParams{
		APIKey:       key,
		Config:       acc.Config,
		AccountID:    acc.ID,
		TemplateID:   rec.ID,
		Name:         rec.Name,
		SnapshotName: snapName,
		Script:       rec.Script,
		// One of its own for each try: nothing of a try that failed is taken for this one.
		IdempotencyKey: snapName + "-" + tryKey,
		Labels: map[string]string{
			LabelAccount:  acc.ID,
			LabelTemplate: rec.ID,
		},
		Binaries: s.binaries,
		OnOutput: onOutput,
	})
}

// touchMachineActivity writes down that the machine was just used.
func (s *MachineService) touchMachineActivity(ctx context.Context, machineID string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	latest, err := s.store.GetMachine(ctx, machineID)
	if err != nil {
		return
	}
	latest.LastActivityAt = s.now().UnixMilli()
	_ = s.store.UpdateMachine(ctx, *latest)
}

func (s *MachineService) openSandboxKey(sealed []byte) protocol.Secret {
	if len(sealed) == 0 {
		return protocol.NewSecret("")
	}
	raw, err := s.sealer.Open(sealed)
	if err != nil {
		return protocol.NewSecret("")
	}
	return protocol.NewSecret(string(raw))
}

func (s *MachineService) toMachineDTO(r MachineRecord) protocol.Machine {
	online := r.Online
	if s.transport != nil {
		online = s.transport.IsOnline(r.ID)
	}
	var current *bool
	if r.Version != nil {
		c := *r.Version == protocol.Version
		current = &c
	}
	return protocol.Machine{
		ID:         r.ID,
		Name:       r.Name,
		Kind:       r.Kind,
		Agents:     r.Agents,
		Enrolled:   r.Enrolled,
		Online:     online,
		OS:         r.OS,
		Arch:       r.Arch,
		Home:       r.Home,
		Hostname:   r.Hostname,
		Version:    r.Version,
		Current:    current,
		Sandbox:    r.Sandbox,
		CreatedAt:  r.CreatedAt,
		EnrolledAt: r.EnrolledAt,
		LastSeenAt: r.LastSeenAt,
	}
}

func (s *MachineService) toSandboxAccountDTO(ctx context.Context, r SandboxAccountRecord) (protocol.SandboxAccount, error) {
	count, err := s.store.CountAccountSandboxes(ctx, r.ID)
	if err != nil {
		return protocol.SandboxAccount{}, err
	}
	cfg := r.Config
	if cfg == nil {
		cfg = map[string]string{}
	}
	return protocol.SandboxAccount{
		ID:        r.ID,
		Provider:  r.Provider,
		Name:      r.Name,
		Account:   r.AccountLabel,
		Config:    cfg,
		Sandboxes: count,
		CreatedAt: r.CreatedAt,
	}, nil
}

func toSandboxTemplateDTO(r SandboxTemplateRecord) protocol.SandboxTemplate {
	return protocol.SandboxTemplate{
		ID:                 r.ID,
		Account:            r.AccountID,
		Name:               r.Name,
		Base:               r.Base,
		ProviderTemplateID: r.ProviderTemplateID,
		Script:             r.Script,
		Status:             r.Status,
		Output:             r.Output,
		Error:              r.Error,
		CreatedAt:          r.CreatedAt,
		FinishedAt:         r.FinishedAt,
	}
}

// timeoutOf is a command's limit as the API gives it: null for none.
func timeoutOf(seconds int) *int {
	if seconds <= 0 {
		return nil
	}
	return &seconds
}

func toMachineCommandDTO(r MachineCommandRecord) protocol.MachineCommand {
	return protocol.MachineCommand{
		ID:        r.ID,
		Machine:   r.MachineID,
		Command:   r.Command,
		Cwd:       r.Cwd,
		Timeout:   timeoutOf(r.Timeout),
		Status:    r.Status,
		Exit:      r.Exit,
		StoppedBy: r.StoppedBy,
		RanMs:     r.RanMs,
		Bytes:     r.Bytes,
		Lines:     r.Lines,
		Tail:      r.Tail,
		Log:       r.Log,
		Error:     r.Error,
		Images:    r.Images,
		StartedAt: r.StartedAt,
		EndedAt:   r.EndedAt,
	}
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	return maps.Clone(in)
}
