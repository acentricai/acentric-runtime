package agents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type memoryAgentStore struct {
	mu          sync.Mutex
	agents      map[string]AgentRecord
	deployments map[string][]DeploymentRecord
	secrets     map[string]map[string]kit.SealedSecretRecord
	hasActors   map[string]bool
}

func newMemoryAgentStore() *memoryAgentStore {
	return &memoryAgentStore{
		agents:      make(map[string]AgentRecord),
		deployments: make(map[string][]DeploymentRecord),
		secrets:     make(map[string]map[string]kit.SealedSecretRecord),
		hasActors:   make(map[string]bool),
	}
}

func (m *memoryAgentStore) CreateAgentWithDeployment(_ context.Context, agent AgentRecord, dep DeploymentRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.agents {
		if existing.Name == agent.Name {
			return kit.ErrNameTaken
		}
	}
	m.agents[agent.ID] = agent
	m.deployments[agent.ID] = append(m.deployments[agent.ID], dep)
	return nil
}

func (m *memoryAgentStore) AddDeployment(_ context.Context, dep DeploymentRecord, activate bool) (AgentRecord, DeploymentRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ag, ok := m.agents[dep.AgentID]
	if !ok {
		return AgentRecord{}, DeploymentRecord{}, false, kit.ErrNotFound
	}
	if ag.LatestDeployID != "" && dep.Hash != "" {
		for _, d := range m.deployments[dep.AgentID] {
			if d.ID == ag.LatestDeployID && d.Hash == dep.Hash {
				return ag, d, false, nil
			}
		}
	}
	dep.Version = ag.LatestVersion + 1
	m.deployments[dep.AgentID] = append(m.deployments[dep.AgentID], dep)
	ag.LatestVersion = dep.Version
	ag.LatestDeployID = dep.ID
	if activate {
		ag.ActiveVersion = dep.Version
		ag.ActiveDeployID = dep.ID
	}
	m.agents[ag.ID] = ag
	return ag, dep, true, nil
}

