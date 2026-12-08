package core

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	enrolTokenTTL     = 30 * time.Minute
	maxFileChunkBytes = protocol.BundleFilePartBytes // 8 MiB
)

// MachineService manages connected machines, Ed25519 enrollment, direct commands/files,
// sandbox providers/accounts/templates/sandboxes, coalesced auto-wake, and idle sleep.
type MachineService struct {
	store     Store
	sealer    Sealer
	transport MachineTransport
	sandboxes *SandboxProviderRegistry
	binaries  MachineBinaryProvider
	audit     AuditRecorder
	serverURL string
	now       func() time.Time

	wakeMu  sync.Mutex
	waking  map[string]chan error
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
	sealer Sealer,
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
	return &MachineService{
		store:     store,
		sealer:    sealer,
		transport: transport,
		sandboxes: sandboxes,
		serverURL: serverURL,
		now:       now,
		waking:    make(map[string]chan error),
		life:      newSandboxLife(),
		direct:    make(map[string]chan struct{}),
	}
}

// SetOps attaches audit logging and bundled machine binary downloads for daemon upgrades.
func (s *MachineService) SetOps(audit AuditRecorder, binaries MachineBinaryProvider) {
	s.audit = audit
	s.binaries = binaries
}

// --- Connected Machines & Enrollment ---

func (s *MachineService) CreateMachine(ctx context.Context, p protocol.Principal, req protocol.CreateMachineRequest) (protocol.MachineTokenResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.MachineTokenResponse{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	name := strings.TrimSpace(req.Name)
	if !isValidSlug(name) {
		return protocol.MachineTokenResponse{}, fmt.Errorf("%w: invalid machine name %q", ErrInvalidRequest, req.Name)
	}
	agents, err := s.resolveAgents(ctx, req.Agents)
	if err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	idHex, err := randomHex(13)
	if err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	rawTok, err := randomHex(24)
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
		EnrolTokenHash: hashToken(rawTok),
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
		return protocol.MachineTokenResponse{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	if rec.Kind != protocol.MachineConnected {
		return protocol.MachineTokenResponse{}, fmt.Errorf("%w: enrollment tokens are only issued for connected machines", ErrConflict)
	}
	rawTok, err := randomHex(24)
	if err != nil {
		return protocol.MachineTokenResponse{}, err
	}
	exp := s.now().Add(enrolTokenTTL).UnixMilli()
	rec.EnrolTokenHash = hashToken(rawTok)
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
func (s *MachineService) Enrol(ctx context.Context, idOrName string, req protocol.EnrolMachineRequest) (protocol.EnrolMachineResponse, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.EnrolMachineResponse{}, err
	}
	nowMs := s.now().UnixMilli()
	if rec.EnrolTokenHash == "" || req.Token == "" || !constantTimeEqual(hashToken(req.Token), rec.EnrolTokenHash) {
		return protocol.EnrolMachineResponse{}, fmt.Errorf("%w: invalid enrollment token", ErrUnauthorized)
	}
	if rec.EnrolExpiresAt != nil && *rec.EnrolExpiresAt <= nowMs {
		return protocol.EnrolMachineResponse{}, fmt.Errorf("%w: enrollment token expired", ErrUnauthorized)
	}
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.PublicKey))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return protocol.EnrolMachineResponse{}, fmt.Errorf("%w: publicKey must be base64-encoded 32-byte Ed25519 key", ErrInvalidRequest)
	}
	rec.Enrolled = true
	rec.PublicKey = pub
	rec.EnrolTokenHash = ""
	rec.EnrolExpiresAt = nil
	rec.EnrolledAt = &nowMs
	if err := s.store.UpdateMachine(ctx, *rec); err != nil {
		return protocol.EnrolMachineResponse{}, err
	}
	return protocol.EnrolMachineResponse{ID: rec.ID}, nil
}

// VerifyDaemonAuth validates an Ed25519 signature over nonce for machineID.
func (s *MachineService) VerifyDaemonAuth(ctx context.Context, idOrName, nonce, sigB64 string) (*MachineRecord, error) {
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	if !rec.Enrolled || len(rec.PublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: machine is not enrolled", ErrUnauthorized)
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: malformed Ed25519 signature", ErrUnauthorized)
	}
	if !ed25519.Verify(ed25519.PublicKey(rec.PublicKey), []byte(nonce), sig) {
		return nil, fmt.Errorf("%w: signature verification failed", ErrUnauthorized)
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

// MachineFilter narrows a list of machines ([MACH-002]).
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
		return protocol.MachineListResponse{}, fmt.Errorf("%w: requires machines:manage or machines:run permission", ErrForbidden)
	}
	if len(f.Agents) > machineListMax || len(f.Actors) > machineListMax {
		return protocol.MachineListResponse{}, fmt.Errorf("%w: at most %d agents and %d actors", ErrInvalidRequest, machineListMax, machineListMax)
	}
	recs, err := s.store.ListMachines(ctx, f.Name, f.Kind, f.Account)
	if err != nil {
		return protocol.MachineListResponse{}, err
	}
	if len(f.Agents) > 0 || len(f.Actors) > 0 {
		agentIDs := make([]string, 0, len(f.Agents))
		for _, a := range f.Agents {
			agent, err := s.store.GetAgent(ctx, a)
			if errors.Is(err, ErrNotFound) {
				return protocol.MachineListResponse{}, fmt.Errorf("%w: there is no agent %s", ErrNotFound, a)
			}
			if err != nil {
				return protocol.MachineListResponse{}, err
			}
			agentIDs = append(agentIDs, agent.ID)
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
		agent, err := s.store.GetAgent(ctx, strings.TrimSpace(a))
		if errors.Is(err, ErrNotFound) {
			return protocol.MachineAgents{}, fmt.Errorf("%w: there is no agent %s", ErrInvalidRequest, a)
		}
		if err != nil {
			return protocol.MachineAgents{}, err
		}
		if !seen[agent.ID] {
			seen[agent.ID] = true
			ids = append(ids, agent.ID)
		}
	}
	return protocol.MachineAgents{IDs: ids}, nil
}

func (s *MachineService) GetMachine(ctx context.Context, p protocol.Principal, idOrName string) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage or machines:run permission", ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.Machine{}, err
	}
	return s.toMachineDTO(*rec), nil
}

