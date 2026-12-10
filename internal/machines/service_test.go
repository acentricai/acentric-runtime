package machines

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type memoryMachineStore struct {
	mu        sync.Mutex
	agents    map[string]string // name/id -> canonical id
	machines  map[string]MachineRecord
	commands  map[string]map[string]MachineCommandRecord
	cmdSeq    map[string]int
	accounts  map[string]SandboxAccountRecord
	templates map[string]map[string]SandboxTemplateRecord
}

func newMemoryMachineStore() *memoryMachineStore {
	return &memoryMachineStore{
		agents:    make(map[string]string),
		machines:  make(map[string]MachineRecord),
		commands:  make(map[string]map[string]MachineCommandRecord),
		cmdSeq:    make(map[string]int),
		accounts:  make(map[string]SandboxAccountRecord),
		templates: make(map[string]map[string]SandboxTemplateRecord),
	}
}

func (m *memoryMachineStore) ResolveAgentID(_ context.Context, idOrName string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id, ok := m.agents[idOrName]; ok {
		return id, nil
	}
	return "", kit.ErrNotFound
}

func (m *memoryMachineStore) CreateMachine(_ context.Context, rec MachineRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.machines {
		if existing.Name == rec.Name {
			return kit.ErrNameTaken
		}
	}
	m.machines[rec.ID] = rec
	return nil
}