func (m *memoryAgentStore) GetAgent(_ context.Context, idOrName string) (*AgentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ag := range m.agents {
		if ag.ID == idOrName || ag.Name == idOrName {
			cp := ag
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryAgentStore) ListAgents(_ context.Context, nameFilter string, limit int, _ string) ([]AgentRecord, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []AgentRecord
	for _, ag := range m.agents {
		if nameFilter == "" || ag.Name == nameFilter {
			out = append(out, ag)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil, nil
}

func (m *memoryAgentStore) SetAgentActiveVersion(_ context.Context, agentID string, version int) (AgentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ag, ok := m.agents[agentID]
	if !ok {
		return AgentRecord{}, kit.ErrNotFound
	}
	for _, d := range m.deployments[agentID] {
		if d.Version == version {
			ag.ActiveVersion = d.Version
			ag.ActiveDeployID = d.ID
			m.agents[agentID] = ag
			return ag, nil
		}
	}
	return AgentRecord{}, kit.ErrNotFound
}

func (m *memoryAgentStore) DeleteAgent(_ context.Context, agentID string, force bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agents[agentID]; !ok {
		return kit.ErrNotFound
	}
	if m.hasActors[agentID] && !force {
		return kit.ErrConflict
	}
	delete(m.agents, agentID)
	delete(m.deployments, agentID)
	delete(m.secrets, agentID)
	return nil
}

func (m *memoryAgentStore) GetDeployment(_ context.Context, agentID, deployID string) (*DeploymentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.deployments[agentID] {
		if d.ID == deployID {
			cp := d
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryAgentStore) GetDeploymentByVersion(_ context.Context, agentID string, version int) (*DeploymentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.deployments[agentID] {
		if d.Version == version {
			cp := d
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (m *memoryAgentStore) ListDeployments(_ context.Context, agentID string, limit int, _ string) ([]DeploymentRecord, *string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	deps := append([]DeploymentRecord{}, m.deployments[agentID]...)
	sort.Slice(deps, func(i, j int) bool { return deps[i].Version > deps[j].Version })
	if len(deps) > limit {
		deps = deps[:limit]
	}
	return deps, nil, nil
}

func (m *memoryAgentStore) ListAgentSecrets(_ context.Context, agentID string) ([]kit.SealedSecretRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []kit.SealedSecretRecord
	for _, s := range m.secrets[agentID] {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *memoryAgentStore) GetAgentSecret(_ context.Context, agentID, name string) (*kit.SealedSecretRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.secrets[agentID][name]
	if !ok {
		return nil, kit.ErrNotFound
	}
	cp := s
	return &cp, nil
}

func (m *memoryAgentStore) SetAgentSecret(_ context.Context, agentID string, sec kit.SealedSecretRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.secrets[agentID] == nil {
		m.secrets[agentID] = make(map[string]kit.SealedSecretRecord)
	}
	m.secrets[agentID][sec.Name] = sec
	return nil
}

func (m *memoryAgentStore) DeleteAgentSecret(_ context.Context, agentID, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.secrets[agentID][name]; !ok {
		return kit.ErrNotFound
	}
	delete(m.secrets[agentID], name)
	return nil
}

type memBlobs struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (b *memBlobs) Put(_ context.Context, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	d := hex.EncodeToString(sum[:])
	b.mu.Lock()
	if b.m == nil {
		b.m = make(map[string][]byte)
	}
	b.m[d] = append([]byte(nil), data...)
	b.mu.Unlock()
	return d, nil
}

func (b *memBlobs) Get(_ context.Context, digest string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.m[digest]
	if !ok {
		return nil, kit.ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (b *memBlobs) Delete(_ context.Context, digest string) error {
	b.mu.Lock()
	delete(b.m, digest)
	b.mu.Unlock()
	return nil
}

type stubInspector struct {
	def protocol.AgentDefinition
	err error
}

func (s stubInspector) Inspect(_ context.Context, _, _ string) (protocol.AgentDefinition, error) {
	return s.def, s.err
}

func TestDeployDedupeRollbackSecretsAndDelete(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sealer, err := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x77}, 32))
	if err != nil {
		t.Fatalf("NewAESGCMSealer: %v", err)
	}

	store := newMemoryAgentStore()
	blobs := &memBlobs{}
	inspector := stubInspector{def: protocol.AgentDefinition{
		Providers: []protocol.AgentProviderDef{{ID: "anthropic"}},
		Secrets:   []string{"DB_URL", "API_TOKEN"},
	}}
	svc := NewService(store, blobs, sealer, inspector, func() time.Time { return now })
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	// Unsupported protocol version is rejected.
	if _, err := svc.Deploy(ctx, owner, protocol.DeployRequest{
		Agent:    "writer",
		Code:     "export default {}",
		Manifest: protocol.DeploymentManifest{Protocol: 99},
	}); !errors.Is(err, kit.ErrUnsupportedProtocol) {
		t.Fatalf("unsupported protocol err = %v, want ErrUnsupportedProtocol", err)
	}

	// First deploy creates v1 active + reports both secrets unset.
	d1, err := svc.Deploy(ctx, owner, protocol.DeployRequest{
		Agent:    "writer",
		Code:     "export default { v: 1 }",
		Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
	})
	if err != nil {
		t.Fatalf("Deploy v1: %v", err)
	}
	if !d1.Created || d1.Agent.ActiveDeployment.Version != 1 || len(d1.UnsetSecrets) != 2 {
		t.Fatalf("unexpected v1 deploy: %+v", d1)
	}

	// Setting one secret reduces UnsetSecrets on deduplicated re-deploy.
	if err := svc.SetSecret(ctx, owner, "writer", "DB_URL", "postgres://secret"); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}
	d1Dup, err := svc.Deploy(ctx, owner, protocol.DeployRequest{
		Agent:    "writer",
		Code:     "export default { v: 1 }",
		Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
	})
	if err != nil {
		t.Fatalf("Deploy v1 dup: %v", err)
	}
	if d1Dup.Created || len(d1Dup.UnsetSecrets) != 1 || d1Dup.UnsetSecrets[0] != "API_TOKEN" {
		t.Fatalf("unexpected dedupe deploy: %+v", d1Dup)
	}

	// Deploy v2 with activate=false keeps active at v1 while latest becomes v2.
	activateFalse := false
	d2, err := svc.Deploy(ctx, owner, protocol.DeployRequest{
		Agent:    "writer",
		Code:     "export default { v: 2 }",
		Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
		Activate: &activateFalse,
	})
	if err != nil {
		t.Fatalf("Deploy v2: %v", err)
	}
	if !d2.Created || d2.Agent.ActiveDeployment.Version != 1 || d2.Agent.LatestDeployment.Version != 2 {
		t.Fatalf("unexpected v2 deploy: %+v", d2)
	}

	// Promote active version to v2 and read back stored deployment code.
	promoted, err := svc.SetActiveVersion(ctx, owner, "writer", 2)
	if err != nil || promoted.ActiveDeployment.Version != 2 {
		t.Fatalf("SetActiveVersion(2) = (%+v, %v)", promoted, err)
	}
	code, err := svc.GetDeploymentCode(ctx, owner, "writer", d2.Deployment.ID)
	if err != nil || code != "export default { v: 2 }" {
		t.Fatalf("GetDeploymentCode = (%q, %v)", code, err)
	}

	// Delete blocked while actors exist unless force=true.
	store.hasActors[d1.Agent.ID] = true
	if err := svc.DeleteAgent(ctx, owner, "writer", false); !errors.Is(err, kit.ErrConflict) {
		t.Fatalf("DeleteAgent(force=false) err = %v, want ErrConflict", err)
	}
	if err := svc.DeleteAgent(ctx, owner, "writer", true); err != nil {
		t.Fatalf("DeleteAgent(force=true): %v", err)
	}
}

type recordedAudit struct {
	action   string
	resource string
	id       string
	name     string
	details  map[string]any
}

type auditSpy struct {
	mu     sync.Mutex
	events []recordedAudit
}

func (a *auditSpy) RecordAudit(_ context.Context, _ protocol.Principal, action, resource, id, name string, details map[string]any) {
	a.mu.Lock()
	a.events = append(a.events, recordedAudit{action: action, resource: resource, id: id, name: name, details: details})
	a.mu.Unlock()
}

func (a *auditSpy) list() []recordedAudit {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]recordedAudit(nil), a.events...)
}

type funcInspector func(ctx context.Context, key, code string) (protocol.AgentDefinition, error)

func (f funcInspector) Inspect(ctx context.Context, key, code string) (protocol.AgentDefinition, error) {
	return f(ctx, key, code)
}

func TestValidationAuditAndUnsetSecretDedupe(t *testing.T) {
	ctx := context.Background()
	sealer, err := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x55}, 32))
	if err != nil {
		t.Fatalf("NewAESGCMSealer: %v", err)
	}
	store := newMemoryAgentStore()
	blobs := &memBlobs{}
	inspector := funcInspector(func(_ context.Context, _, code string) (protocol.AgentDefinition, error) {
		if code == "bad-bundle" {
			return protocol.AgentDefinition{}, errors.New("syntax error")
		}
		return protocol.AgentDefinition{
			Secrets: []string{"TOKEN", "TOKEN", "OTHER"},
		}, nil
	})
	svc := NewService(store, blobs, sealer, inspector, nil)
	audit := &auditSpy{}
	svc.SetAudit(audit)
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	// Slug / reserved prefix / empty / oversize / inspector failure guards.
	validManifest := protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion}
	for _, tc := range []struct {
		name string
		req  protocol.DeployRequest
		want error
	}{
		{"invalid slug", protocol.DeployRequest{Agent: "Bad Name", Manifest: validManifest, Code: "x"}, kit.ErrInvalidRequest},
		{"reserved prefix", protocol.DeployRequest{Agent: "agt_reserved", Manifest: validManifest, Code: "x"}, kit.ErrInvalidRequest},
		{"empty code", protocol.DeployRequest{Agent: "writer", Manifest: validManifest, Code: ""}, kit.ErrInvalidRequest},
		{"oversize code", protocol.DeployRequest{Agent: "writer", Manifest: validManifest, Code: strings.Repeat("a", maxBundleBytes+1)}, kit.ErrInvalidRequest},
		{"inspect error", protocol.DeployRequest{Agent: "writer", Manifest: validManifest, Code: "bad-bundle"}, kit.ErrInvalidAgent},
	} {
		if _, err := svc.Deploy(ctx, owner, tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}

	// Deploy deduplicates duplicate declared secret names in UnsetSecrets.
	d1, err := svc.Deploy(ctx, owner, protocol.DeployRequest{Agent: "writer", Manifest: validManifest, Code: "export default 1"})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if len(d1.UnsetSecrets) != 2 || d1.UnsetSecrets[0] != "TOKEN" || d1.UnsetSecrets[1] != "OTHER" {
		t.Fatalf("UnsetSecrets = %v, want [TOKEN OTHER]", d1.UnsetSecrets)
	}

	// SetActiveVersion validation & unknown version.
	if _, err := svc.SetActiveVersion(ctx, owner, "writer", 0); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("SetActiveVersion(0) = %v, want ErrInvalidRequest", err)
	}
	if _, err := svc.SetActiveVersion(ctx, owner, "writer", 99); !errors.Is(err, kit.ErrNotFound) {
		t.Fatalf("SetActiveVersion(99) = %v, want ErrNotFound", err)
	}

	// Invalid secret name rejected; valid secret stored sealed and never leaked into audit.
	if err := svc.SetSecret(ctx, owner, "writer", "bad-name", "val"); !errors.Is(err, kit.ErrInvalidRequest) {
		t.Fatalf("SetSecret invalid name = %v, want ErrInvalidRequest", err)
	}
	secretVal := "super-secret-plaintext-123"
	if err := svc.SetSecret(ctx, owner, "writer", "TOKEN", secretVal); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}
	listSec, err := svc.ListSecrets(ctx, owner, "writer")
	if err != nil || len(listSec.Items) != 1 || listSec.Items[0].Name != "TOKEN" {
		t.Fatalf("ListSecrets = (%+v, %v)", listSec, err)
	}
	if err := svc.DeleteSecret(ctx, owner, "writer", "MISSING"); !errors.Is(err, kit.ErrNotFound) {
		t.Fatalf("DeleteSecret missing = %v, want ErrNotFound", err)
	}
	if err := svc.DeleteSecret(ctx, owner, "writer", "TOKEN"); err != nil {
		t.Fatalf("DeleteSecret: %v", err)
	}

	// Deduplicated redeploy does not emit another deployment.create audit event.
	if _, err := svc.Deploy(ctx, owner, protocol.DeployRequest{Agent: "writer", Manifest: validManifest, Code: "export default 1"}); err != nil {
		t.Fatalf("dedupe Deploy: %v", err)
	}
	if _, err := svc.SetActiveVersion(ctx, owner, "writer", 1); err != nil {
		t.Fatalf("SetActiveVersion(1): %v", err)
	}
	if err := svc.DeleteAgent(ctx, owner, "writer", false); err != nil {
		t.Fatalf("DeleteAgent: %v", err)
	}

	var actions []string
	for _, ev := range audit.list() {
		actions = append(actions, ev.action)
		for _, v := range ev.details {
			if s, ok := v.(string); ok && strings.Contains(s, secretVal) {
				t.Fatalf("audit leaked secret value in %+v", ev)
			}
		}
	}
	wantActions := []string{"deployment.create", "agent.secret.set", "agent.secret.delete", "agent.update", "agent.delete"}
	if strings.Join(actions, ",") != strings.Join(wantActions, ",") {
		t.Fatalf("audit actions = %v, want %v", actions, wantActions)
	}
}

func TestRBACAndExistenceOracleHardening(t *testing.T) {
	ctx := context.Background()
	sealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x66}, 32))
	store := newMemoryAgentStore()
	svc := NewService(store, &memBlobs{}, sealer, stubInspector{}, nil)
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}
	manifest := protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion}

	dA, err := svc.Deploy(ctx, owner, protocol.DeployRequest{Agent: "agent-a", Manifest: manifest, Code: "a"})
	if err != nil {
		t.Fatalf("Deploy agent-a: %v", err)
	}
	if _, err := svc.Deploy(ctx, owner, protocol.DeployRequest{Agent: "agent-b", Manifest: manifest, Code: "b"}); err != nil {
		t.Fatalf("Deploy agent-b: %v", err)
	}

	actorKey := protocol.Principal{
		Kind:        protocol.PrincipalKey,
		Scope:       &protocol.KeyScope{Kind: protocol.ScopeActor, Actor: "act_1"},
		Permissions: []protocol.Permission{protocol.PermAgentsRead, protocol.PermAgentsDeploy, protocol.PermSecretsWrite},
	}
	noPermEngineKey := protocol.Principal{
		Kind:        protocol.PrincipalKey,
		Scope:       &protocol.KeyScope{Kind: protocol.ScopeEngine},
		Permissions: []protocol.Permission{protocol.PermUsageRead},
	}
	agentAKey := protocol.Principal{
		Kind:        protocol.PrincipalKey,
		Scope:       &protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: dA.Agent.ID},
		Permissions: []protocol.Permission{protocol.PermAgentsRead},
	}

	// Actor-scoped key and engine key lacking permission must get ErrForbidden even for non-existent agents.
	for _, p := range []protocol.Principal{actorKey, noPermEngineKey} {
		if _, err := svc.GetAgent(ctx, p, "nonexistent"); !errors.Is(err, kit.ErrForbidden) {
			t.Errorf("GetAgent(nonexistent) for %+v = %v, want ErrForbidden", p.Scope, err)
		}
		if _, err := svc.Deploy(ctx, p, protocol.DeployRequest{Agent: "nonexistent", Manifest: manifest, Code: "x"}); !errors.Is(err, kit.ErrForbidden) {
			t.Errorf("Deploy(nonexistent) for %+v = %v, want ErrForbidden", p.Scope, err)
		}
	}

	// Agent-scoped key reads its own agent via ListAgents & GetAgent, but gets ErrForbidden
	// on both another existing agent and a non-existent agent (no 404 vs 403 oracle).
	listed, err := svc.ListAgents(ctx, agentAKey, "", 50, "")
	if err != nil || len(listed.Items) != 1 || listed.Items[0].ID != dA.Agent.ID {
		t.Fatalf("ListAgents(agentAKey) = (%+v, %v)", listed, err)
	}
	filtered, err := svc.ListAgents(ctx, agentAKey, "agent-b", 50, "")
	if err != nil || len(filtered.Items) != 0 {
		t.Fatalf("ListAgents(agentAKey, filter=agent-b) = (%+v, %v)", filtered, err)
	}
	if _, err := svc.GetAgent(ctx, agentAKey, "agent-a"); err != nil {
		t.Fatalf("GetAgent(agent-a) with agentAKey: %v", err)
	}
	if _, err := svc.GetAgent(ctx, agentAKey, "agent-b"); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("GetAgent(agent-b) with agentAKey = %v, want ErrForbidden", err)
	}
	if _, err := svc.GetAgent(ctx, agentAKey, "nonexistent"); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("GetAgent(nonexistent) with agentAKey = %v, want ErrForbidden", err)
	}
	// Missing deploy permission on own agent is forbidden.
	if _, err := svc.SetActiveVersion(ctx, agentAKey, "agent-a", 1); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("SetActiveVersion with read-only agent key = %v, want ErrForbidden", err)
	}
}