func (s *MachineService) UpdateMachine(ctx context.Context, p protocol.Principal, idOrName string, req protocol.UpdateMachineRequest) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.Machine{}, err
	}
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if !isValidSlug(n) {
			return protocol.Machine{}, fmt.Errorf("%w: invalid machine name %q", ErrInvalidRequest, *req.Name)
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
			return protocol.Machine{}, fmt.Errorf("%w: idleTimeoutSeconds applies only to sandboxes", ErrInvalidRequest)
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
		return fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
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

// UpgradeMachine upgrades a single online machine daemon to the server's current version ([SRV-023]).
func (s *MachineService) UpgradeMachine(ctx context.Context, p protocol.Principal, idOrName string) (protocol.MachineUpdate, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermOpsManage) {
		return protocol.MachineUpdate{}, fmt.Errorf("%w: requires machines:manage or ops:manage permission", ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineUpdate{}, err
	}
	if s.transport == nil || !s.transport.IsOnline(rec.ID) {
		return protocol.MachineUpdate{}, fmt.Errorf("%w: machine %q is offline", ErrMachineOffline, rec.Name)
	}
	upd := s.upgradeOneOnline(ctx, p, rec)
	return upd, nil
}

// BulkUpgradeMachines upgrades all outdated online machines to the server's current version ([SRV-023]).
func (s *MachineService) BulkUpgradeMachines(ctx context.Context, p protocol.Principal) (protocol.BulkMachineUpgradeResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermOpsManage) {
		return protocol.BulkMachineUpgradeResponse{}, fmt.Errorf("%w: requires machines:manage or ops:manage permission", ErrForbidden)
	}
	recs, err := s.store.ListMachines(ctx, "", "", "")
	if err != nil {
		return protocol.BulkMachineUpgradeResponse{}, err
	}
	items := make([]protocol.MachineUpdate, 0)
	for i := range recs {
		r := &recs[i]
		if s.transport == nil || !s.transport.IsOnline(r.ID) {
			continue
		}
		if r.Version != nil && *r.Version == protocol.Version {
			continue
		}
		items = append(items, s.upgradeOneOnline(ctx, p, r))
	}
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

// --- Direct Commands & Chunked Files ---

func (s *MachineService) RunDirectCommand(ctx context.Context, p protocol.Principal, idOrName string, req protocol.RunMachineCommandRequest) (protocol.MachineCommand, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineCommand{}, fmt.Errorf("%w: requires machines:run permission", ErrForbidden)
	}
	if strings.TrimSpace(req.Command) == "" {
		return protocol.MachineCommand{}, fmt.Errorf("%w: command is required", ErrInvalidRequest)
	}
	cwd := req.Cwd
	if cwd == "" {
		cwd = "~"
	}
	if !strings.HasPrefix(cwd, "/") && cwd != "~" && !strings.HasPrefix(cwd, "~/") {
		return protocol.MachineCommand{}, fmt.Errorf("%w: cwd is a path that starts with / or ~", ErrInvalidRequest)
	}
	if req.Timeout < 0 {
		return protocol.MachineCommand{}, fmt.Errorf("%w: timeout is a number of seconds", ErrInvalidRequest)
	}
	wait := protocol.CommandWaitDefault
	if req.Wait != nil {
		wait = *req.Wait
	}
	if wait < 0 || wait > protocol.CommandWaitMax {
		return protocol.MachineCommand{}, fmt.Errorf("%w: wait is from 0 to %d seconds", ErrInvalidRequest, protocol.CommandWaitMax)
	}
	rec, err := s.ensureOnline(ctx, idOrName)
	if err != nil {
		return protocol.MachineCommand{}, err
	}

	cmdID, err := s.store.NextMachineCommandID(ctx, rec.ID)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	cmdRec := MachineCommandRecord{
		ID:        cmdID,
		MachineID: rec.ID,
		Command:   req.Command,
		Cwd:       cwd,
		Timeout:   req.Timeout,
		// Until its machine has said that it has it.
		Status:    "starting",
		StartedAt: s.now().UnixMilli(),
	}
	if err := s.store.CreateMachineCommand(ctx, cmdRec); err != nil {
		return protocol.MachineCommand{}, err
	}
	// It goes on, and its ending is stored, whether or not this call is still waiting for it.
	s.waitDirect(rec.ID, cmdID, func(ctx context.Context) (MachineExecResult, error) {
		return s.ExecOnMachine(ctx, rec.ID, MachineExecRequest{
			CmdID:     cmdID,
			Command:   req.Command,
			Cwd:       cwd,
			TimeoutMs: int64(req.Timeout) * 1000,
			OnStarted: func(log string) { s.directStarted(rec.ID, cmdID, log) },
		})
	})
	return s.waitedDirect(ctx, rec.ID, cmdID, cmdRec, time.Duration(wait)*time.Second)
}

// directStarted marks a direct command its machine has said it has: running, with its log.
func (s *MachineService) directStarted(machineID, cmdID, log string) {
	s.changing.Lock()
	defer s.changing.Unlock()
	cmd, err := s.store.GetMachineCommand(context.Background(), machineID, cmdID)
	if err != nil || cmd.Status != "starting" {
		return
	}
	cmd.Status = "running"
	cmd.Log = log
	_ = s.store.UpdateMachineCommand(context.Background(), *cmd)
}

