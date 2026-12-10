package ops

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type memoryOpsStore struct {
	mu            sync.Mutex
	usage         []kit.UsageCallRecord
	usagePageCap  int
	audit         []AuditEventRecord
	updateState   *UpdateStateRecord
	settings      map[string]ServerSettingRecord
	agents        []AgentRef
	actors        []ActorRef
	machines      []MachineRef
	accountByNam  map[string]string
	archivedIDs   []string
	archivedCalls int
	deleted       []string
	reclaimed     bool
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

func (m *memoryOpsStore) ListUsageCalls(_ context.Context, f kit.UsageFilter, limit int, cursor string) ([]kit.UsageCallRecord, *string, error) {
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
		if f.Root != "" && r.RootActorID != f.Root {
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
	if m.usagePageCap > 0 && (limit <= 0 || m.usagePageCap < limit) {
		limit = m.usagePageCap
	}
	start := 0
	if cursor != "" {
		idx, err := strconv.Atoi(cursor)
		if err != nil || idx < 0 || idx > len(out) {
			return nil, nil, kit.ErrInvalidRequest
		}
		start = idx
	}
	end := len(out)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	var next *string
	if end < len(out) {
		c := strconv.Itoa(end)
		next = &c
	}
	return out[start:end], next, nil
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
	m.mu.Lock()
	defer m.mu.Unlock()
	m.archivedCalls++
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
		"ACENTRIC_SEARCH_PROVIDER": "tavily",
		"ACENTRIC_SEARCH_API_KEY":  "env-tavily-key",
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
	if err != nil || !ok || prov != "tavily" || key != "env-tavily-key" {
		t.Fatalf("ResolveSearch(env) = (%q, %q, %v, %v)", prov, key, ok, err)
	}

	// Unsupported provider is rejected.
	if _, err := svc.UpdateSearchSettings(ctx, owner, protocol.UpdateSearchSettingsRequest{
		Provider: "brave", APIKey: "some-key",
	}); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("removed brave provider err = %v, want ErrInvalidRequest", err)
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
	if err != nil || !ok || prov != "tavily" || key != "env-tavily-key" {
		t.Fatalf("ResolveSearch(after delete) = (%q, %q, %v, %v)", prov, key, ok, err)
	}
}

func TestUsageScopePaginationAndRetentionStop(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	store := newMemoryOpsStore()
	store.usagePageCap = 2 // force multi-page cursor streaming
	store.agents = []AgentRef{{ID: "agt_1", Name: "writer"}, {ID: "agt_2", Name: "reviewer"}}
	svc := NewOpsService(store, nil, nil, nil, nil, func() time.Time { return now })

	for i := 0; i < 5; i++ {
		_ = svc.RecordUsage(ctx, kit.UsageCallRecord{
			ActorID: "act_1", RootActorID: "act_1", AgentID: "agt_1",
			Provider: "anthropic", Model: "m1", Input: 10, At: now.UnixMilli(),
		})
	}
	_ = svc.RecordUsage(ctx, kit.UsageCallRecord{
		ActorID: "act_2", RootActorID: "act_2", AgentID: "agt_2",
		Provider: "openai", Model: "m2", Input: 20, At: now.UnixMilli(),
	})

	owner := protocol.Principal{Kind: protocol.PrincipalOwner}
	rep, err := svc.QueryUsage(ctx, owner, kit.UsageFilter{}, "provider", "model", "UTC")
	if err != nil || rep.Totals.Calls != 6 || rep.Totals.Input != 70 || len(rep.Groups) != 2 {
		t.Fatalf("paginated QueryUsage = (%+v, %v)", rep, err)
	}

	// Agent-scoped key cannot read another agent's usage.
	agentKey := protocol.Principal{
		Kind:        protocol.PrincipalKey,
		Scope:       &protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: "writer"},
		Permissions: []protocol.Permission{protocol.PermUsageRead},
	}
	if _, err := svc.QueryUsage(ctx, agentKey, kit.UsageFilter{Agent: "reviewer"}, "", "", ""); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("cross-agent usage err = %v, want ErrForbidden", err)
	}
	scopedRep, err := svc.QueryUsage(ctx, agentKey, kit.UsageFilter{}, "", "", "")
	if err != nil || scopedRep.Totals.Calls != 5 {
		t.Fatalf("agent-scoped usage = (%+v, %v)", scopedRep, err)
	}

	// Actor-scoped key is pinned to its root actor and cannot query another actor.
	actorKey := protocol.Principal{
		Kind:        protocol.PrincipalKey,
		Scope:       &protocol.KeyScope{Kind: protocol.ScopeActor, Actor: "act_1"},
		Permissions: []protocol.Permission{protocol.PermUsageRead},
	}
	if _, err := svc.QueryUsage(ctx, actorKey, kit.UsageFilter{Actor: "act_2"}, "", "", ""); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("cross-actor usage err = %v, want ErrForbidden", err)
	}

	// SweepRetention stops after one batch if every actor deletion fails (no 100x retry storm).
	store.archivedIDs = make([]string, 500)
	for i := range store.archivedIDs {
		store.archivedIDs[i] = "act_stuck_" + strconv.Itoa(i)
	}
	svc.SetActorDeleter(func(context.Context, string) error { return errors.New("locked") })
	if _, err := svc.SweepRetention(ctx, RetentionPolicy{ArchivedActorTTL: time.Hour}); err != nil {
		t.Fatalf("SweepRetention: %v", err)
	}
	if store.archivedCalls != 1 {
		t.Fatalf("archived batch calls = %d, want 1 (break on zero progress)", store.archivedCalls)
	}
}

