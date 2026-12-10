package ops

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type memoryOpsStore struct {
	mu           sync.Mutex
	usage        []kit.UsageCallRecord
	audit        []AuditEventRecord
	updateState  *UpdateStateRecord
	settings     map[string]ServerSettingRecord
	agents       []AgentRef
	actors       []ActorRef
	machines     []MachineRef
	accountByNam map[string]string
	archivedIDs  []string
	deleted      []string
	reclaimed    bool
}

func newMemoryOpsStore() *memoryOpsStore {
	return &memoryOpsStore{
		settings:     make(map[string]ServerSettingRecord),
		accountByNam: make(map[string]string),
	}
}

func (m *memoryOpsStore) RecordUsageCall(_ context.Context, rec kit.UsageCallRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.usage = append(m.usage, rec)
	return nil
}

func (m *memoryOpsStore) ListUsageCalls(_ context.Context, f kit.UsageFilter, limit int, _ string) ([]kit.UsageCallRecord, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []kit.UsageCallRecord
	for _, r := range m.usage {
		if f.Agent != "" && r.AgentID != f.Agent {
			continue
		}
		if f.Actor != "" && r.ActorID != f.Actor {
			continue
		}
		if f.Account != "" && r.AccountID != f.Account {
			continue
		}
		if f.Provider != "" && r.Provider != f.Provider {
			continue
		}
		out = append(out, r)
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil, nil
}

func (m *memoryOpsStore) CountRunningTasksByKind(_ context.Context) (protocol.TaskCounts, error) {
	return protocol.TaskCounts{Code: 1, Bash: 2, Schedule: 3}, nil
}

func (m *memoryOpsStore) AppendAuditEvent(_ context.Context, rec AuditEventRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audit = append(m.audit, rec)
	return nil
}

func (m *memoryOpsStore) ListAuditEvents(_ context.Context, action, _ string, limit int, _ string) ([]AuditEventRecord, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []AuditEventRecord
	for _, a := range m.audit {
		if action == "" || a.Action == action {
			out = append(out, a)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil, nil
}

func (m *memoryOpsStore) GetUpdateState(_ context.Context) (*UpdateStateRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updateState == nil {
		return nil, kit.ErrNotFound
	}
	cp := *m.updateState
	return &cp, nil
}

func (m *memoryOpsStore) PutUpdateState(_ context.Context, rec UpdateStateRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := rec
	m.updateState = &cp
	return nil
}

func (m *memoryOpsStore) DeleteExpiredSessions(_ context.Context, _ int64) (int, error) {
	return 2, nil
}
func (m *memoryOpsStore) ListArchivedActorsBefore(_ context.Context, _ int64, _ int) ([]string, error) {
	return append([]string(nil), m.archivedIDs...), nil
}
func (m *memoryOpsStore) PruneAuditEventsBefore(_ context.Context, _ int64, _ int) (int, error) {
	return 3, nil
}
func (m *memoryOpsStore) PruneUsageCallsBefore(_ context.Context, _ int64, _ int) (int, error) {
	return 4, nil
}
func (m *memoryOpsStore) ReclaimSpace(_ context.Context) error { m.reclaimed = true; return nil }
func (m *memoryOpsStore) DeleteActor(_ context.Context, id string) error {
	m.deleted = append(m.deleted, id)
	return nil
}

func (m *memoryOpsStore) OpsLookupActor(_ context.Context, id string) (*ActorRef, error) {
	for _, a := range m.actors {
		if a.ID == id {
			cp := a
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryOpsStore) OpsLookupAgent(_ context.Context, idOrName string) (*AgentRef, error) {
	for _, a := range m.agents {
		if a.ID == idOrName || a.Name == idOrName {
			cp := a
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryOpsStore) OpsResolveAccountByName(_ context.Context, name string) (string, error) {
	if id, ok := m.accountByNam[name]; ok {
		return id, nil
	}
	return "", kit.ErrNotFound
}

func (m *memoryOpsStore) OpsListAgents(_ context.Context) ([]AgentRef, error) { return m.agents, nil }
func (m *memoryOpsStore) OpsListActors(_ context.Context) ([]ActorRef, error) { return m.actors, nil }
func (m *memoryOpsStore) OpsListMachines(_ context.Context) ([]MachineRef, error) {
	return m.machines, nil
}

func (m *memoryOpsStore) GetServerSetting(_ context.Context, key string) (*ServerSettingRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.settings[key]
	if !ok {
		return nil, kit.ErrNotFound
	}
	cp := r
	return &cp, nil
}

func (m *memoryOpsStore) PutServerSetting(_ context.Context, rec ServerSettingRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settings[rec.Key] = rec
	return nil
}

func (m *memoryOpsStore) DeleteServerSetting(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.settings, key)
	return nil
}

type onlineStub map[string]bool

func (o onlineStub) IsOnline(id string) bool { return o[id] }

func TestOpsUsageStatsAuditRetentionAndUpdates(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sealer, err := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x99}, 32))
	if err != nil {
		t.Fatalf("NewAESGCMSealer: %v", err)
	}

	store := newMemoryOpsStore()
	store.agents = []AgentRef{{ID: "agt_1", Name: "writer"}}
	store.actors = []ActorRef{
		{ID: "act_1", AgentID: "agt_1", Status: protocol.ActorIdle},
		{ID: "act_2", AgentID: "agt_1", Status: protocol.ActorWorking},
	}
	store.machines = []MachineRef{
		{ID: "mch_1", Kind: protocol.MachineConnected, Online: false},
		{ID: "mch_2", Kind: protocol.MachineSandbox, Online: false},
	}
	store.archivedIDs = []string{"act_old"}

	feed := NewStaticReleaseFeed(protocol.ReleaseInfo{Version: "9.9.9", Channel: protocol.Channel})
	bins := NewMemoryBinaryProvider()
	bins.Put("linux", "amd64", []byte("elf-binary"))

	svc := NewOpsService(store, sealer, onlineStub{"mch_1": true}, feed, bins, func() time.Time { return now })
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	// Usage recording & query aggregation.
	cost := 0.25
	if err := svc.RecordUsage(ctx, kit.UsageCallRecord{
		ActorID:  "act_1",
		AgentID:  "agt_1",
		Provider: "anthropic",
		Model:    "claude-sonnet-4-6",
		Input:    100,
		Output:   50,
		Cost:     &cost,
		At:       now.UnixMilli(),
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	report, err := svc.QueryUsage(ctx, owner, kit.UsageFilter{Agent: "writer"}, "", "", "")
	if err != nil || report.Totals.Calls != 1 || report.Totals.Input != 100 || report.Totals.Output != 50 {
		t.Fatalf("QueryUsage = (%+v, %v)", report, err)
	}

	// Stats combine store summaries with live MachineOnlineChecker.
	stats, err := svc.GetStats(ctx, owner)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.Actors.Total != 2 || stats.Actors.Working != 1 || stats.Machines.Connected.Online != 1 || stats.Machines.Sandbox.Total != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// Audit append & list.
	svc.RecordAudit(ctx, owner, "agent.deploy", "agent", "agt_1", "writer", map[string]any{"v": 1})
	auditList, err := svc.ListAuditEvents(ctx, owner, "agent.deploy", "", 10, "")
	if err != nil || len(auditList.Items) != 1 || auditList.Items[0].Action != "agent.deploy" {
		t.Fatalf("ListAuditEvents = (%+v, %v)", auditList, err)
	}

	// Retention sweep removes expired sessions, archived actors, old audit/usage, and reclaims space.
	ret, err := svc.SweepRetention(ctx, RetentionPolicy{
		ArchivedActorTTL: time.Hour,
		AuditTTL:         time.Hour,
		UsageTTL:         time.Hour,
	})
	if err != nil || ret.ExpiredSessions != 2 || ret.ArchivedActors != 1 || ret.AuditEvents != 3 || ret.UsageCalls != 4 || !store.reclaimed {
		t.Fatalf("SweepRetention = (%+v, %v), reclaimed=%v", ret, err, store.reclaimed)
	}

	// Updates fetch from feed and binary downloads serve from MemoryBinaryProvider.
	upd, err := svc.GetUpdates(ctx, owner, true)
	if err != nil || len(upd.Releases) != 1 || upd.Releases[0].Version != "9.9.9" {
		t.Fatalf("GetUpdates = (%+v, %v)", upd, err)
	}
	bin, sha, err := svc.GetMachineBinary("linux", "amd64")
	if err != nil || string(bin) != "elf-binary" || sha == "" {
		t.Fatalf("GetMachineBinary = (%q, %q, %v)", bin, sha, err)
	}
}

func TestSettingsServiceValidationAndEnvFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sealer, err := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x88}, 32))
	if err != nil {
		t.Fatalf("NewAESGCMSealer: %v", err)
	}

	store := newMemoryOpsStore()
	env := map[string]string{
		"ACENTRIC_SEARCH_PROVIDER": "brave",
		"ACENTRIC_SEARCH_API_KEY":  "env-brave-key",
	}
	svc := NewSettingsService(store, sealer, func(k string) string { return env[k] }, func() time.Time { return now })
	svc.SetSearchValidator(func(_ context.Context, _, key string) error {
		if key == "bad-key" {
			return kit.ErrSearchKeyRejected
		}
		return nil
	})
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	// Without API setting, ResolveSearch falls back to environment variables.
	prov, key, ok, err := svc.ResolveSearch(ctx)
	if err != nil || !ok || prov != "brave" || key != "env-brave-key" {
		t.Fatalf("ResolveSearch(env) = (%q, %q, %v, %v)", prov, key, ok, err)
	}

	// Rejected key is refused before saving.
	if _, err := svc.UpdateSearchSettings(ctx, owner, protocol.UpdateSearchSettingsRequest{
		Provider: "exa", APIKey: "bad-key",
	}); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("rejected key err = %v, want ErrInvalidRequest", err)
	}

	// Valid key seals and overrides env fallback.
	res, err := svc.UpdateSearchSettings(ctx, owner, protocol.UpdateSearchSettingsRequest{
		Provider: "exa", APIKey: "good-exa-key",
	})
	if err != nil || res.Source != "api" || res.Provider == nil || *res.Provider != "exa" {
		t.Fatalf("UpdateSearchSettings = (%+v, %v)", res, err)
	}
	prov, key, ok, err = svc.ResolveSearch(ctx)
	if err != nil || !ok || prov != "exa" || key != "good-exa-key" {
		t.Fatalf("ResolveSearch(api) = (%q, %q, %v, %v)", prov, key, ok, err)
	}

	// Deleting API setting reverts cleanly to env fallback.
	if err := svc.DeleteSearchSettings(ctx, owner); err != nil {
		t.Fatalf("DeleteSearchSettings: %v", err)
	}
	prov, key, ok, err = svc.ResolveSearch(ctx)
	if err != nil || !ok || prov != "brave" || key != "env-brave-key" {
		t.Fatalf("ResolveSearch(after delete) = (%q, %q, %v, %v)", prov, key, ok, err)
	}
}