// waitedDirect is a direct command once it has ended, or as it stands after wait, or when the
// caller goes. One that has not ended is given with the end of what it has written so far.
func (s *MachineService) waitedDirect(ctx context.Context, machineID, cmdID string, given MachineCommandRecord, wait time.Duration) (protocol.MachineCommand, error) {
	s.directMu.Lock()
	done := s.direct[machineID+"/"+cmdID]
	s.directMu.Unlock()
	if done != nil && wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	cmd, err := s.directCommand(machineID, cmdID, given)
	if err != nil || (cmd.Status != "starting" && cmd.Status != "running") {
		return cmd, err
	}
	// The end of its output is kept once it ends: until then, it is read from its log.
	if cmd.Log != "" && s.transport != nil {
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if _, size, err := s.transport.ReadFile(readCtx, machineID, cmd.Log, 0, 1); err == nil {
			from := max(0, size-protocol.RunningOutputBytes)
			if data, _, err := s.transport.ReadFile(readCtx, machineID, cmd.Log, from, protocol.RunningOutputBytes); err == nil {
				output := strings.ToValidUTF8(string(data), "\uFFFD")
				cmd.Output = &output
			}
		}
	}
	return cmd, nil
}

// directCommand is a direct command as it is stored, or as it was given when it cannot be read.
func (s *MachineService) directCommand(machineID, cmdID string, given MachineCommandRecord) (protocol.MachineCommand, error) {
	if stored, err := s.store.GetMachineCommand(context.Background(), machineID, cmdID); err == nil {
		return toMachineCommandDTO(*stored), nil
	}
	return toMachineCommandDTO(given), nil
}

// waitDirect waits, in the background, for a direct command's ending, and stores it. What it
// gives is closed once it is stored.
func (s *MachineService) waitDirect(machineID, cmdID string, wait func(ctx context.Context) (MachineExecResult, error)) <-chan struct{} {
	key := machineID + "/" + cmdID
	s.directMu.Lock()
	if done, ok := s.direct[key]; ok {
		s.directMu.Unlock()
		return done
	}
	done := make(chan struct{})
	s.direct[key] = done
	s.directMu.Unlock()
	go func() {
		defer func() {
			s.directMu.Lock()
			delete(s.direct, key)
			s.directMu.Unlock()
			close(done)
		}()
		res, err := wait(context.Background())
		ctx := context.Background()
		s.changing.Lock()
		defer s.changing.Unlock()
		cmd, gErr := s.store.GetMachineCommand(ctx, machineID, cmdID)
		if gErr != nil {
			return
		}
		endMs := s.now().UnixMilli()
		cmd.EndedAt = &endMs
		switch {
		case errors.Is(err, ErrCommandLost):
			cmd.Status = protocol.CommandLost
			cmd.Error = err.Error()
		case err != nil:
			cmd.Status = "failed"
			cmd.Error = err.Error()
		default:
			exit := res.Exit
			cmd.Status = res.Status
			if cmd.Status == "" {
				cmd.Status = protocol.CommandExited
			}
			cmd.StoppedBy = res.StoppedBy
			cmd.Exit = &exit
			cmd.RanMs = res.RanMs
			cmd.Bytes = res.Bytes
			cmd.Lines = res.Lines
			cmd.Tail = res.Tail
			cmd.Log = res.Log
			cmd.Images = res.Images
		}
		_ = s.store.UpdateMachineCommand(ctx, *cmd)
	}()
	return done
}

// ResumeCommands waits again for the direct commands that had not ended when the engine
// stopped: their machines say on their next connection how each ended, or that it is lost
// ([MACH-016]). Called before daemons can connect.
func (s *MachineService) ResumeCommands(ctx context.Context) error {
	if s.transport == nil {
		return nil
	}
	machines, err := s.store.ListMachines(ctx, "", "", "")
	if err != nil {
		return err
	}
	for _, m := range machines {
		cmds, err := s.store.ListMachineCommands(ctx, m.ID, 1000)
		if err != nil {
			return err
		}
		for _, c := range cmds {
			if c.Status != "running" && c.Status != "starting" {
				continue
			}
			machineID, cmdID := m.ID, c.ID
			s.waitDirect(machineID, cmdID, func(ctx context.Context) (MachineExecResult, error) {
				return s.AwaitOnMachine(ctx, machineID, protocol.DaemonOwnActor, cmdID)
			})
		}
	}
	return nil
}

func (s *MachineService) ListDirectCommands(ctx context.Context, p protocol.Principal, idOrName string, limit int) (protocol.MachineCommandListResponse, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineCommandListResponse{}, fmt.Errorf("%w: requires machines:run permission", ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineCommandListResponse{}, err
	}
	limit = clampLimit(limit)
	recs, err := s.store.ListMachineCommands(ctx, rec.ID, limit)
	if err != nil {
		return protocol.MachineCommandListResponse{}, err
	}
	items := make([]protocol.MachineCommand, 0, len(recs))
	for _, r := range recs {
		items = append(items, toMachineCommandDTO(r))
	}
	return protocol.MachineCommandListResponse{Items: items}, nil
}

// GetDirectCommand is a direct command, once it has ended or as it stands after wait.
func (s *MachineService) GetDirectCommand(ctx context.Context, p protocol.Principal, idOrName, cmdID string, wait int) (protocol.MachineCommand, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineCommand{}, fmt.Errorf("%w: requires machines:run permission", ErrForbidden)
	}
	if wait < 0 || wait > protocol.CommandWaitMax {
		return protocol.MachineCommand{}, fmt.Errorf("%w: wait is from 0 to %d seconds", ErrInvalidRequest, protocol.CommandWaitMax)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	cmd, err := s.store.GetMachineCommand(ctx, rec.ID, cmdID)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	return s.waitedDirect(ctx, rec.ID, cmdID, *cmd, time.Duration(wait)*time.Second)
}