type blockingFeed struct {
	started chan struct{}
	release chan struct{}
	rels    []protocol.ReleaseInfo
}

func (f *blockingFeed) Fetch(_ context.Context, _ string) ([]protocol.ReleaseInfo, error) {
	close(f.started)
	<-f.release
	return f.rels, nil
}

func TestGetUpdatesDoesNotClobberInFlightRequestUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	store := newMemoryOpsStore()
	oldTs := now.Add(-12 * time.Hour).UnixMilli()
	store.updateState = &UpdateStateRecord{
		CheckedAt: &oldTs,
		Releases:  []protocol.ReleaseInfo{{Version: "1.2.3", Channel: protocol.Channel}},
	}
	feed := &blockingFeed{
		started: make(chan struct{}),
		release: make(chan struct{}),
		rels: []protocol.ReleaseInfo{
			{Version: "1.2.3", Channel: protocol.Channel},
			{Version: "1.2.4", Channel: protocol.Channel},
		},
	}
	svc := NewOpsService(store, nil, nil, feed, nil, func() time.Time { return now })
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := svc.GetUpdates(ctx, owner, true); err != nil {
			t.Errorf("GetUpdates: %v", err)
		}
	}()

	<-feed.started
	if _, err := svc.RequestUpdate(ctx, owner, protocol.RequestUpdateBody{Version: "1.2.3"}); err != nil {
		t.Fatalf("RequestUpdate: %v", err)
	}
	close(feed.release)
	wg.Wait()

	state, err := store.GetUpdateState(ctx)
	if err != nil {
		t.Fatalf("GetUpdateState: %v", err)
	}
	if state.Request == nil || state.Request.Version != "1.2.3" {
		t.Fatalf("RequestUpdate was clobbered by concurrent GetUpdates: %+v", state)
	}
	if len(state.Releases) != 2 {
		t.Fatalf("expected refreshed releases to be persisted, got %+v", state.Releases)
	}
}

func TestMetricsConcurrencyEscapingAndTypes(t *testing.T) {
	m := NewMetrics(nil)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				m.ObserveHTTPRequest("GET", "/v1/actors\n\"\\", 200, 15*time.Millisecond)
				m.ObserveModelCall(kit.UsageCallRecord{
					Provider: "anthropic", Model: "m1", Input: 10, Output: 5, DurationMs: 50,
				})
				_ = m.Render(context.Background())
			}
		}()
	}
	wg.Wait()

	// NaN / Inf observations must not poison histograms.
	m.mu.Lock()
	m.observeLocked(m.requestSeconds, math.NaN(), "nan-route")
	m.observeLocked(m.requestSeconds, math.Inf(1), "nan-route")
	m.mu.Unlock()

	out := m.Render(context.Background())
	if !strings.Contains(out, `route="/v1/actors\n\"\\"`) {
		t.Fatalf("missing Prometheus-escaped label in:\n%s", out)
	}
	if strings.Contains(out, "NaN") || strings.Contains(out, "nan-route") {
		t.Fatalf("NaN/Inf polluted metrics output:\n%s", out)
	}
	if _, ok := cpuSeconds(); ok && !strings.Contains(out, "# TYPE acentric_process_cpu_seconds_total counter") {
		t.Fatalf("expected cpu_seconds_total to have type counter:\n%s", out)
	}
}