func (m *memoryMachineStore) GetMachine(_ context.Context, idOrName string) (*MachineRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range m.machines {
		if rec.ID == idOrName || rec.Name == idOrName {
			cp := rec
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryMachineStore) ListMachines(_ context.Context, name, kind, accountID string) ([]MachineRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []MachineRecord
	for _, rec := range m.machines {
		if name != "" && rec.Name != name {
			continue
		}
		if kind != "" && string(rec.Kind) != kind {
			continue
		}
		if accountID != "" && (rec.Sandbox == nil || rec.Sandbox.Account != accountID) {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

func (m *memoryMachineStore) MachinesOfActors(_ context.Context, _, _ []string) ([]string, error) {
	return nil, nil
}

func (m *memoryMachineStore) UpdateMachine(_ context.Context, rec MachineRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.machines[rec.ID]; !ok {
		return kit.ErrNotFound
	}
	m.machines[rec.ID] = rec
	return nil
}

func (m *memoryMachineStore) DeleteMachine(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.machines[id]; !ok {
		return kit.ErrNotFound
	}
	delete(m.machines, id)
	return nil
}

func (m *memoryMachineStore) NextMachineCommandID(_ context.Context, machineID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cmdSeq[machineID]++
	return fmt.Sprintf("c%d", m.cmdSeq[machineID]), nil
}

func (m *memoryMachineStore) CreateMachineCommand(_ context.Context, c MachineCommandRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.commands[c.MachineID] == nil {
		m.commands[c.MachineID] = make(map[string]MachineCommandRecord)
	}
	m.commands[c.MachineID][c.ID] = c
	return nil
}

func (m *memoryMachineStore) GetMachineCommand(_ context.Context, machineID, cmdID string) (*MachineCommandRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.commands[machineID][cmdID]
	if !ok {
		return nil, kit.ErrNotFound
	}
	cp := c
	return &cp, nil
}

func (m *memoryMachineStore) ListMachineCommands(_ context.Context, machineID string, limit int) ([]MachineCommandRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []MachineCommandRecord
	for _, c := range m.commands[machineID] {
		out = append(out, c)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memoryMachineStore) UpdateMachineCommand(_ context.Context, c MachineCommandRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.commands[c.MachineID] == nil {
		return kit.ErrNotFound
	}
	m.commands[c.MachineID][c.ID] = c
	return nil
}

func (m *memoryMachineStore) CreateSandboxAccount(_ context.Context, acc SandboxAccountRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accounts[acc.ID] = acc
	return nil
}

func (m *memoryMachineStore) GetSandboxAccount(_ context.Context, idOrName string) (*SandboxAccountRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, acc := range m.accounts {
		if acc.ID == idOrName || acc.Name == idOrName {
			cp := acc
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryMachineStore) ListSandboxAccounts(_ context.Context, provider string) ([]SandboxAccountRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SandboxAccountRecord
	for _, acc := range m.accounts {
		if provider == "" || acc.Provider == provider {
			out = append(out, acc)
		}
	}
	return out, nil
}

func (m *memoryMachineStore) UpdateSandboxAccount(_ context.Context, acc SandboxAccountRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.accounts[acc.ID]; !ok {
		return kit.ErrNotFound
	}
	m.accounts[acc.ID] = acc
	return nil
}

func (m *memoryMachineStore) DeleteSandboxAccount(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.accounts[id]; !ok {
		return kit.ErrNotFound
	}
	delete(m.accounts, id)
	return nil
}

func (m *memoryMachineStore) CountAccountSandboxes(_ context.Context, accountID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, rec := range m.machines {
		if rec.Sandbox != nil && rec.Sandbox.Account == accountID {
			count++
		}
	}
	return count, nil
}

func (m *memoryMachineStore) CreateSandboxTemplate(_ context.Context, tpl SandboxTemplateRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.templates[tpl.AccountID] == nil {
		m.templates[tpl.AccountID] = make(map[string]SandboxTemplateRecord)
	}
	m.templates[tpl.AccountID][tpl.ID] = tpl
	return nil
}

func (m *memoryMachineStore) GetSandboxTemplate(_ context.Context, accountID, idOrName string) (*SandboxTemplateRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.templates[accountID] {
		if t.ID == idOrName || t.Name == idOrName {
			cp := t
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryMachineStore) ListSandboxTemplates(_ context.Context, accountID string) ([]SandboxTemplateRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SandboxTemplateRecord
	for _, t := range m.templates[accountID] {
		out = append(out, t)
	}
	return out, nil
}

func (m *memoryMachineStore) UpdateSandboxTemplate(_ context.Context, tpl SandboxTemplateRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.templates[tpl.AccountID] == nil {
		return kit.ErrNotFound
	}
	m.templates[tpl.AccountID][tpl.ID] = tpl
	return nil
}

func (m *memoryMachineStore) DeleteSandboxTemplate(_ context.Context, accountID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.templates[accountID], id)
	return nil
}

type stubTransport struct {
	mu     sync.Mutex
	online map[string]bool
	files  map[string][]byte
}

func (t *stubTransport) IsOnline(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.online[id]
}
func (t *stubTransport) RunCommand(_ context.Context, _ string, req MachineExecRequest) (MachineExecResult, error) {
	return MachineExecResult{Status: "exited", Exit: 0, Tail: "ran:" + req.Command, Bytes: int64(len(req.Command) + 4), Lines: 1}, nil
}
func (t *stubTransport) AwaitCommand(_ context.Context, _, _, _ string) (MachineExecResult, error) {
	return MachineExecResult{}, kit.ErrCommandLost
}
func (t *stubTransport) StopCommand(_ context.Context, _, _, _ string) error { return nil }
func (t *stubTransport) Forget(_ string)                                     {}
func (t *stubTransport) ReadFile(_ context.Context, _, path string, _, _ int64) ([]byte, int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.files[path]
	return b, int64(len(b)), nil
}
func (t *stubTransport) WriteFile(_ context.Context, _, path string, _ int64, data []byte) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.files[path] = append([]byte(nil), data...)
	return int64(len(data)), nil
}
func (t *stubTransport) Upgrade(_ context.Context, _, v, _, _ string) (string, error) { return v, nil }
func (t *stubTransport) Disconnect(id string) {
	t.mu.Lock()
	delete(t.online, id)
	t.mu.Unlock()
}
func (t *stubTransport) OnlineSince(id string) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.online[id] {
		return time.Time{}, false
	}
	return time.Now(), true
}
func (t *stubTransport) WaitOnline(_ context.Context, _ string, _ time.Time) error { return nil }

func TestConnectedMachineEnrollmentAuthCommandsAndFiles(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sealer, err := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x55}, 32))
	if err != nil {
		t.Fatalf("NewAESGCMSealer: %v", err)
	}

	store := newMemoryMachineStore()
	store.agents["writer"] = "agt_writer"
	store.agents["agt_writer"] = "agt_writer"

	transport := &stubTransport{
		online: make(map[string]bool),
		files:  make(map[string][]byte),
	}
	svc := NewMachineService(store, sealer, transport, nil, "https://engine.example", func() time.Time { return now })
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	// Unknown agent is rejected cleanly via AgentResolver.
	if _, err := svc.CreateMachine(ctx, owner, protocol.CreateMachineRequest{
		Name:   "devbox",
		Agents: &protocol.MachineAgents{IDs: []string{"missing"}},
	}); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("unknown agent err = %v, want ErrInvalidRequest", err)
	}

	// Creating a machine resolves agent name -> canonical ID and issues a one-time enrollment token.
	created, err := svc.CreateMachine(ctx, owner, protocol.CreateMachineRequest{
		Name:   "devbox",
		Agents: &protocol.MachineAgents{IDs: []string{"writer"}},
	})
	if err != nil {
		t.Fatalf("CreateMachine: %v", err)
	}
	if !slices.Equal(created.Machine.Agents.IDs, []string{"agt_writer"}) || created.Token == "" {
		t.Fatalf("unexpected CreateMachine result: %+v", created)
	}

	// Enrol with Ed25519 public key succeeds once, then invalidates token.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	if _, err := svc.Enrol(ctx, created.Machine.ID, protocol.EnrolMachineRequest{
		Token:     created.Token,
		PublicKey: base64.StdEncoding.EncodeToString(pub),
	}); err != nil {
		t.Fatalf("Enrol: %v", err)
	}
	if _, err := svc.Enrol(ctx, created.Machine.ID, protocol.EnrolMachineRequest{
		Token:     created.Token,
		PublicKey: base64.StdEncoding.EncodeToString(pub),
	}); !errors.Is(err, kit.ErrUnauthorized) {
		t.Fatalf("replay Enrol err = %v, want ErrUnauthorized", err)
	}

	// Ed25519 challenge-response verifies valid signatures and rejects bad ones.
	nonce := "challenge-nonce-123"
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(nonce)))
	if rec, err := svc.VerifyDaemonAuth(ctx, created.Machine.ID, nonce, sig); err != nil || rec.ID != created.Machine.ID {
		t.Fatalf("VerifyDaemonAuth valid = (%+v, %v)", rec, err)
	}
	if _, err := svc.VerifyDaemonAuth(ctx, created.Machine.ID, "wrong-nonce", sig); !errors.Is(err, kit.ErrUnauthorized) {
		t.Fatalf("VerifyDaemonAuth invalid err = %v, want ErrUnauthorized", err)
	}

	// Mark online, run direct command + read/write files through the transport seam.
	transport.online[created.Machine.ID] = true
	if err := svc.MarkDaemonOnline(ctx, created.Machine.ID, protocol.DaemonInfo{OS: "linux", Arch: "amd64", Home: "/root", Version: "1.0.0"}); err != nil {
		t.Fatalf("MarkDaemonOnline: %v", err)
	}

	waitSec := 5
	cmd, err := svc.RunDirectCommand(ctx, owner, created.Machine.ID, protocol.RunMachineCommandRequest{
		Command: "echo hi",
		Wait:    &waitSec,
	})
	if err != nil {
		t.Fatalf("RunCommand: %v", err)
	}
	if cmd.Status != "exited" || cmd.Tail != "ran:echo hi" {
		t.Fatalf("unexpected command result: %+v", cmd)
	}

	if _, err := svc.WriteFileInternal(ctx, created.Machine.ID, "/tmp/hello.txt", 0, []byte("world")); err != nil {
		t.Fatalf("WriteFileInternal: %v", err)
	}
	data, total, err := svc.ReadFileInternal(ctx, created.Machine.ID, "/tmp/hello.txt", 0, 1024)
	if err != nil || total != 5 || string(data) != "world" {
		t.Fatalf("ReadFileInternal = (%q, %d, %v), want (world, 5, nil)", data, total, err)
	}

	// Re-enrolling with a rotated token immediately disconnects the previous daemon connection
	// and invalidates the previous public key.
	rotated, err := svc.IssueToken(ctx, owner, created.Machine.ID)
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	pub2, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(2): %v", err)
	}
	if _, err := svc.Enrol(ctx, created.Machine.ID, protocol.EnrolMachineRequest{
		Token:     rotated.Token,
		PublicKey: base64.StdEncoding.EncodeToString(pub2),
	}); err != nil {
		t.Fatalf("re-Enrol: %v", err)
	}
	if _, online := transport.OnlineSince(created.Machine.ID); online {
		t.Fatalf("expected previous daemon connection to be disconnected on re-enrol")
	}
	if _, err := svc.VerifyDaemonAuth(ctx, created.Machine.ID, nonce, sig); !errors.Is(err, kit.ErrUnauthorized) {
		t.Fatalf("old key VerifyDaemonAuth err = %v, want ErrUnauthorized", err)
	}
	sig2 := base64.StdEncoding.EncodeToString(ed25519.Sign(priv2, []byte(nonce)))
	if _, err := svc.VerifyDaemonAuth(ctx, created.Machine.ID, nonce, sig2); err != nil {
		t.Fatalf("new key VerifyDaemonAuth: %v", err)
	}
}