// StopDirectCommand asks a direct command to stop, and gives it once it has ended, or as it
// stands after CommandStopWait. A machine that is not connected is asked when it connects.
func (s *MachineService) StopDirectCommand(ctx context.Context, p protocol.Principal, idOrName, cmdID string) (protocol.MachineCommand, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineCommand{}, fmt.Errorf("%w: requires machines:run permission", ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	cmd, err := s.store.GetMachineCommand(ctx, rec.ID, cmdID)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	if cmd.Status != "running" && cmd.Status != "starting" {
		return toMachineCommandDTO(*cmd), nil
	}
	// The asking is kept, and sent again when the machine connects: its ending arrives as
	// every ending does.
	wait := time.Duration(protocol.CommandStopWait) * time.Second
	if s.transport == nil || s.transport.StopCommand(ctx, rec.ID, protocol.DaemonOwnActor, cmdID) != nil {
		// A machine that is not connected ends nothing until it is: the command still runs.
		wait = 0
	}
	return s.waitedDirect(ctx, rec.ID, cmdID, *cmd, wait)
}

func (s *MachineService) ReadMachineFile(ctx context.Context, p protocol.Principal, idOrName, path string, from, max int64) ([]byte, int64, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return nil, 0, fmt.Errorf("%w: requires machines:run permission", ErrForbidden)
	}
	return s.ReadFileInternal(ctx, idOrName, path, from, max)
}

func (s *MachineService) WriteMachineFile(ctx context.Context, p protocol.Principal, idOrName, path string, from int64, data []byte) (protocol.MachineFileWriteResponse, error) {
	if !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineFileWriteResponse{}, fmt.Errorf("%w: requires machines:run permission", ErrForbidden)
	}
	size, err := s.WriteFileInternal(ctx, idOrName, path, from, data)
	if err != nil {
		return protocol.MachineFileWriteResponse{}, err
	}
	return protocol.MachineFileWriteResponse{Path: path, Size: size}, nil
}

// --- Engine-Internal Machine Ops (used by Harness bash + workerd ctx.machine.read/write) ---

func (s *MachineService) ExecOnMachine(ctx context.Context, idOrName string, req MachineExecRequest) (MachineExecResult, error) {
	rec, err := s.ensureOnline(ctx, idOrName)
	if err != nil {
		return MachineExecResult{}, err
	}
	// Counted while it runs: a sandbox's idle time is put off until it ends ([MACH-011]).
	s.commandStarted(rec.ID)
	defer s.commandEnded(rec.ID)
	s.touchMachineActivity(ctx, rec.ID)
	res, err := s.transport.RunCommand(ctx, rec.ID, req)
	s.touchMachineActivity(ctx, rec.ID)
	return res, err
}

// AwaitOnMachine waits for the ending of a command asked for before, as by an engine that
// restarted since ([MACH-016]).
func (s *MachineService) AwaitOnMachine(ctx context.Context, machineID, actorID, cmdID string) (MachineExecResult, error) {
	if s.transport == nil {
		return MachineExecResult{}, fmt.Errorf("%w: machine runtime unavailable", ErrUnavailable)
	}
	s.commandStarted(machineID)
	defer s.commandEnded(machineID)
	return s.transport.AwaitCommand(ctx, machineID, actorID, cmdID)
}

// StopCommandInternal asks for an actor's command to be stopped: the asking is kept until its
// machine connects.
func (s *MachineService) StopCommandInternal(ctx context.Context, idOrName, actorID, cmdID string) {
	if s.transport == nil {
		return
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return
	}
	_ = s.transport.StopCommand(ctx, rec.ID, actorID, cmdID)
}

func (s *MachineService) ReadFileInternal(ctx context.Context, idOrName, path string, from, max int64) ([]byte, int64, error) {
	if strings.TrimSpace(path) == "" {
		return nil, 0, fmt.Errorf("%w: path is required", ErrInvalidRequest)
	}
	if max <= 0 || max > maxFileChunkBytes {
		max = maxFileChunkBytes
	}
	rec, err := s.ensureOnline(ctx, idOrName)
	if err != nil {
		return nil, 0, err
	}
	s.commandStarted(rec.ID)
	defer s.commandEnded(rec.ID)
	s.touchMachineActivity(ctx, rec.ID)
	return s.transport.ReadFile(ctx, rec.ID, path, from, max)
}

func (s *MachineService) WriteFileInternal(ctx context.Context, idOrName, path string, from int64, data []byte) (int64, error) {
	if strings.TrimSpace(path) == "" {
		return 0, fmt.Errorf("%w: path is required", ErrInvalidRequest)
	}
	if len(data) > maxFileChunkBytes {
		return 0, fmt.Errorf("%w: file chunk exceeds 8 MiB limit", ErrTooLarge)
	}
	rec, err := s.ensureOnline(ctx, idOrName)
	if err != nil {
		return 0, err
	}
	s.commandStarted(rec.ID)
	defer s.commandEnded(rec.ID)
	s.touchMachineActivity(ctx, rec.ID)
	return s.transport.WriteFile(ctx, rec.ID, path, from, data)
}

// --- Sandbox Providers, Accounts, Templates & Sandboxes ---

func (s *MachineService) ListSandboxProviders() []protocol.SandboxProvider {
	return s.sandboxes.ListSpecs()
}

func (s *MachineService) GetSandboxProvider(id string) (protocol.SandboxProvider, error) {
	p, ok := s.sandboxes.Get(id)
	if !ok {
		return protocol.SandboxProvider{}, fmt.Errorf("%w: sandbox provider %q not found", ErrNotFound, id)
	}
	return p.Spec(), nil
}

