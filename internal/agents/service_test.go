package agents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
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

func (m *memoryAgentStore) AddDeployment(_ context.Context, dep DeploymentRecord, activate bool) (AgentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ag, ok := m.agents[dep.AgentID]
	if !ok {
		return AgentRecord{}, kit.ErrNotFound
	}
	m.deployments[dep.AgentID] = append(m.deployments[dep.AgentID], dep)
	ag.LatestVersion = dep.Version
	ag.LatestDeployID = dep.ID
	if activate {
		ag.ActiveVersion = dep.Version
		ag.ActiveDeployID = dep.ID
	}
	m.agents[ag.ID] = ag
	return ag, nil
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