func TestUpdaterFolderDataLockDownloadsAndGitHubFeed(t *testing.T) {
	dir := t.TempDir()

	// UpdaterFolder: alive heartbeat window, atomic WriteRequest, newline rejection.
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	uf := NewUpdaterFolder(dir, func() time.Time { return now })
	if uf.Status() != nil {
		t.Fatal("expected nil Status without alive file")
	}
	_ = os.WriteFile(filepath.Join(dir, "alive"), []byte(strconv.FormatInt(now.Unix(), 10)), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "status"), []byte("state=waiting\nversion=2.0.0\n"), 0o600)
	st := uf.Status()
	if st == nil || st.State != "waiting" || st.Version == nil || *st.Version != "2.0.0" {
		t.Fatalf("unexpected UpdaterFolder.Status: %+v", st)
	}
	if err := uf.WriteRequest(protocol.UpdateRequestRecord{Version: "2.0.0\naction=evil"}); err == nil {
		t.Fatal("expected newline in Version to be rejected")
	}
	if err := uf.WriteRequest(protocol.UpdateRequestRecord{Version: "2.0.0"}); err != nil {
		t.Fatalf("WriteRequest: %v", err)
	}
	rawReq, err := os.ReadFile(filepath.Join(dir, "request"))
	if err != nil || !strings.Contains(string(rawReq), "version=2.0.0\n") {
		t.Fatalf("unexpected request file: %q, err=%v", string(rawReq), err)
	}

	// DataLock: second concurrent AcquireDataLock fails, succeeds after Release.
	lockDir := filepath.Join(dir, "data")
	l1, err := AcquireDataLock(lockDir)
	if err != nil {
		t.Fatalf("AcquireDataLock #1: %v", err)
	}
	if _, err := AcquireDataLock(lockDir); err == nil {
		t.Fatal("expected second AcquireDataLock on same dir to fail")
	}
	if err := l1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := AcquireDataLock(lockDir)
	if err != nil {
		t.Fatalf("AcquireDataLock after Release: %v", err)
	}
	_ = l2.Release()

	// DirBinaryProvider: rejects path traversal and serves valid platform binaries.
	binDir := filepath.Join(dir, "bins")
	_ = os.MkdirAll(filepath.Join(binDir, "linux", "amd64"), 0o755)
	_ = os.WriteFile(filepath.Join(binDir, "linux", "amd64", "acentric-machine"), []byte("bin"), 0o755)
	prov := &DirBinaryProvider{Dir: binDir}
	if _, _, err := prov.GetBinary("..", "amd64"); !errors.Is(err, kit.ErrNotFound) {
		t.Fatalf("traversal err = %v, want ErrNotFound", err)
	}
	if b, sha, err := prov.GetBinary("linux", "amd64"); err != nil || string(b) != "bin" || len(sha) != 64 {
		t.Fatalf("GetBinary = (%q, %q, %v)", b, sha, err)
	}

	// GitHubReleaseFeed: prod vs nightly parsing.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"tag_name":"v1.2.3","name":"v1.2.3","draft":false,"prerelease":false,"published_at":"2026-12-10T12:00:00Z","body":"prod"},
			{"tag_name":"v1.2.4","name":"v1.2.4","draft":true,"prerelease":false,"published_at":"2026-12-10T12:00:00Z","body":"draft"},
			{"tag_name":"nightly","name":"Nightly (nightly-20261210)","draft":false,"prerelease":true,"published_at":"2026-12-10T12:00:00Z","body":"n"}
		]`))
	}))
	defer srv.Close()
	gh := &GitHubReleaseFeed{URL: srv.URL, Client: srv.Client()}
	prod, err := gh.Fetch(context.Background(), "prod")
	if err != nil || len(prod) != 1 || prod[0].Version != "1.2.3" {
		t.Fatalf("GitHubReleaseFeed(prod) = (%+v, %v)", prod, err)
	}
	nightly, err := gh.Fetch(context.Background(), "nightly")
	if err != nil || len(nightly) != 1 || nightly[0].Version != "nightly-20261210" {
		t.Fatalf("GitHubReleaseFeed(nightly) = (%+v, %v)", nightly, err)
	}
}