func (s *MachineService) CreateSandboxAccount(ctx context.Context, p protocol.Principal, req protocol.CreateSandboxAccountRequest) (protocol.SandboxAccount, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	prov, ok := s.sandboxes.Get(req.Provider)
	if !ok {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: sandbox provider %q not found", ErrNotFound, req.Provider)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: sandbox account name is required", ErrInvalidRequest)
	}
	spec := prov.Spec()
	if spec.Auth == "api_key" && strings.TrimSpace(req.APIKey) == "" {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: apiKey is required for provider %q", ErrInvalidRequest, req.Provider)
	}

	label, err := prov.WhoAmI(ctx, protocol.NewSecret(req.APIKey), req.Config)
	if err != nil {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: %v", ErrSandboxProviderError, err)
	}

	var sealed []byte
	if req.APIKey != "" {
		sealed, err = s.sealer.Seal([]byte(req.APIKey))
		if err != nil {
			return protocol.SandboxAccount{}, err
		}
	}
	idHex, _ := randomHex(13)
	var labelPtr *string
	if label != "" {
		labelPtr = &label
	}
	nowMs := s.now().UnixMilli()
	rec := SandboxAccountRecord{
		ID:           "sba_" + idHex,
		Provider:     req.Provider,
		Name:         name,
		AccountLabel: labelPtr,
		Config:       cloneStringMap(req.Config),
		SealedAPIKey: sealed,
		CreatedAt:    nowMs,
	}
	if err := s.store.CreateSandboxAccount(ctx, rec); err != nil {
		return protocol.SandboxAccount{}, err
	}

	// Its base, built in the background while it is new ([MACH-010]). One that cannot be built
	// yet is built when a sandbox asks for it.
	if buildsTemplates(prov) && s.canBuild(prov) {
		if _, err := s.startTemplateBuild(ctx, prov, rec, baseTemplateName, true, protocol.SandboxTemplateSource{Type: "script"}); err != nil {
			slog.Warn("the base template of a new sandbox account could not be started", "account", rec.ID, "error", err)
		}
	}
	return s.toSandboxAccountDTO(ctx, rec)
}

func (s *MachineService) ListSandboxAccounts(ctx context.Context, p protocol.Principal, provider string) (protocol.SandboxAccountListResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxAccountListResponse{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	recs, err := s.store.ListSandboxAccounts(ctx, provider)
	if err != nil {
		return protocol.SandboxAccountListResponse{}, err
	}
	items := make([]protocol.SandboxAccount, 0, len(recs))
	for _, r := range recs {
		dto, err := s.toSandboxAccountDTO(ctx, r)
		if err != nil {
			return protocol.SandboxAccountListResponse{}, err
		}
		items = append(items, dto)
	}
	return protocol.SandboxAccountListResponse{Items: items}, nil
}

func (s *MachineService) GetSandboxAccount(ctx context.Context, p protocol.Principal, idOrName string) (protocol.SandboxAccount, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	rec, err := s.store.GetSandboxAccount(ctx, idOrName)
	if err != nil {
		return protocol.SandboxAccount{}, err
	}
	return s.toSandboxAccountDTO(ctx, *rec)
}

func (s *MachineService) UpdateSandboxAccount(ctx context.Context, p protocol.Principal, idOrName string, req protocol.UpdateSandboxAccountRequest) (protocol.SandboxAccount, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	rec, err := s.store.GetSandboxAccount(ctx, idOrName)
	if err != nil {
		return protocol.SandboxAccount{}, err
	}
	prov, ok := s.sandboxes.Get(rec.Provider)
	if !ok {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: sandbox provider unavailable", ErrUnavailable)
	}
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if n == "" {
			return protocol.SandboxAccount{}, fmt.Errorf("%w: name cannot be empty", ErrInvalidRequest)
		}
		rec.Name = n
	}
	needVerify := false
	rawKey := ""
	if req.APIKey != nil {
		rawKey = *req.APIKey
		needVerify = true
	}
	if req.Config != nil {
		rec.Config = cloneStringMap(req.Config)
		needVerify = true
	}
	if needVerify {
		if rawKey == "" && len(rec.SealedAPIKey) > 0 {
			opened, err := s.sealer.Open(rec.SealedAPIKey)
			if err != nil {
				return protocol.SandboxAccount{}, err
			}
			rawKey = string(opened)
		}
		label, err := prov.WhoAmI(ctx, protocol.NewSecret(rawKey), rec.Config)
		if err != nil {
			return protocol.SandboxAccount{}, fmt.Errorf("%w: %v", ErrSandboxProviderError, err)
		}
		if label != "" {
			rec.AccountLabel = &label
		}
		if req.APIKey != nil {
			rec.SealedAPIKey, err = s.sealer.Seal([]byte(rawKey))
			if err != nil {
				return protocol.SandboxAccount{}, err
			}
		}
	}
	if err := s.store.UpdateSandboxAccount(ctx, *rec); err != nil {
		return protocol.SandboxAccount{}, err
	}
	return s.toSandboxAccountDTO(ctx, *rec)
}

func (s *MachineService) DeleteSandboxAccount(ctx context.Context, p protocol.Principal, idOrName string) error {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	rec, err := s.store.GetSandboxAccount(ctx, idOrName)
	if err != nil {
		return err
	}
	sbCount, err := s.store.CountAccountSandboxes(ctx, rec.ID)
	if err != nil {
		return err
	}
	if sbCount > 0 {
		return fmt.Errorf("%w: account still has %d active sandbox(es)", ErrConflict, sbCount)
	}
	tpls, err := s.store.ListSandboxTemplates(ctx, rec.ID)
	if err != nil {
		return err
	}
	for _, tpl := range tpls {
		if !tpl.Base {
			return fmt.Errorf("%w: delete custom template %q before deleting account", ErrConflict, tpl.Name)
		}
	}
	if prov, ok := s.sandboxes.Get(rec.Provider); ok {
		for i := range tpls {
			if err := s.removeTemplate(ctx, prov, *rec, &tpls[i]); err != nil {
				return err
			}
		}
	} else {
		for i := range tpls {
			s.stopTemplateBuild(tpls[i].ID)
		}
	}
	return s.store.DeleteSandboxAccount(ctx, rec.ID)
}