func TestSnapshotNameBoatSafe(t *testing.T) {
	first := snapshotName("sba_1234567890abcdef1234567890", "tpl_5cdc654c1396487a0fee3e2088")
	second := rebuildSnapshotName(first, &first)
	for _, n := range []string{first, second} {
		if len(n) == 0 || len(n) > 63 {
			t.Fatalf("snapshot name length out of range (1..63): %q (%d)", n, len(n))
		}
		for i := 0; i < len(n); i++ {
			c := n[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || (i > 0 && c == '-')) {
				t.Fatalf("snapshot name contains invalid char %q: %q", c, n)
			}
		}
	}
	if first == second {
		t.Fatalf("rebuildSnapshotName returned same name: %q", first)
	}
}

type failingWakeProvider struct {
	started chan struct{}
	release chan struct{}
}

func (f *failingWakeProvider) Describe() protocol.SandboxProvider {
	return protocol.SandboxProvider{ID: "mock", Name: "Mock", Idle: protocol.SandboxIdleEngine}
}
func (f *failingWakeProvider) WhoAmI(context.Context, protocol.Secret, map[string]string) (string, error) {
	return "acct", nil
}
func (f *failingWakeProvider) Create(context.Context, SandboxCreateParams) (string, error) {
	return "sb_1", nil
}
func (f *failingWakeProvider) State(context.Context, protocol.Secret, map[string]string, string) (protocol.SandboxState, error) {
	select {
	case <-f.started:
	default:
		close(f.started)
	}
	<-f.release
	return protocol.SandboxUnknown, errors.New("provider down")
}
func (f *failingWakeProvider) Start(context.Context, protocol.Secret, map[string]string, string, int) error {
	return nil
}
func (f *failingWakeProvider) Stop(context.Context, protocol.Secret, map[string]string, string) error {
	return nil
}
func (f *failingWakeProvider) KeepFor(context.Context, protocol.Secret, map[string]string, string, int) error {
	return nil
}
func (f *failingWakeProvider) Delete(context.Context, protocol.Secret, map[string]string, string) error {
	return nil
}
func (f *failingWakeProvider) List(context.Context, protocol.Secret, map[string]string, string, string) ([]ProviderSandbox, error) {
	return nil, nil
}
func (f *failingWakeProvider) BuildTemplate(context.Context, TemplateBuildParams) (string, string, error) {
	return "", "", nil
}
func (f *failingWakeProvider) DeleteTemplate(context.Context, protocol.Secret, map[string]string, string) error {
	return nil
}