func TestConcurrentDeployVersioningAndDedupe(t *testing.T) {
	ctx := context.Background()
	sealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x44}, 32))
	store := newMemoryAgentStore()
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}
	manifest := protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion}

	// Force two concurrent deploys to pass GetAgent & fast-path dedupe before entering AddDeployment.
	barrier := make(chan struct{})
	var arrived sync.WaitGroup
	arrived.Add(2)
	var useBarrier sync.Mutex
	blocking := false

	svc := NewService(store, &memBlobs{}, sealer, funcInspector(func(_ context.Context, _, _ string) (protocol.AgentDefinition, error) {
		useBarrier.Lock()
		b := blocking
		useBarrier.Unlock()
		if b {
			arrived.Done()
			<-barrier
		}
		return protocol.AgentDefinition{}, nil
	}), nil)
	audit := &auditSpy{}
	svc.SetAudit(audit)

	if _, err := svc.Deploy(ctx, owner, protocol.DeployRequest{Agent: "race-agent", Manifest: manifest, Code: "v1"}); err != nil {
		t.Fatalf("Deploy v1: %v", err)
	}

	// 1. Two concurrent distinct deploys allocate sequential versions v2 and v3 cleanly.
	useBarrier.Lock()
	blocking = true
	useBarrier.Unlock()

	results := make([]protocol.DeployResponse, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, code := range []string{"v-alpha", "v-beta"} {
		wg.Add(1)
		go func(idx int, c string) {
			defer wg.Done()
			results[idx], errs[idx] = svc.Deploy(ctx, owner, protocol.DeployRequest{Agent: "race-agent", Manifest: manifest, Code: c})
		}(i, code)
	}
	arrived.Wait()
	close(barrier)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent distinct deploys failed: %v, %v", errs[0], errs[1])
	}
	vSet := map[int]bool{results[0].Deployment.Version: true, results[1].Deployment.Version: true}
	if !results[0].Created || !results[1].Created || !vSet[2] || !vSet[3] {
		t.Fatalf("expected versions {2,3} both created, got %+v and %+v", results[0], results[1])
	}

	// 2. Two concurrent identical deploys deduplicate atomically into a single v4 + single audit event.
	barrier = make(chan struct{})
	arrived.Add(2)
	beforeAudit := len(audit.list())

	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = svc.Deploy(ctx, owner, protocol.DeployRequest{Agent: "race-agent", Manifest: manifest, Code: "v-same"})
		}(i)
	}
	arrived.Wait()
	close(barrier)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent identical deploys failed: %v, %v", errs[0], errs[1])
	}
	createdCount := 0
	for _, r := range results {
		if r.Created {
			createdCount++
		}
		if r.Deployment.Version != 4 {
			t.Fatalf("expected both concurrent identical deploys to return version 4, got %+v", r)
		}
	}
	if createdCount != 1 {
		t.Fatalf("createdCount = %d, want 1", createdCount)
	}
	if got := len(audit.list()) - beforeAudit; got != 1 {
		t.Fatalf("audit events for concurrent identical deploy = %d, want 1", got)
	}

	// 3. Two concurrent first-time deploys of a brand-new agent serialize cleanly without 409 conflict.
	barrier = make(chan struct{})
	arrived.Add(2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = svc.Deploy(ctx, owner, protocol.DeployRequest{
				Agent:    "brand-new-race-agent",
				Manifest: manifest,
				Code:     fmt.Sprintf("init-%d", idx),
			})
		}(i)
	}
	arrived.Wait()
	close(barrier)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent initial deploys failed: %v, %v", errs[0], errs[1])
	}
	initVers := map[int]bool{results[0].Deployment.Version: true, results[1].Deployment.Version: true}
	if !initVers[1] || !initVers[2] || results[0].Agent.ID != results[1].Agent.ID {
		t.Fatalf("expected initial versions {1,2} on same agent, got %+v and %+v", results[0], results[1])
	}
}