func (s *MachineService) ListSandboxTemplates(ctx context.Context, p protocol.Principal, accountIDOrName string) (protocol.SandboxTemplateListResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxTemplateListResponse{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return protocol.SandboxTemplateListResponse{}, err
	}
	recs, err := s.store.ListSandboxTemplates(ctx, acc.ID)
	if err != nil {
		return protocol.SandboxTemplateListResponse{}, err
	}
	items := make([]protocol.SandboxTemplate, 0, len(recs))
	for _, r := range recs {
		items = append(items, toSandboxTemplateDTO(r))
	}
	return protocol.SandboxTemplateListResponse{Items: items}, nil
}

func (s *MachineService) CreateSandboxTemplate(ctx context.Context, p protocol.Principal, accountIDOrName string, req protocol.CreateSandboxTemplateRequest) (protocol.SandboxTemplate, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	prov, ok := s.sandboxes.Get(acc.Provider)
	if !ok {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: sandbox provider unavailable", ErrUnavailable)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: template name is required", ErrInvalidRequest)
	}
	var src protocol.SandboxTemplateSource
	switch {
	case req.Script != "" && req.Image == "":
		src = protocol.SandboxTemplateSource{Type: "script", Script: req.Script}
	case req.Image != "" && req.Script == "":
		src = protocol.SandboxTemplateSource{Type: "image", Image: req.Image}
	default:
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: specify exactly one of script or image", ErrInvalidRequest)
	}
	if !buildsTemplates(prov) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: this server builds no templates at %s", ErrInvalidRequest, prov.Spec().Name)
	}
	if !s.canBuild(prov) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: %s", ErrUnavailable, noLinuxBinary)
	}
	// Built after this call: it is answered with the template as it is building ([MACH-010]).
	rec, err := s.startTemplateBuild(ctx, prov, *acc, name, false, src)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	return toSandboxTemplateDTO(rec), nil
}

func (s *MachineService) GetSandboxTemplate(ctx context.Context, p protocol.Principal, accountIDOrName, tplIDOrName string) (protocol.SandboxTemplate, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	rec, err := s.store.GetSandboxTemplate(ctx, acc.ID, tplIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	return toSandboxTemplateDTO(*rec), nil
}

func (s *MachineService) DeleteSandboxTemplate(ctx context.Context, p protocol.Principal, accountIDOrName, tplIDOrName string) error {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return err
	}
	tpl, err := s.store.GetSandboxTemplate(ctx, acc.ID, tplIDOrName)
	if err != nil {
		return err
	}
	// A build under way is stopped first ([MACH-010]).
	if prov, ok := s.sandboxes.Get(acc.Provider); ok {
		if err := s.removeTemplate(ctx, prov, *acc, tpl); err != nil {
			return err
		}
	} else {
		s.stopTemplateBuild(tpl.ID)
		if err := s.store.DeleteSandboxTemplate(ctx, acc.ID, tpl.ID); err != nil {
			return err
		}
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "sandbox_template.delete", "sandbox_template", tpl.ID, tpl.Name, map[string]any{"account": acc.ID})
	}
	return nil
}

// RebuildSandboxTemplate rebuilds an existing snapshot template with the server's current daemon ([SRV-024]).
func (s *MachineService) RebuildSandboxTemplate(ctx context.Context, p protocol.Principal, accountIDOrName, tplIDOrName string) (protocol.SandboxTemplate, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermOpsManage) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: requires machines:manage or ops:manage permission", ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	tpl, err := s.store.GetSandboxTemplate(ctx, acc.ID, tplIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	prov, ok := s.sandboxes.Get(acc.Provider)
	if !ok {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: sandbox provider unavailable", ErrUnavailable)
	}

	if !buildsTemplates(prov) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: this server builds no templates at %s", ErrInvalidRequest, prov.Spec().Name)
	}
	if !s.canBuild(prov) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: %s", ErrUnavailable, noLinuxBinary)
	}
	s.life.mu.Lock()
	_, under := s.life.building[tpl.ID]
	s.life.mu.Unlock()
	if under || tpl.Status == "building" {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: the template %s is being built", ErrConflict, tpl.Name)
	}
	// Rebuilt after this call. Its snapshot is kept, and sandboxes are made from it, until the
	// new one is saved.
	tpl.Status = "building"
	tpl.Error = nil
	tpl.FinishedAt = nil
	if err := s.store.UpdateSandboxTemplate(ctx, *tpl); err != nil {
		return protocol.SandboxTemplate{}, err
	}
	s.runBuildInBackground(prov, *acc, *tpl, true)
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "sandbox_template.rebuild", "sandbox_template", tpl.ID, tpl.Name, map[string]any{
			"account": acc.ID,
			"version": protocol.Version,
		})
	}
	return toSandboxTemplateDTO(*tpl), nil
}

// checkIdle says what is wrong with a sandbox's idle time, if anything.
func checkIdle(seconds int) error {
	if seconds < protocol.SandboxIdleMin || seconds > protocol.SandboxIdleMax {
		return fmt.Errorf("%w: idleTimeoutSeconds is a whole number from %d to %d", ErrInvalidRequest, protocol.SandboxIdleMin, protocol.SandboxIdleMax)
	}
	return nil
}