type stubBinaries struct{}

func (stubBinaries) GetBinary(string, string) ([]byte, string, error) {
	return []byte("bin"), "deadbeef", nil
}

func TestWakeBroadcastSandboxValidationAndBulkUpgrade(t *testing.T) {
	ctx := context.Background()
	sealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x66}, 32))
	store := newMemoryMachineStore()
	prov := &failingWakeProvider{started: make(chan struct{}), release: make(chan struct{})}
	transport := &stubTransport{online: map[string]bool{}, files: map[string][]byte{}}
	svc := NewMachineService(store, sealer, transport, NewSandboxProviderRegistry(prov), "https://engine.example", time.Now)
	svc.SetOps(nil, stubBinaries{})
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	// 1. CreateSandboxAccount trims API key; UpdateSandboxAccount rejects empty apiKey.
	acc, err := svc.CreateSandboxAccount(ctx, owner, protocol.CreateSandboxAccountRequest{
		Provider: "mock", Name: "acc1", APIKey: "  secret-k \n",
	})
	if err != nil {
		t.Fatalf("CreateSandboxAccount: %v", err)
	}
	empty := "   "
	if _, err := svc.UpdateSandboxAccount(ctx, owner, acc.ID, protocol.UpdateSandboxAccountRequest{
		APIKey: &empty,
	}); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("UpdateSandboxAccount(empty key) err = %v, want ErrInvalidRequest", err)
	}

	// 2. Coalesced wakeSandbox broadcasts errors to ALL 4 concurrent waiters (none gets nil).
	sbID := "sb_1"
	rec := MachineRecord{
		ID:   "mch_sb1",
		Name: "sb1",
		Kind: protocol.MachineSandbox,
		Sandbox: &protocol.SandboxDetails{
			Account:            acc.ID,
			Provider:           "mock",
			ProviderSandboxID:  &sbID,
			IdleTimeoutSeconds: 300,
			State:              protocol.SandboxStopped,
		},
	}
	_ = store.CreateMachine(ctx, rec)

	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = svc.wakeSandbox(ctx, &rec)
		}(i)
	}
	<-prov.started
	time.Sleep(15 * time.Millisecond)
	close(prov.release)
	wg.Wait()
	for i, e := range errs {
		if !errors.Is(e, kit.ErrMachineOffline) {
			t.Fatalf("waiter %d got err = %v, want ErrMachineOffline", i, e)
		}
	}

	// 3. BulkUpgradeMachines upgrades multiple outdated online machines concurrently.
	osName, arch, oldVer := "linux", "amd64", "0.0.1-old"
	for _, id := range []string{"mch_u1", "mch_u2", "mch_u3"} {
		_ = store.CreateMachine(ctx, MachineRecord{
			ID: id, Name: id, Kind: protocol.MachineConnected,
			OS: &osName, Arch: &arch, Version: &oldVer,
		})
		transport.online[id] = true
	}
	bulk, err := svc.BulkUpgradeMachines(ctx, owner)
	if err != nil || len(bulk.Items) != 3 {
		t.Fatalf("BulkUpgradeMachines = (%+v, %v), want 3 upgraded items", bulk, err)
	}
	for _, it := range bulk.Items {
		if it.Status != "upgraded" {
			t.Fatalf("unexpected upgrade item: %+v", it)
		}
	}
}
