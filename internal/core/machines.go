package core

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	enrolTokenTTL       = 30 * time.Minute
	defaultIdleTimeoutS = 1800
	maxFileChunkBytes   = protocol.BundleFilePartBytes // 8 MiB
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

	wakeMu   sync.Mutex
	waking   map[string]chan error
	wakeWait time.Duration
	stateMu  sync.Mutex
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
		wakeWait:  15 * time.Second,
	}
}

// SetServerURL sets the external URL embedded in sandbox provision payloads.
func (s *MachineService) SetServerURL(u string) { s.serverURL = strings.TrimRight(u, "/") }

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

func (s *MachineService) ListMachines(ctx context.Context, p protocol.Principal, name, kind, account string) (protocol.MachineListResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermMachinesRun) {
		return protocol.MachineListResponse{}, fmt.Errorf("%w: requires machines:manage or machines:run permission", ErrForbidden)
	}
	recs, err := s.store.ListMachines(ctx, name, kind, account)
	if err != nil {
		return protocol.MachineListResponse{}, err
	}
	items := make([]protocol.Machine, 0, len(recs))
	for _, r := range recs {
		items = append(items, s.toMachineDTO(r))
	}
	return protocol.MachineListResponse{Items: items}, nil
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
	if req.IdleTimeoutSeconds != nil {
		if rec.Kind != protocol.MachineSandbox || rec.Sandbox == nil {
			return protocol.Machine{}, fmt.Errorf("%w: idleTimeoutSeconds applies only to sandboxes", ErrInvalidRequest)
		}
		if *req.IdleTimeoutSeconds <= 0 {
			return protocol.Machine{}, fmt.Errorf("%w: idleTimeoutSeconds must be positive", ErrInvalidRequest)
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
	if rec.Kind == protocol.MachineSandbox && rec.Sandbox != nil && rec.Sandbox.ProviderSandboxID != nil {
		if err := s.destroySandboxCompute(ctx, rec.Sandbox); err != nil && !force {
			return fmt.Errorf("%w: %v", ErrSandboxProviderError, err)
		}
	}
	if s.transport != nil {
		s.transport.Disconnect(rec.ID)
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
	dlURL := strings.TrimRight(s.serverURL, "/") + "/downloads/machine/" + osName + "/" + arch + "/acentric-machine"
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
	rec, err := s.ensureOnline(ctx, idOrName)
	if err != nil {
		return protocol.MachineCommand{}, err
	}

	cmdID, err := s.store.NextMachineCommandID(ctx, rec.ID)
	if err != nil {
		return protocol.MachineCommand{}, err
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 60
	}
	nowMs := s.now().UnixMilli()
	cmdRec := MachineCommandRecord{
		ID:        cmdID,
		MachineID: rec.ID,
		Command:   req.Command,
		Cwd:       req.Cwd,
		Timeout:   timeout,
		Status:    "running",
		StartedAt: nowMs,
	}
	if err := s.store.CreateMachineCommand(ctx, cmdRec); err != nil {
		return protocol.MachineCommand{}, err
	}

	execRes, execErr := s.ExecOnMachine(ctx, rec.ID, MachineExecRequest{
		CmdID:     cmdID,
		Command:   req.Command,
		Cwd:       req.Cwd,
		TimeoutMs: int64(timeout) * 1000,
	})
	endMs := s.now().UnixMilli()
	cmdRec.EndedAt = &endMs
	if execErr != nil {
		cmdRec.Status = "failed"
		cmdRec.Error = execErr.Error()
	} else {
		exit := execRes.Exit
		cmdRec.Status = "exited"
		cmdRec.Exit = &exit
		cmdRec.RanMs = execRes.RanMs
		cmdRec.Bytes = execRes.Bytes
		cmdRec.Lines = execRes.Lines
		cmdRec.Tail = execRes.Tail
		cmdRec.Log = execRes.Log
		cmdRec.Images = execRes.Images
	}
	_ = s.store.UpdateMachineCommand(ctx, cmdRec)
	return toMachineCommandDTO(cmdRec), nil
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

func (s *MachineService) GetDirectCommand(ctx context.Context, p protocol.Principal, idOrName, cmdID string) (protocol.MachineCommand, error) {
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
	return toMachineCommandDTO(*cmd), nil
}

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
	if s.transport != nil && s.transport.IsOnline(rec.ID) {
		_ = s.transport.StopCommand(ctx, rec.ID, cmdID)
	}
	if cmd.Status == "running" || cmd.Status == "starting" {
		endMs := s.now().UnixMilli()
		cmd.Status = "stopped"
		cmd.StoppedBy = "user"
		cmd.EndedAt = &endMs
		_ = s.store.UpdateMachineCommand(ctx, *cmd)
	}
	return toMachineCommandDTO(*cmd), nil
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
	s.touchMachineActivity(ctx, rec)
	res, err := s.transport.RunCommand(ctx, rec.ID, req)
	s.touchMachineActivity(ctx, rec)
	return res, err
}

// StopCommandInternal requests cancellation of a running command on an online machine.
func (s *MachineService) StopCommandInternal(ctx context.Context, idOrName, cmdID string) {
	if s.transport == nil {
		return
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return
	}
	if s.transport.IsOnline(rec.ID) {
		_ = s.transport.StopCommand(ctx, rec.ID, cmdID)
	}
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
	s.touchMachineActivity(ctx, rec)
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
	s.touchMachineActivity(ctx, rec)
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

	// For snapshot providers, automatically build the `base` template!
	if spec.Templates == "snapshot" {
		_, _ = s.createAndBuildTemplate(ctx, prov, rec, "base", true, protocol.SandboxTemplateSource{Type: "script", Script: ""})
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
		key := s.openSandboxKey(rec.SealedAPIKey)
		for _, tpl := range tpls {
			if tpl.Base && tpl.ProviderTemplateID != nil && *tpl.ProviderTemplateID != "" {
				_ = prov.DeleteTemplate(ctx, key, rec.Config, *tpl.ProviderTemplateID)
			}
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
	rec, err := s.createAndBuildTemplate(ctx, prov, *acc, name, false, src)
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
	if tpl.ProviderTemplateID != nil {
		if prov, ok := s.sandboxes.Get(acc.Provider); ok {
			key := s.openSandboxKey(acc.SealedAPIKey)
			if err := prov.DeleteTemplate(ctx, key, acc.Config, *tpl.ProviderTemplateID); err != nil {
				return fmt.Errorf("%w: %v", ErrSandboxProviderError, err)
			}
		}
	}
	if err := s.store.DeleteSandboxTemplate(ctx, acc.ID, tpl.ID); err != nil {
		return err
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

	oldProvID := tpl.ProviderTemplateID
	tpl.Status = "building"
	tpl.Error = nil
	_ = s.store.UpdateSandboxTemplate(ctx, *tpl)

	newProvID, output, buildErr := s.runTemplateBuild(ctx, prov, *acc, *tpl, true)
	finMs := s.now().UnixMilli()
	tpl.FinishedAt = &finMs
	tpl.Output = output
	if buildErr != nil {
		errMsg := buildErr.Error()
		tpl.Status = "failed"
		tpl.Error = &errMsg
	} else {
		tpl.Status = "ready"
		if newProvID != "" {
			tpl.ProviderTemplateID = &newProvID
		}
		if oldProvID != nil && *oldProvID != "" && *oldProvID != newProvID {
			_ = prov.DeleteTemplate(ctx, s.openSandboxKey(acc.SealedAPIKey), acc.Config, *oldProvID)
		}
	}
	if err := s.store.UpdateSandboxTemplate(ctx, *tpl); err != nil {
		return protocol.SandboxTemplate{}, err
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "sandbox_template.rebuild", "sandbox_template", tpl.ID, tpl.Name, map[string]any{
			"account": acc.ID,
			"status":  tpl.Status,
			"version": protocol.Version,
		})
	}
	return toSandboxTemplateDTO(*tpl), nil
}

func (s *MachineService) CreateSandbox(ctx context.Context, p protocol.Principal, req protocol.CreateSandboxRequest) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage permission", ErrForbidden)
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
		name = "sb-" + idHex[:10]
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
		if tpl.Status != "ready" {
			return protocol.Machine{}, fmt.Errorf("%w: template %q is not ready (status=%s)", ErrConflict, tpl.Name, tpl.Status)
		}
		id := tpl.ID
		tplID = &id
		if tpl.ProviderTemplateID != nil {
			provTplID = *tpl.ProviderTemplateID
		}
	} else if prov.Spec().Templates == "snapshot" {
		if baseTpl, err := s.store.GetSandboxTemplate(ctx, acc.ID, "base"); err == nil && baseTpl.Status == "ready" {
			id := baseTpl.ID
			tplID = &id
			if baseTpl.ProviderTemplateID != nil {
				provTplID = *baseTpl.ProviderTemplateID
			}
		}
	}

	idleTimeout := req.IdleTimeoutSeconds
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTimeoutS
	}

	rawTok, _ := randomHex(24)
	now := s.now()
	exp := now.Add(enrolTokenTTL).UnixMilli()
	rec := MachineRecord{
		ID:             machineID,
		Name:           name,
		Kind:           protocol.MachineSandbox,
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

	provSandboxID, err := prov.Create(ctx, SandboxCreateParams{
		MachineID:          machineID,
		AccountID:          acc.ID,
		Name:               name,
		TemplateID:         provTplID,
		Size:               req.Size,
		IdleTimeoutSeconds: idleTimeout,
		IdempotencyKey:     machineID,
		Labels: map[string]string{
			"acentric.machine": machineID,
			"acentric.account": acc.ID,
		},
		Provision: SandboxProvisionPayload{
			ServerURL: s.serverURL,
			MachineID: machineID,
			Token:     rawTok,
		},
		APIKey: s.openSandboxKey(acc.SealedAPIKey),
		Config: acc.Config,
	})
	if err != nil {
		_ = s.store.DeleteMachine(ctx, machineID)
		return protocol.Machine{}, fmt.Errorf("%w: %v", ErrSandboxProviderError, err)
	}

	rec.Sandbox.ProviderSandboxID = &provSandboxID
	rec.Sandbox.State = protocol.SandboxRunning
	_ = s.store.UpdateMachine(ctx, rec)

	if req.Wait > 0 && s.transport != nil {
		waitCtx, cancel := context.WithTimeout(ctx, time.Duration(min(req.Wait, 120))*time.Second)
		defer cancel()
		_ = s.transport.WaitOnline(waitCtx, machineID)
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
	if err := s.stopSandboxInternal(ctx, rec); err != nil {
		return protocol.Machine{}, err
	}
	refreshed, _ := s.store.GetMachine(ctx, rec.ID)
	if refreshed != nil {
		rec = refreshed
	}
	return s.toMachineDTO(*rec), nil
}

// SweepIdleSandboxes puts `idle: "engine"` sandboxes to sleep once idle past IdleTimeoutSeconds.
func (s *MachineService) SweepIdleSandboxes(ctx context.Context) error {
	machines, err := s.store.ListMachines(ctx, "", string(protocol.MachineSandbox), "")
	if err != nil {
		return err
	}
	nowMs := s.now().UnixMilli()
	for i := range machines {
		m := &machines[i]
		if m.Sandbox == nil || m.Sandbox.State != protocol.SandboxRunning {
			continue
		}
		prov, ok := s.sandboxes.Get(m.Sandbox.Provider)
		if !ok || prov.Spec().Idle != "engine" {
			continue
		}
		idleMs := int64(m.Sandbox.IdleTimeoutSeconds) * 1000
		if idleMs > 0 && nowMs-m.LastActivityAt >= idleMs {
			_ = s.stopSandboxInternal(ctx, m)
		}
	}
	return nil
}

// --- Internal helpers ---

func (s *MachineService) ensureOnline(ctx context.Context, idOrName string) (*MachineRecord, error) {
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	if s.transport != nil && s.transport.IsOnline(rec.ID) {
		return rec, nil
	}
	if rec.Kind == protocol.MachineSandbox && rec.Sandbox != nil {
		if err := s.wakeSandbox(ctx, rec); err != nil {
			return nil, err
		}
		if s.transport != nil && s.transport.IsOnline(rec.ID) {
			return rec, nil
		}
	}
	return nil, fmt.Errorf("%w: machine %q is offline", ErrMachineOffline, rec.Name)
}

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

	err := s.doWakeSandbox(ctx, rec)

	s.wakeMu.Lock()
	delete(s.waking, rec.ID)
	s.wakeMu.Unlock()
	doneCh <- err
	close(doneCh)
	return err
}

func (s *MachineService) doWakeSandbox(ctx context.Context, rec *MachineRecord) error {
	if rec.Sandbox == nil || rec.Sandbox.ProviderSandboxID == nil {
		return fmt.Errorf("%w: sandbox has no providerSandboxId", ErrConflict)
	}
	acc, err := s.store.GetSandboxAccount(ctx, rec.Sandbox.Account)
	if err != nil {
		return err
	}
	prov, ok := s.sandboxes.Get(rec.Sandbox.Provider)
	if !ok {
		return fmt.Errorf("%w: sandbox provider unavailable", ErrUnavailable)
	}
	if err := prov.Start(ctx, s.openSandboxKey(acc.SealedAPIKey), acc.Config, *rec.Sandbox.ProviderSandboxID, rec.Sandbox.IdleTimeoutSeconds); err != nil {
		return fmt.Errorf("%w: %v", ErrSandboxProviderError, err)
	}
	rec.Sandbox.State = protocol.SandboxRunning
	rec.LastActivityAt = s.now().UnixMilli()
	_ = s.store.UpdateMachine(ctx, *rec)

	if s.transport != nil && !s.transport.IsOnline(rec.ID) {
		waitCtx, cancel := context.WithTimeout(ctx, s.wakeWait)
		defer cancel()
		_ = s.transport.WaitOnline(waitCtx, rec.ID)
	}
	return nil
}

func (s *MachineService) stopSandboxInternal(ctx context.Context, rec *MachineRecord) error {
	if rec.Sandbox == nil || rec.Sandbox.ProviderSandboxID == nil {
		return nil
	}
	acc, err := s.store.GetSandboxAccount(ctx, rec.Sandbox.Account)
	if err != nil {
		return err
	}
	prov, ok := s.sandboxes.Get(rec.Sandbox.Provider)
	if !ok {
		return fmt.Errorf("%w: sandbox provider unavailable", ErrUnavailable)
	}
	if err := prov.Stop(ctx, s.openSandboxKey(acc.SealedAPIKey), acc.Config, *rec.Sandbox.ProviderSandboxID); err != nil {
		return fmt.Errorf("%w: %v", ErrSandboxProviderError, err)
	}
	if s.transport != nil {
		s.transport.Disconnect(rec.ID)
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	latest, err := s.store.GetMachine(ctx, rec.ID)
	if err != nil {
		return err
	}
	latest.Online = false
	if latest.Sandbox != nil {
		latest.Sandbox.State = protocol.SandboxStopped
	}
	return s.store.UpdateMachine(ctx, *latest)
}

func (s *MachineService) destroySandboxCompute(ctx context.Context, sb *protocol.SandboxDetails) error {
	acc, err := s.store.GetSandboxAccount(ctx, sb.Account)
	if err != nil {
		return err
	}
	prov, ok := s.sandboxes.Get(sb.Provider)
	if !ok {
		return errors.New("sandbox provider not registered")
	}
	return prov.Delete(ctx, s.openSandboxKey(acc.SealedAPIKey), acc.Config, *sb.ProviderSandboxID)
}

func (s *MachineService) createAndBuildTemplate(ctx context.Context, prov SandboxProvider, acc SandboxAccountRecord, name string, base bool, src protocol.SandboxTemplateSource) (SandboxTemplateRecord, error) {
	idHex, _ := randomHex(13)
	nowMs := s.now().UnixMilli()
	rec := SandboxTemplateRecord{
		ID:        "tpl_" + idHex,
		AccountID: acc.ID,
		Name:      name,
		Base:      base,
		Source:    src,
		Status:    "building",
		CreatedAt: nowMs,
	}
	if err := s.store.CreateSandboxTemplate(ctx, rec); err != nil {
		return SandboxTemplateRecord{}, err
	}

	provTplID, output, err := s.runTemplateBuild(ctx, prov, acc, rec, false)
	finMs := s.now().UnixMilli()
	rec.FinishedAt = &finMs
	rec.Output = output
	if err != nil {
		errMsg := err.Error()
		rec.Status = "failed"
		rec.Error = &errMsg
	} else {
		rec.Status = "ready"
		if provTplID != "" {
			rec.ProviderTemplateID = &provTplID
		}
	}
	_ = s.store.UpdateSandboxTemplate(ctx, rec)
	return rec, nil
}

func (s *MachineService) runTemplateBuild(ctx context.Context, prov SandboxProvider, acc SandboxAccountRecord, rec SandboxTemplateRecord, isRebuild bool) (string, string, error) {
	key := s.openSandboxKey(acc.SealedAPIKey)
	if rb, ok := prov.(RichTemplateBuilder); ok {
		suffixHex, _ := randomHex(4)
		snapName := fmt.Sprintf("acentric-%s-%s", acc.ID, rec.ID)
		if isRebuild {
			snapName = fmt.Sprintf("acentric-%s-%s-%s", acc.ID, rec.ID, suffixHex)
		}
		idemKey := rec.ID
		if isRebuild {
			idemKey = rec.ID + "-" + suffixHex
		}
		return rb.BuildTemplateWithParams(ctx, TemplateBuildParams{
			APIKey:         key,
			Config:         acc.Config,
			AccountID:      acc.ID,
			TemplateID:     rec.ID,
			Name:           rec.Name,
			SnapshotName:   snapName,
			Source:         rec.Source,
			IdempotencyKey: idemKey,
			Labels: map[string]string{
				"acentric.account":  acc.ID,
				"acentric.template": rec.ID,
			},
			Binaries: s.binaries,
			OnOutput: func(out string) {
				rec.Output = out
				_ = s.store.UpdateSandboxTemplate(ctx, rec)
			},
		})
	}
	return prov.BuildTemplate(ctx, key, acc.Config, rec.Name, rec.Source)
}

func (s *MachineService) touchMachineActivity(ctx context.Context, rec *MachineRecord) {
	rec.LastActivityAt = s.now().UnixMilli()
	_ = s.store.UpdateMachine(ctx, *rec)
	if rec.Sandbox != nil && rec.Sandbox.ProviderSandboxID != nil {
		if prov, ok := s.sandboxes.Get(rec.Sandbox.Provider); ok && prov.Spec().Idle == "provider" {
			if acc, err := s.store.GetSandboxAccount(ctx, rec.Sandbox.Account); err == nil {
				_ = prov.KeepFor(ctx, s.openSandboxKey(acc.SealedAPIKey), acc.Config, *rec.Sandbox.ProviderSandboxID, rec.Sandbox.IdleTimeoutSeconds)
			}
		}
	}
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

func toMachineCommandDTO(r MachineCommandRecord) protocol.MachineCommand {
	return protocol.MachineCommand{
		ID:        r.ID,
		Machine:   r.MachineID,
		Command:   r.Command,
		Cwd:       r.Cwd,
		Timeout:   r.Timeout,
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