// CreateSandbox makes a sandbox, as a machine, and answers once its daemon has connected or
// after the wait. origin is where the request came to: what the daemon connects to, when the
// server was not told where it is reached.
func (s *MachineService) CreateSandbox(ctx context.Context, p protocol.Principal, req protocol.CreateSandboxRequest, origin string) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	idleTimeout := req.IdleTimeoutSeconds
	if idleTimeout == 0 {
		idleTimeout = protocol.SandboxIdleDefault
	}
	if err := checkIdle(idleTimeout); err != nil {
		return protocol.Machine{}, err
	}
	wait := protocol.SandboxWaitDefault
	if req.Wait != nil {
		wait = *req.Wait
	}
	if wait < 0 || wait > protocol.SandboxWaitMax {
		return protocol.Machine{}, fmt.Errorf("%w: wait is from 0 to %d seconds", ErrInvalidRequest, protocol.SandboxWaitMax)
	}
	server := s.serverURL
	if server == "" {
		server = strings.TrimRight(origin, "/")
	}
	if server == "" {
		return protocol.Machine{}, fmt.Errorf("%w: this server does not know where a sandbox reaches it: start it with --public-url", ErrUnavailable)
	}
	agents, err := s.resolveAgents(ctx, req.Agents)
	if err != nil {
		return protocol.Machine{}, err
	}
	acc, err := s.store.GetSandboxAccount(ctx, req.Account)
	if err != nil {
		return protocol.Machine{}, err
	}
	prov, ok := s.sandboxes.Get(acc.Provider)
	if !ok {
		return protocol.Machine{}, fmt.Errorf("%w: sandbox provider unavailable", ErrUnavailable)
	}

	if v, ok := prov.(SizeValidator); ok {
		if err := v.ValidateSize(req.Size); err != nil {
			return protocol.Machine{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
	}

	idHex, _ := randomHex(13)
	machineID := "mch_" + idHex
	name := strings.TrimSpace(req.Name)
	if name == "" {
		suffix, _ := randomHex(4)
		name = "sandbox-" + suffix
	} else if !isValidSlug(name) {
		return protocol.Machine{}, fmt.Errorf("%w: invalid sandbox name %q", ErrInvalidRequest, req.Name)
	}

	var tplID *string
	var provTplID string
	if req.Template != "" {
		tpl, err := s.store.GetSandboxTemplate(ctx, acc.ID, req.Template)
		if err != nil {
			return protocol.Machine{}, err
		}
		// One being rebuilt still has the snapshot it had.
		if tpl.ProviderTemplateID == nil || (tpl.Status != "ready" && tpl.Status != "building") {
			if tpl.Status == "building" {
				return protocol.Machine{}, fmt.Errorf("%w: the template %s is still being built", ErrConflict, tpl.Name)
			}
			return protocol.Machine{}, fmt.Errorf("%w: the template %s failed to build: build it again", ErrConflict, tpl.Name)
		}
		id := tpl.ID
		tplID = &id
		provTplID = *tpl.ProviderTemplateID
	} else if buildsTemplates(prov) {
		// What it is made from has the daemon in it: the account's base.
		base, err := s.baseTemplate(ctx, prov, *acc)
		if err != nil {
			return protocol.Machine{}, err
		}
		id := base.ID
		tplID = &id
		provTplID = *base.ProviderTemplateID
	}

	rawTok, _ := randomHex(24)
	now := s.now()
	exp := now.Add(enrolTokenTTL).UnixMilli()
	rec := MachineRecord{
		ID:             machineID,
		Name:           name,
		Kind:           protocol.MachineSandbox,
		Agents:         agents,
		EnrolTokenHash: hashToken(rawTok),
		EnrolExpiresAt: &exp,
		Sandbox: &protocol.SandboxDetails{
			Account:            acc.ID,
			Provider:           acc.Provider,
			Template:           tplID,
			Size:               req.Size,
			IdleTimeoutSeconds: idleTimeout,
			State:              protocol.SandboxStarting,
		},
		CreatedAt:      now.UnixMilli(),
		LastActivityAt: now.UnixMilli(),
	}
	if err := s.store.CreateMachine(ctx, rec); err != nil {
		return protocol.Machine{}, err
	}

	// Its idle time starts when the provider handles the create: one counted from before is never later.
	asked := s.now()
	provSandboxID, err := prov.Create(ctx, SandboxCreateParams{
		MachineID:          machineID,
		AccountID:          acc.ID,
		Name:               name,
		TemplateID:         provTplID,
		Size:               req.Size,
		IdleTimeoutSeconds: idleTimeout,
		IdempotencyKey:     machineID,
		Labels: map[string]string{
			LabelMachine: machineID,
			LabelAccount: acc.ID,
		},
		Provision: SandboxProvisionPayload{
			ServerURL: server,
			MachineID: machineID,
			Token:     rawTok,
		},
		APIKey: s.openSandboxKey(acc.SealedAPIKey),
		Config: acc.Config,
	})
	if err != nil {
		// The machine never had a sandbox. If the provider made one all the same, and its answer
		// was lost, it is found by its label and deleted; nothing can enrol as it either way: what
		// it would enrol with goes with the machine.
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		s.deleteLeftovers(cleanCtx, prov, *acc, s.openSandboxKey(acc.SealedAPIKey), LabelMachine, machineID)
		cancel()
		_ = s.store.DeleteMachine(ctx, machineID)
		return protocol.Machine{}, fmt.Errorf("%w: %v", ErrSandboxProviderError, err)
	}

	// One removed while it was being made has its sandbox deleted with it.
	// What its daemon wrote of it meanwhile (its enrolment, that it is online) is kept.
	s.stateMu.Lock()
	latest, gone := s.store.GetMachine(ctx, machineID)
	if gone == nil && latest.Sandbox != nil {
		latest.Sandbox.ProviderSandboxID = &provSandboxID
		latest.Sandbox.State = protocol.SandboxRunning
		_ = s.store.UpdateMachine(ctx, *latest)
	}
	s.stateMu.Unlock()
	if errors.Is(gone, ErrNotFound) {
		_ = prov.Delete(context.WithoutCancel(ctx), s.openSandboxKey(acc.SealedAPIKey), acc.Config, provSandboxID)
		return protocol.Machine{}, fmt.Errorf("%w: the sandbox was removed while it was being made", ErrNotFound)
	}
	s.setDeadline(machineID, asked.Add(time.Duration(idleTimeout)*time.Second))

	if wait > 0 && s.transport != nil {
		waitCtx, cancel := context.WithTimeout(ctx, time.Duration(wait)*time.Second)
		defer cancel()
		_ = s.transport.WaitOnline(waitCtx, machineID, time.Time{})
	}
	if refreshed, err := s.store.GetMachine(ctx, machineID); err == nil {
		rec = *refreshed
	}
	return s.toMachineDTO(rec), nil
}

func (s *MachineService) StartSandbox(ctx context.Context, p protocol.Principal, idOrName string, req protocol.StartSandboxRequest) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.Machine{}, err
	}
	if rec.Kind != protocol.MachineSandbox || rec.Sandbox == nil {
		return protocol.Machine{}, fmt.Errorf("%w: start is only supported for sandbox machines", ErrConflict)
	}
	if rec.Sandbox.ProviderSandboxID == nil {
		return protocol.Machine{}, fmt.Errorf("%w: the sandbox is still being made", ErrConflict)
	}
	if err := s.wakeSandbox(ctx, rec); err != nil {
		return protocol.Machine{}, err
	}
	refreshed, _ := s.store.GetMachine(ctx, rec.ID)
	if refreshed != nil {
		rec = refreshed
	}
	return s.toMachineDTO(*rec), nil
}

func (s *MachineService) StopSandbox(ctx context.Context, p protocol.Principal, idOrName string) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.Machine{}, err
	}
	if rec.Kind != protocol.MachineSandbox || rec.Sandbox == nil {
		return protocol.Machine{}, fmt.Errorf("%w: stop is only supported for sandbox machines", ErrConflict)
	}
	if rec.Sandbox.ProviderSandboxID != nil {
		prov, acc, key, err := s.sandboxAccount(ctx, rec.Sandbox.Account)
		if err != nil {
			return protocol.Machine{}, err
		}
		err = s.exclusive(rec.ID, func() error { return s.stopSandboxLocked(ctx, prov, acc, key, rec) })
		if err != nil && !errors.Is(err, ErrSandboxGone) {
			return protocol.Machine{}, fmt.Errorf("%w: %v", ErrSandboxProviderError, err)
		}
	}
	refreshed, _ := s.store.GetMachine(ctx, rec.ID)
	if refreshed != nil {
		rec = refreshed
	}
	return s.toMachineDTO(*rec), nil
}

// --- Internal helpers ---

func (s *MachineService) ensureOnline(ctx context.Context, idOrName string) (*MachineRecord, error) {
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	// A sandbox that is not connected, or whose idle time is close to running out, is woken
	// first, and kept up ([MACH-011]). One that is connected, with an idle time far from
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
	return nil, fmt.Errorf("%w: machine %q is offline", ErrMachineOffline, rec.Name)
}

// wakeSandbox wakes a sandbox once for every command that asks at the same time, in its turn
// with whatever else is asked of its provider.
func (s *MachineService) wakeSandbox(ctx context.Context, rec *MachineRecord) error {
	s.wakeMu.Lock()
	if ch, inFlight := s.waking[rec.ID]; inFlight {
		s.wakeMu.Unlock()
		select {
		case err := <-ch:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	doneCh := make(chan error, 1)
	s.waking[rec.ID] = doneCh
	s.wakeMu.Unlock()

	err := s.exclusive(rec.ID, func() error { return s.doWakeSandbox(ctx, rec) })

	s.wakeMu.Lock()
	delete(s.waking, rec.ID)
	s.wakeMu.Unlock()
	doneCh <- err
	close(doneCh)
	return err
}

// destroySandboxCompute deletes a sandbox at its provider, disk included. One whose create was
// never answered, though the provider may have made it, is found by its label. When the
// provider cannot be asked nothing is removed, to be deleted again; one whose account's
// credential the provider refuses is left at the provider.
func (s *MachineService) destroySandboxCompute(ctx context.Context, rec *MachineRecord) error {
	prov, acc, key, err := s.sandboxAccount(ctx, rec.Sandbox.Account)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var ids []string
	if rec.Sandbox.ProviderSandboxID != nil {
		ids = []string{*rec.Sandbox.ProviderSandboxID}
	} else if lister, ok := prov.(SandboxLister); ok {
		found, err := lister.List(ctx, key, acc.Config, LabelMachine, rec.ID)
		if err != nil && !errors.Is(err, ErrSandboxCredential) {
			return fmt.Errorf("%w: the sandbox could not be deleted at %s, and nothing was removed: try again (%v)", ErrSandboxProviderError, prov.Spec().Name, err)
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
			return fmt.Errorf("%w: the sandbox could not be deleted at %s, and nothing was removed: try again (%v)", ErrSandboxProviderError, prov.Spec().Name, err)
		}
	}
	return nil
}

func (s *MachineService) runTemplateBuild(ctx context.Context, prov SandboxProvider, acc SandboxAccountRecord, rec SandboxTemplateRecord, snapName string, onOutput func(string)) (string, string, error) {
	key := s.openSandboxKey(acc.SealedAPIKey)
	if rb, ok := prov.(RichTemplateBuilder); ok {
		tryKey, _ := randomHex(6)
		return rb.BuildTemplateWithParams(ctx, TemplateBuildParams{
			APIKey:       key,
			Config:       acc.Config,
			AccountID:    acc.ID,
			TemplateID:   rec.ID,
			Name:         rec.Name,
			SnapshotName: snapName,
			Source:       rec.Source,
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
	return prov.BuildTemplate(ctx, key, acc.Config, rec.Name, rec.Source)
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
		Source:             r.Source,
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
