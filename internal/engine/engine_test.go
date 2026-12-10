package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// --- Minimal in-memory doubles (no HTTP, no SQLite, no sub-adapter imports) ---

type memBlobs struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemBlobs() *memBlobs { return &memBlobs{data: make(map[string][]byte)} }

func (b *memBlobs) Put(_ context.Context, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	b.mu.Lock()
	b.data[digest] = append([]byte(nil), data...)
	b.mu.Unlock()
	return digest, nil
}

func (b *memBlobs) Get(_ context.Context, digest string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.data[digest]
	if !ok {
		return nil, kit.ErrNotFound
	}
	return append([]byte(nil), raw...), nil
}

func (b *memBlobs) Delete(_ context.Context, digest string) error {
	b.mu.Lock()
	delete(b.data, digest)
	b.mu.Unlock()
	return nil
}

type memBus struct {
	mu   sync.Mutex
	subs map[string][]chan []byte
}

func newMemBus() *memBus { return &memBus{subs: make(map[string][]chan []byte)} }

func (b *memBus) Publish(_ context.Context, topic string, payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ch := range b.subs[topic] {
		select {
		case ch <- append([]byte(nil), payload...):
		default:
		}
	}
	return nil
}

func (b *memBus) Subscribe(_ context.Context, topic string) (<-chan []byte, func(), error) {
	ch := make(chan []byte, 32)
	b.mu.Lock()
	b.subs[topic] = append(b.subs[topic], ch)
	b.mu.Unlock()
	unsub := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		list := b.subs[topic]
		for i, c := range list {
			if c == ch {
				b.subs[topic] = append(list[:i], list[i+1:]...)
				break
			}
		}
	}
	return ch, unsub, nil
}

type memEngineStore struct {
	Store // nil fallback for unused sibling sub-store methods

	mu           sync.Mutex
	agents       map[string]agents.AgentRecord
	deployments  map[string]agents.DeploymentRecord
	agentSecrets map[string]map[string]kit.SealedSecretRecord
	accounts     map[string]providers.AccountRecord
	actors       map[string]ActorRecord
	actorBlobs   map[string]map[string]string
	actorSecrets map[string]map[string]kit.SealedSecretRecord
	actorMCPs    map[string]map[string]ActorMCPRecord
	actorEnv     map[string]map[string]kit.SealedSecretRecord
	inputs       map[string][]ActorInputRecord
	messages     map[string][]protocol.ConversationEntry
	pendingTools map[string][]PendingToolCallRecord
	turns        map[string]ActorTurnRecord
	tasks        map[string]map[string]TaskRecord
	compactions  map[string][]CompactionRecord
	reasoning    map[string]ReasoningRecord
	stopping     map[string]int64
	kv           map[string]map[string]protocol.StoreEntry
	taskSeq      int
}

func newMemEngineStore() *memEngineStore {
	return &memEngineStore{
		agents:       make(map[string]agents.AgentRecord),
		deployments:  make(map[string]agents.DeploymentRecord),
		agentSecrets: make(map[string]map[string]kit.SealedSecretRecord),
		accounts:     make(map[string]providers.AccountRecord),
		actors:       make(map[string]ActorRecord),
		actorBlobs:   make(map[string]map[string]string),
		actorSecrets: make(map[string]map[string]kit.SealedSecretRecord),
		actorMCPs:    make(map[string]map[string]ActorMCPRecord),
		actorEnv:     make(map[string]map[string]kit.SealedSecretRecord),
		inputs:       make(map[string][]ActorInputRecord),
		messages:     make(map[string][]protocol.ConversationEntry),
		pendingTools: make(map[string][]PendingToolCallRecord),
		turns:        make(map[string]ActorTurnRecord),
		tasks:        make(map[string]map[string]TaskRecord),
		compactions:  make(map[string][]CompactionRecord),
		reasoning:    make(map[string]ReasoningRecord),
		stopping:     make(map[string]int64),
		kv:           make(map[string]map[string]protocol.StoreEntry),
	}
}

func (s *memEngineStore) GetAgent(_ context.Context, idOrName string) (*agents.AgentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.agents[idOrName]; ok {
		cp := rec
		return &cp, nil
	}
	for _, rec := range s.agents {
		if rec.Name == idOrName {
			cp := rec
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (s *memEngineStore) GetDeployment(_ context.Context, agentID, id string) (*agents.DeploymentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.deployments[id]
	if !ok || (agentID != "" && rec.AgentID != agentID) {
		return nil, kit.ErrNotFound
	}
	cp := rec
	return &cp, nil
}

func (s *memEngineStore) GetDeploymentByVersion(_ context.Context, agentID string, version int) (*agents.DeploymentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.deployments {
		if rec.AgentID == agentID && rec.Version == version {
			cp := rec
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (s *memEngineStore) GetAgentSecret(_ context.Context, agentID, name string) (*kit.SealedSecretRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.agentSecrets[agentID]; m != nil {
		if rec, ok := m[name]; ok {
			cp := rec
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (s *memEngineStore) ListAgentSecrets(_ context.Context, agentID string) ([]kit.SealedSecretRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []kit.SealedSecretRecord
	for _, rec := range s.agentSecrets[agentID] {
		out = append(out, rec)
	}
	return out, nil
}

func (s *memEngineStore) GetAccount(_ context.Context, id string) (*providers.AccountRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.accounts[id]
	if !ok {
		return nil, kit.ErrNotFound
	}
	cp := rec
	return &cp, nil
}

func (s *memEngineStore) ListAccounts(_ context.Context, providerFilter string, _ int, _ string) ([]providers.AccountRecord, *string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []providers.AccountRecord
	for _, rec := range s.accounts {
		if providerFilter == "" || rec.Provider == providerFilter {
			out = append(out, rec)
		}
	}
	return out, nil, nil
}

func (s *memEngineStore) UpdateAccount(_ context.Context, acc providers.AccountRecord) (providers.AccountRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.accounts[acc.ID]; !ok {
		return providers.AccountRecord{}, kit.ErrNotFound
	}
	s.accounts[acc.ID] = acc
	return acc, nil
}

func (s *memEngineStore) LinkActorBlob(_ context.Context, actorID, digest, mediaType string, _ int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.actorBlobs[actorID] == nil {
		s.actorBlobs[actorID] = make(map[string]string)
	}
	s.actorBlobs[actorID][digest] = mediaType
	return nil
}

func (s *memEngineStore) HasActorBlob(_ context.Context, actorID, digest string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mt, ok := s.actorBlobs[actorID][digest]
	return mt, ok, nil
}

func (s *memEngineStore) CreateCompaction(_ context.Context, comp CompactionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Store newest-first to match sqlstore.ListCompactions ordering.
	s.compactions[comp.ActorID] = append([]CompactionRecord{comp}, s.compactions[comp.ActorID]...)
	return nil
}

func (s *memEngineStore) CreateActor(_ context.Context, actor ActorRecord, secrets []kit.SealedSecretRecord, mcps []ActorMCPRecord, env []kit.SealedSecretRecord) (ActorRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if actor.ExternalID != nil {
		for _, prev := range s.actors {
			if prev.AgentID == actor.AgentID && prev.ExternalID != nil && *prev.ExternalID == *actor.ExternalID {
				return ActorRecord{}, kit.ErrConflict
			}
		}
	}
	s.actors[actor.ID] = actor
	if len(secrets) > 0 {
		s.actorSecrets[actor.ID] = make(map[string]kit.SealedSecretRecord, len(secrets))
		for _, sec := range secrets {
			s.actorSecrets[actor.ID][sec.Name] = sec
		}
	}
	if len(mcps) > 0 {
		s.actorMCPs[actor.ID] = make(map[string]ActorMCPRecord, len(mcps))
		for _, m := range mcps {
			s.actorMCPs[actor.ID][m.Name] = m
		}
	}
	if len(env) > 0 {
		s.actorEnv[actor.ID] = make(map[string]kit.SealedSecretRecord, len(env))
		for _, e := range env {
			s.actorEnv[actor.ID][e.Name] = e
		}
	}
	return actor, nil
}

func (s *memEngineStore) DeleteActor(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.actors[id]; !ok {
		return kit.ErrNotFound
	}
	delete(s.actors, id)
	return nil
}

func (s *memEngineStore) UpsertActorMCP(_ context.Context, actorID string, mcp ActorMCPRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.actorMCPs[actorID] == nil {
		s.actorMCPs[actorID] = make(map[string]ActorMCPRecord)
	}
	s.actorMCPs[actorID][mcp.Name] = mcp
	return nil
}

func (s *memEngineStore) DeleteActorMCP(_ context.Context, actorID, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.actorMCPs[actorID][name]; !ok {
		return kit.ErrNotFound
	}
	delete(s.actorMCPs[actorID], name)
	return nil
}

func (s *memEngineStore) SetActorEnv(_ context.Context, actorID string, env kit.SealedSecretRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.actorEnv[actorID] == nil {
		s.actorEnv[actorID] = make(map[string]kit.SealedSecretRecord)
	}
	s.actorEnv[actorID][env.Name] = env
	return nil
}

func (s *memEngineStore) DeleteActorEnv(_ context.Context, actorID, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.actorEnv[actorID][name]; !ok {
		return kit.ErrNotFound
	}
	delete(s.actorEnv[actorID], name)
	return nil
}

func (s *memEngineStore) GetActor(_ context.Context, id string) (*ActorRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.actors[id]
	if !ok {
		return nil, kit.ErrNotFound
	}
	cp := rec
	return &cp, nil
}

func (s *memEngineStore) GetActorByExternalID(_ context.Context, agentID, externalID string) (*ActorRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.actors {
		if rec.AgentID == agentID && rec.ExternalID != nil && *rec.ExternalID == externalID {
			cp := rec
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (s *memEngineStore) ListActors(_ context.Context, filter ActorListFilter, _ int, _ string) ([]ActorRecord, *string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ActorRecord
	for _, rec := range s.actors {
		if filter.AgentID != "" && rec.AgentID != filter.AgentID {
			continue
		}
		if filter.ParentID != "" && (rec.ParentID == nil || *rec.ParentID != filter.ParentID) {
			continue
		}
		out = append(out, rec)
	}
	return out, nil, nil
}

func (s *memEngineStore) UpdateActor(_ context.Context, actor ActorRecord, expectedEpoch int64) (ActorRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.actors[actor.ID]
	if !ok {
		return ActorRecord{}, kit.ErrNotFound
	}
	if cur.Epoch != expectedEpoch {
		return ActorRecord{}, kit.ErrConflict
	}
	actor.Epoch = expectedEpoch + 1
	s.actors[actor.ID] = actor
	return actor, nil
}

func (s *memEngineStore) GetActorSecret(_ context.Context, actorID, name string) (*kit.SealedSecretRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.actorSecrets[actorID]; m != nil {
		if rec, ok := m[name]; ok {
			cp := rec
			return &cp, nil
		}
	}
	return nil, kit.ErrNotFound
}

func (s *memEngineStore) SetActorSecret(_ context.Context, actorID string, sec kit.SealedSecretRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.actorSecrets[actorID] == nil {
		s.actorSecrets[actorID] = make(map[string]kit.SealedSecretRecord)
	}
	s.actorSecrets[actorID][sec.Name] = sec
	return nil
}

func (s *memEngineStore) ListActorSecrets(_ context.Context, actorID string) ([]kit.SealedSecretRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []kit.SealedSecretRecord
	for _, sec := range s.actorSecrets[actorID] {
		out = append(out, sec)
	}
	return out, nil
}

func (s *memEngineStore) ListActorMCPs(_ context.Context, actorID string) ([]ActorMCPRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ActorMCPRecord
	for _, m := range s.actorMCPs[actorID] {
		out = append(out, m)
	}
	return out, nil
}

func (s *memEngineStore) ListActorEnv(_ context.Context, actorID string) ([]kit.SealedSecretRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []kit.SealedSecretRecord
	for _, e := range s.actorEnv[actorID] {
		out = append(out, e)
	}
	return out, nil
}

func (s *memEngineStore) CreateActorInput(_ context.Context, in ActorInputRecord) (ActorInputRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.ExternalID != nil {
		for _, prev := range s.inputs[in.ActorID] {
			if prev.ExternalID != nil && *prev.ExternalID == *in.ExternalID {
				return prev, false, nil
			}
		}
	}
	s.inputs[in.ActorID] = append(s.inputs[in.ActorID], in)
	return in, true, nil
}

func (s *memEngineStore) DrainPendingInputs(_ context.Context, actorID string, deliveredAt int64) ([]ActorInputRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var drained []ActorInputRecord
	list := s.inputs[actorID]
	for i := range list {
		if list[i].Status == "pending" || (list[i].Status == "quiet" && list[i].Type == "notice") {
			list[i].Status = "delivered"
			t := deliveredAt
			list[i].DeliveredAt = &t
			drained = append(drained, list[i])
		}
	}
	s.inputs[actorID] = list
	return drained, nil
}

func (s *memEngineStore) CountPendingInputs(_ context.Context, actorID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, in := range s.inputs[actorID] {
		if in.Status == "pending" {
			n++
		}
	}
	return n, nil
}

func (s *memEngineStore) AppendMessage(_ context.Context, actorID, role string, data []byte, createdAt int64) (protocol.ConversationEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seq := int64(len(s.messages[actorID]) + 1)
	entry := protocol.ConversationEntry{
		Seq:       seq,
		Role:      role,
		Data:      append(json.RawMessage(nil), data...),
		CreatedAt: createdAt,
	}
	s.messages[actorID] = append(s.messages[actorID], entry)
	return entry, nil
}

func (s *memEngineStore) ListMessages(_ context.Context, actorID string, afterSeq, beforeSeq int64, asc bool, limit int) ([]protocol.ConversationEntry, *string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []protocol.ConversationEntry
	for _, m := range s.messages[actorID] {
		if afterSeq > 0 && m.Seq <= afterSeq {
			continue
		}
		if beforeSeq > 0 && m.Seq >= beforeSeq {
			continue
		}
		out = append(out, m)
	}
	if !asc {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	var next *string
	if limit > 0 && len(out) > limit {
		out = out[:limit]
		c := "more"
		next = &c
	}
	return out, next, nil
}

func (s *memEngineStore) SavePendingToolCalls(_ context.Context, actorID string, calls []PendingToolCallRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]PendingToolCallRecord, len(calls))
	copy(cp, calls)
	s.pendingTools[actorID] = cp
	return nil
}

func (s *memEngineStore) ListPendingToolCalls(_ context.Context, actorID string) ([]PendingToolCallRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]PendingToolCallRecord, len(s.pendingTools[actorID]))
	copy(cp, s.pendingTools[actorID])
	return cp, nil
}

func (s *memEngineStore) DeletePendingToolCall(_ context.Context, actorID, callID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.pendingTools[actorID]
	out := list[:0]
	for _, c := range list {
		if c.CallID != callID {
			out = append(out, c)
		}
	}
	s.pendingTools[actorID] = out
	return nil
}

func (s *memEngineStore) ClearPendingToolCalls(_ context.Context, actorID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pendingTools, actorID)
	return nil
}

func (s *memEngineStore) CommitAssistantStep(ctx context.Context, actorID string, msgData []byte, createdAt int64, reasoning *ReasoningRecord, owed []PendingToolCallRecord, resetTurn *ActorTurnRecord) (protocol.ConversationEntry, error) {
	entry, err := s.AppendMessage(ctx, actorID, "assistant", msgData, createdAt)
	if err != nil {
		return protocol.ConversationEntry{}, err
	}
	if reasoning != nil {
		if err := s.PutActorReasoning(ctx, *reasoning); err != nil {
			return protocol.ConversationEntry{}, err
		}
	}
	if len(owed) > 0 {
		if err := s.SavePendingToolCalls(ctx, actorID, owed); err != nil {
			return protocol.ConversationEntry{}, err
		}
	}
	if resetTurn != nil {
		if err := s.PutActorTurn(ctx, *resetTurn); err != nil {
			return protocol.ConversationEntry{}, err
		}
	}
	return entry, nil
}

func (s *memEngineStore) CommitToolResults(ctx context.Context, actorID string, payloads [][]byte, createdAt int64) ([]protocol.ConversationEntry, error) {
	entries := make([]protocol.ConversationEntry, 0, len(payloads))
	for _, p := range payloads {
		e, err := s.AppendMessage(ctx, actorID, "tool", p, createdAt)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	_ = s.ClearPendingToolCalls(ctx, actorID)
	return entries, nil
}

func (s *memEngineStore) SetPendingToolCallResult(_ context.Context, actorID, callID string, result []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.pendingTools[actorID]
	for i := range list {
		if list[i].CallID == callID {
			list[i].ResultJSON = append([]byte(nil), result...)
			return nil
		}
	}
	return kit.ErrNotFound
}

func (s *memEngineStore) GetActorTurn(_ context.Context, actorID string) (ActorTurnRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.turns[actorID]
	if !ok {
		return ActorTurnRecord{}, kit.ErrNotFound
	}
	return rec, nil
}

func (s *memEngineStore) PutActorTurn(_ context.Context, turn ActorTurnRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns[turn.ActorID] = turn
	return nil
}

func (s *memEngineStore) ListUnfinishedActorIDs(_ context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]bool)
	var out []string
	for id, rec := range s.actors {
		if rec.Status == protocol.ActorWorking || len(s.pendingTools[id]) > 0 {
			seen[id] = true
			out = append(out, id)
			continue
		}
		for _, in := range s.inputs[id] {
			if in.Status == "pending" {
				seen[id] = true
				out = append(out, id)
				break
			}
		}
	}
	_ = seen
	return out, nil
}

func (s *memEngineStore) ListStoppingActorIDs(_ context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id := range s.stopping {
		out = append(out, id)
	}
	return out, nil
}

func (s *memEngineStore) ListRunningDetachedTasks(_ context.Context) ([]TaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []TaskRecord
	for _, m := range s.tasks {
		for _, tk := range m {
			if tk.Status == protocol.TaskRunning {
				out = append(out, tk)
			}
		}
	}
	return out, nil
}

func (s *memEngineStore) ListTasks(_ context.Context, actorID string, runningOnly bool) ([]TaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []TaskRecord
	for _, tk := range s.tasks[actorID] {
		if runningOnly && tk.Status != protocol.TaskRunning {
			continue
		}
		out = append(out, tk)
	}
	return out, nil
}

func (s *memEngineStore) LatestCompaction(_ context.Context, actorID string) (*CompactionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.compactions[actorID]
	if len(list) == 0 {
		return nil, kit.ErrNotFound
	}
	cp := list[len(list)-1]
	return &cp, nil
}

func (s *memEngineStore) ListCompactions(_ context.Context, actorID string) ([]CompactionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]CompactionRecord, len(s.compactions[actorID]))
	copy(cp, s.compactions[actorID])
	return cp, nil
}

func (s *memEngineStore) FindCodeScriptByCall(_ context.Context, _, _ string) (*CodeScriptRecord, error) {
	return nil, kit.ErrNotFound
}

func (s *memEngineStore) ClearActorStopping(_ context.Context, actorID string) error {
	s.mu.Lock()
	delete(s.stopping, actorID)
	s.mu.Unlock()
	return nil
}

func (s *memEngineStore) GetActorReasoning(_ context.Context, actorID string) (*ReasoningRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.reasoning[actorID]
	if !ok {
		return nil, kit.ErrNotFound
	}
	cp := rec
	return &cp, nil
}

func (s *memEngineStore) PutActorReasoning(_ context.Context, rec ReasoningRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reasoning[rec.ActorID] = rec
	return nil
}

func (s *memEngineStore) ListActorStoreKV(_ context.Context, actorID, keyFilter string) ([]protocol.StoreEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []protocol.StoreEntry
	for k, e := range s.kv[actorID] {
		if keyFilter == "" || k == keyFilter {
			out = append(out, e)
		}
	}
	return out, nil
}

func (s *memEngineStore) SetActorStoreKV(_ context.Context, actorID, key string, value []byte, updatedAt int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kv[actorID] == nil {
		s.kv[actorID] = make(map[string]protocol.StoreEntry)
	}
	s.kv[actorID][key] = protocol.StoreEntry{Key: key, Value: append(json.RawMessage(nil), value...), UpdatedAt: updatedAt}
	return nil
}

func (s *memEngineStore) ActorStoreTotalBytes(_ context.Context, actorID string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	for k, e := range s.kv[actorID] {
		total += int64(len(k) + len(e.Value))
	}
	return total, nil
}

func (s *memEngineStore) CreateTask(_ context.Context, task TaskRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks[task.ActorID] == nil {
		s.tasks[task.ActorID] = make(map[string]TaskRecord)
	}
	s.tasks[task.ActorID][task.ID] = task
	return nil
}

func (s *memEngineStore) GetTask(_ context.Context, actorID, taskID string) (*TaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tk, ok := s.tasks[actorID][taskID]
	if !ok {
		return nil, kit.ErrNotFound
	}
	cp := tk
	return &cp, nil
}

func (s *memEngineStore) UpdateTask(_ context.Context, task TaskRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks[task.ActorID] == nil {
		s.tasks[task.ActorID] = make(map[string]TaskRecord)
	}
	s.tasks[task.ActorID][task.ID] = task
	return nil
}

func (s *memEngineStore) MarkActorStopping(_ context.Context, actorID string, at int64) error {
	s.mu.Lock()
	s.stopping[actorID] = at
	s.mu.Unlock()
	return nil
}

func (s *memEngineStore) MarkPendingInputsQuiet(_ context.Context, actorID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	list := s.inputs[actorID]
	for i := range list {
		if list[i].Status == "pending" {
			list[i].Status = "quiet"
			n++
		}
	}
	s.inputs[actorID] = list
	return n, nil
}

// --- Inline stub executor & model provider ---

type stubExecutor struct {
	def    protocol.AgentDefinition
	mu     sync.Mutex
	calls  []string
	onTool func(ctx context.Context, name string, args json.RawMessage, host executors.BundleHost) protocol.CallOutcome
}

func (e *stubExecutor) Close() error { return nil }

func (e *stubExecutor) Ping(_ context.Context) (executors.ExecutorTelemetry, error) {
	return executors.ExecutorTelemetry{}, nil
}

func (e *stubExecutor) Inspect(_ context.Context, _, _ string) (protocol.AgentDefinition, error) {
	return e.def, nil
}

func (e *stubExecutor) Call(ctx context.Context, params executors.BundleCallParams) (protocol.CallOutcome, error) {
	switch params.Op.Op {
	case protocol.BundleOpConfigValidate:
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{}`)}, nil
	case protocol.BundleOpInstructionsMake:
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"You are a test actor."`)}, nil
	case protocol.BundleOpInputHandle:
		b, _ := json.Marshal("handled:" + params.Op.Type)
		return protocol.CallOutcome{OK: true, Value: b}, nil
	case protocol.BundleOpToolExecute:
		e.mu.Lock()
		e.calls = append(e.calls, params.Op.Name)
		e.mu.Unlock()
		if e.onTool != nil {
			guarded := executors.NewGuardedHost(params.Host, params.AllowedSecrets, false)
			return e.onTool(ctx, params.Op.Name, params.Op.Args, guarded), nil
		}
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"tool-ok"`)}, nil
	default:
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}, nil
	}
}

type stubProvider struct {
	mu       sync.Mutex
	replies  []providers.GenerateResult
	requests []providers.GenerateRequest
}

func (p *stubProvider) Describe() protocol.Provider {
	return protocol.Provider{
		ID:     "stub",
		Name:   "Stub",
		Format: "stub-v1",
		Auth:   protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey},
		Models: []protocol.ProviderModel{{
			ID:            "stub-default",
			Name:          "Stub Default",
			ContextWindow: 128000,
			Input:         []protocol.InputKind{protocol.InputText},
			Levels: protocol.LevelMap{
				protocol.ReasoningLow:    "low",
				protocol.ReasoningMedium: "medium",
				protocol.ReasoningHigh:   "high",
				protocol.ReasoningXHigh:  "xhigh",
				protocol.ReasoningMax:    "max",
			},
		}},
	}
}

func (p *stubProvider) VerifyAPIKey(_ context.Context, _ protocol.Secret, _ string) error {
	return nil
}

func (p *stubProvider) StartSignIn(_ context.Context) (providers.PendingSignInData, error) {
	return providers.PendingSignInData{}, kit.ErrUnsupportedFeature
}

func (p *stubProvider) CompleteSignIn(_ context.Context, _ string, _ protocol.CompleteSignInRequest) (providers.SignInCredential, error) {
	return providers.SignInCredential{}, kit.ErrUnsupportedFeature
}

func (p *stubProvider) AbandonSignIn(_ context.Context, _ string) error { return nil }
func (p *stubProvider) EndAccount(_ context.Context, _ []byte) error    { return nil }

func (p *stubProvider) Generate(_ context.Context, req providers.GenerateRequest) (providers.GenerateResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if len(p.replies) == 0 {
		return providers.GenerateResult{
			Message: protocol.AssistantMessage{
				Role:     "assistant",
				Provider: "stub",
				Format:   "stub-v1",
				Model:    "stub-default",
				Content:  []map[string]any{{"type": "text", "text": "default-reply"}},
			},
			Usage: protocol.Usage{Input: 10, Output: 5, TotalInput: 10},
		}, nil
	}
	res := p.replies[0]
	p.replies = p.replies[1:]
	return res, nil
}

func (p *stubProvider) Read(msg protocol.AssistantMessage) protocol.AssistantView {
	var view protocol.AssistantView
	for _, blk := range msg.Content {
		switch blk["type"] {
		case "text":
			if s, ok := blk["text"].(string); ok {
				view.Text += s
			}
		case "tool_call":
			rawArgs, _ := json.Marshal(blk["arguments"])
			id, _ := blk["id"].(string)
			name, _ := blk["name"].(string)
			view.ToolCalls = append(view.ToolCalls, protocol.ToolCall{
				ID:        id,
				Name:      name,
				Arguments: rawArgs,
			})
		}
	}
	return view
}

func (p *stubProvider) Encode(view protocol.AssistantView, model string) protocol.AssistantMessage {
	content := make([]map[string]any, 0, 1+len(view.ToolCalls))
	if view.Text != "" {
		content = append(content, map[string]any{"type": "text", "text": view.Text})
	}
	for _, tc := range view.ToolCalls {
		var args any
		_ = json.Unmarshal(tc.Arguments, &args)
		content = append(content, map[string]any{"type": "tool_call", "id": tc.ID, "name": tc.Name, "arguments": args})
	}
	return protocol.AssistantMessage{Role: "assistant", Provider: "stub", Format: "stub-v1", Model: model, Content: content}
}

func (p *stubProvider) WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage {
	return msg
}

func setupEngineFixture(t *testing.T, onTool func(ctx context.Context, name string, args json.RawMessage, host executors.BundleHost) protocol.CallOutcome) (*memEngineStore, *memBus, *stubExecutor, *stubProvider, *ActorService, *Harness) {
	t.Helper()
	store := newMemEngineStore()
	blobs := newMemBlobs()
	bus := newMemBus()
	sealer, err := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatalf("new sealer: %v", err)
	}
	now := func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) }

	// Seed agent + deployment + sealed agent secret + provider account
	code := []byte("export default {}")
	digest, err := blobs.Put(context.Background(), code)
	if err != nil {
		t.Fatalf("put bundle blob: %v", err)
	}
	def := protocol.AgentDefinition{
		Providers: []protocol.AgentProviderDef{{ID: "stub"}},
		Secrets:   []string{"API_TOKEN", "SHARED_KEY"},
		Instructions: protocol.AgentInstructionsDef{
			Kind: "static",
			Text: "You are a worker.",
		},
		Inputs: []protocol.AgentInputDef{
			{Type: "chat", Schema: map[string]any{"type": "object"}},
		},
		Tools: []protocol.AgentToolDef{
			{
				Name:        "lookup",
				Description: "Look up a secret value",
				Schema:      map[string]any{"type": "object"},
				RetrySafe:   true,
			},
			{
				Name:        "charge",
				Description: "Non-retry-safe side effect",
				Schema:      map[string]any{"type": "object"},
				RetrySafe:   false,
			},
		},
	}
	store.agents["ag_1"] = agents.AgentRecord{
		ID:             "ag_1",
		Name:           "worker",
		ActiveVersion:  1,
		ActiveDeployID: "dep_1",
		LatestVersion:  1,
		LatestDeployID: "dep_1",
		CreatedAt:      now().UnixMilli(),
	}
	store.deployments["dep_1"] = agents.DeploymentRecord{
		ID:         "dep_1",
		AgentID:    "ag_1",
		Version:    1,
		Hash:       digest,
		BlobDigest: digest,
		Definition: def,
		CreatedAt:  now().UnixMilli(),
	}
	sealedShared, err := sealer.Seal([]byte("from-agent"))
	if err != nil {
		t.Fatalf("seal agent secret: %v", err)
	}
	store.agentSecrets["ag_1"] = map[string]kit.SealedSecretRecord{
		"API_TOKEN":  {Name: "API_TOKEN", SealedValue: sealedShared, UpdatedAt: now().UnixMilli()},
		"SHARED_KEY": {Name: "SHARED_KEY", SealedValue: sealedShared, UpdatedAt: now().UnixMilli()},
	}
	credJSON, _ := json.Marshal(providers.SealedAPIKeyPayload{APIKey: "stub-key"})
	sealedCred, err := sealer.Seal(credJSON)
	if err != nil {
		t.Fatalf("seal account cred: %v", err)
	}
	store.accounts["acc_1"] = providers.AccountRecord{
		ID:               "acc_1",
		Name:             "default-stub",
		Provider:         "stub",
		Credential:       protocol.CredentialAPIKey,
		SealedCredential: sealedCred,
		Default:          true,
		CreatedAt:        now().UnixMilli(),
	}

	exec := &stubExecutor{def: def, onTool: onTool}
	prov := &stubProvider{}
	reg := providers.NewRegistry(prov)

	actors := NewActorService(store, blobs, bus, sealer, exec, reg, now)
	harness := NewHarness(store, blobs, bus, sealer, exec, reg, actors, nil, nil, nil, nil, now, HarnessOptions{
		MaxRetries:     1,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     5 * time.Millisecond,
	})
	t.Cleanup(func() { _ = harness.Close(context.Background()) })
	return store, bus, exec, prov, actors, harness
}

func TestCronValidationAndNextRun(t *testing.T) {
	if err := ValidateCronExpression("*/15 9-17 * * 1-5", "UTC"); err != nil {
		t.Fatalf("expected valid cron, got %v", err)
	}
	if err := ValidateCronExpression("0 0 * *", "UTC"); err == nil {
		t.Fatal("expected error for 4-field cron")
	}
	if err := ValidateCronExpression("0 0 * * *", "Mars/Olympus"); err == nil {
		t.Fatal("expected error for invalid timezone")
	}

	base := time.Date(2026, 12, 10, 12, 10, 30, 0, time.UTC)
	next, err := NextCronRun("*/15 * * * *", "UTC", base)
	if err != nil {
		t.Fatalf("NextCronRun: %v", err)
	}
	want := time.Date(2026, 12, 10, 12, 15, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("NextCronRun = %v, want %v", next, want)
	}
}

func TestActorServiceLifecycleAndSecrets(t *testing.T) {
	_, bus, _, _, actors, _ := setupEngineFixture(t, nil)
	ctx := context.Background()
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	created, err := actors.CreateActor(ctx, owner, "worker", protocol.CreateActorRequest{
		Model:   protocol.ActorModel{Provider: "stub", ID: "stub-default", Reasoning: protocol.ReasoningLow},
		Secrets: map[string]string{"API_TOKEN": "from-actor"},
	})
	if err != nil {
		t.Fatalf("CreateActor: %v", err)
	}
	if !created.Created || created.Actor.Status != protocol.ActorIdle {
		t.Fatalf("unexpected actor create result: %+v", created)
	}
	actorID := created.Actor.ID

	// Verify actor secret overrides agent secret, while unset secret falls back to agent secret.
	val, ok, err := actors.ResolveSecret(ctx, actorID, "API_TOKEN")
	if err != nil || !ok || val != "from-actor" {
		t.Fatalf("ResolveSecret(API_TOKEN) = (%q, %v, %v), want (from-actor, true, nil)", val, ok, err)
	}
	val, ok, err = actors.ResolveSecret(ctx, actorID, "SHARED_KEY")
	if err != nil || !ok || val != "from-agent" {
		t.Fatalf("ResolveSecret(SHARED_KEY) = (%q, %v, %v), want (from-agent, true, nil)", val, ok, err)
	}

	// Verify live EventBus notification and optimistic concurrency epoch check.
	ch, unsub, err := bus.Subscribe(ctx, "actor:"+actorID)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer unsub()

	updated, err := actors.TransitionStatus(ctx, actorID, 1, protocol.ActorWorking, nil)
	if err != nil {
		t.Fatalf("TransitionStatus: %v", err)
	}
	if updated.Epoch != 2 {
		t.Fatalf("expected epoch 2, got %d", updated.Epoch)
	}
	if _, err := actors.TransitionStatus(ctx, actorID, 1, protocol.ActorIdle, nil); !errors.Is(err, kit.ErrConflict) {
		t.Fatalf("expected kit.ErrConflict on stale epoch, got %v", err)
	}

	select {
	case raw := <-ch:
		var ev protocol.ActorEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("unmarshal event: %v", err)
		}
		if ev.Type != "status" || ev.Status != protocol.ActorWorking {
			t.Fatalf("unexpected status event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for status event on bus")
	}
}

func TestHarnessTurnExecutionAndToolCall(t *testing.T) {
	store, _, exec, prov, actors, harness := setupEngineFixture(t, func(ctx context.Context, name string, _ json.RawMessage, host executors.BundleHost) protocol.CallOutcome {
		if name == "lookup" {
			tok, ok, err := host.Secret(ctx, "API_TOKEN")
			if err != nil || !ok {
				return protocol.CallOutcome{OK: false, Error: &protocol.CallError{Message: "missing secret"}}
			}
			// Also verify undeclared secret is blocked by GuardedHost.
			if _, _, err := host.Secret(ctx, "UNDECLARED_KEY"); err == nil {
				return protocol.CallOutcome{OK: false, Error: &protocol.CallError{Message: "expected UNDECLARED_KEY to be denied"}}
			}
			b, _ := json.Marshal("found:" + tok)
			return protocol.CallOutcome{OK: true, Value: b}
		}
		return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}
	})

	prov.replies = []providers.GenerateResult{
		{
			Message: protocol.AssistantMessage{
				Role:     "assistant",
				Provider: "stub",
				Format:   "stub-v1",
				Model:    "stub-default",
				Content: []map[string]any{
					{"type": "tool_call", "id": "call_1", "name": "lookup", "arguments": map[string]any{}},
				},
			},
			Usage: protocol.Usage{Input: 25, Output: 10, TotalInput: 25},
		},
		{
			Message: protocol.AssistantMessage{
				Role:     "assistant",
				Provider: "stub",
				Format:   "stub-v1",
				Model:    "stub-default",
				Content:  []map[string]any{{"type": "text", "text": "all done"}},
			},
			Usage: protocol.Usage{Input: 40, Output: 12, TotalInput: 40},
		},
	}

	ctx := context.Background()
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}
	created, err := actors.CreateActor(ctx, owner, "worker", protocol.CreateActorRequest{
		Model:   protocol.ActorModel{Provider: "stub", ID: "stub-default", Reasoning: protocol.ReasoningLow},
		Secrets: map[string]string{"API_TOKEN": "top-secret"},
	})
	if err != nil {
		t.Fatalf("CreateActor: %v", err)
	}
	actorID := created.Actor.ID

	if _, err := actors.SendInput(ctx, owner, actorID, protocol.SendInputRequest{
		Type:    "chat",
		Payload: json.RawMessage(`{"text":"hello"}`),
	}); err != nil {
		t.Fatalf("SendInput: %v", err)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := harness.WaitIdle(waitCtx, actorID); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	got, err := actors.GetActor(ctx, owner, actorID)
	if err != nil {
		t.Fatalf("GetActor: %v", err)
	}
	if got.Status != protocol.ActorIdle || got.LastTurn == nil || got.LastTurn.End != "ok" {
		t.Fatalf("unexpected final actor state: status=%s lastTurn=%+v", got.Status, got.LastTurn)
	}
	if len(exec.calls) != 1 || exec.calls[0] != "lookup" {
		t.Fatalf("expected 1 lookup tool call, got %v", exec.calls)
	}

	msgs, _, err := store.ListMessages(ctx, actorID, 0, 0, true, 20)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 conversation entries (user, assistant, tool_result, assistant), got %d", len(msgs))
	}
	if msgs[0].Role != "input" || msgs[1].Role != "assistant" || msgs[2].Role != "tool" || msgs[3].Role != "assistant" {
		t.Fatalf("unexpected role sequence: %s, %s, %s, %s", msgs[0].Role, msgs[1].Role, msgs[2].Role, msgs[3].Role)
	}
	if !bytes.Contains(msgs[2].Data, []byte("found:top-secret")) {
		t.Fatalf("expected tool_result to contain resolved secret output, got %s", string(msgs[2].Data))
	}
}

func TestHarnessCrashRecoveryRetrySafeVsUnsafe(t *testing.T) {
	store, _, exec, prov, actors, harness := setupEngineFixture(t, nil)
	ctx := context.Background()
	owner := protocol.Principal{Kind: protocol.PrincipalOwner}

	created, err := actors.CreateActor(ctx, owner, "worker", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "stub", ID: "stub-default", Reasoning: protocol.ReasoningLow},
	})
	if err != nil {
		t.Fatalf("CreateActor: %v", err)
	}
	actorID := created.Actor.ID

	// Simulate crash mid-turn with one retry-safe call ("lookup") and one non-retry-safe call ("charge").
	_, _ = actors.AppendMessage(ctx, actorID, "user", []byte(`{"text":"run both"}`))
	_, _ = actors.AppendMessage(ctx, actorID, "assistant", []byte(`{"role":"assistant","provider":"stub","format":"stub-v1","model":"stub-default","content":[{"type":"tool_call","id":"c_safe","name":"lookup","arguments":{}},{"type":"tool_call","id":"c_unsafe","name":"charge","arguments":{}}]}`))
	if err := store.SavePendingToolCalls(ctx, actorID, []PendingToolCallRecord{
		{ActorID: actorID, CallID: "c_safe", ToolName: "lookup", ArgsJSON: []byte(`{}`), RetrySafe: true, Ordinal: 0},
		{ActorID: actorID, CallID: "c_unsafe", ToolName: "charge", ArgsJSON: []byte(`{}`), RetrySafe: false, Ordinal: 1},
	}); err != nil {
		t.Fatalf("SavePendingToolCalls: %v", err)
	}
	if _, err := actors.TransitionStatus(ctx, actorID, 1, protocol.ActorWorking, nil); err != nil {
		t.Fatalf("TransitionStatus working: %v", err)
	}

	prov.replies = []providers.GenerateResult{
		{
			Message: protocol.AssistantMessage{
				Role:     "assistant",
				Provider: "stub",
				Format:   "stub-v1",
				Model:    "stub-default",
				Content:  []map[string]any{{"type": "text", "text": "recovered cleanly"}},
			},
			Usage: protocol.Usage{Input: 20, Output: 8, TotalInput: 20},
		},
	}

	recovered, err := harness.RecoverAll(ctx)
	if err != nil {
		t.Fatalf("RecoverAll: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected 1 recovered actor, got %d", recovered)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := harness.WaitIdle(waitCtx, actorID); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	// Only the retry-safe call should have been re-executed; charge must NOT be re-run.
	if len(exec.calls) != 1 || exec.calls[0] != "lookup" {
		t.Fatalf("expected only retry-safe tool 'lookup' to execute during recovery, got %v", exec.calls)
	}
	pending, err := store.ListPendingToolCalls(ctx, actorID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected pending tool calls cleared after recovery, got %v (err=%v)", pending, err)
	}
	got, err := actors.GetActor(ctx, owner, actorID)
	if err != nil {
		t.Fatalf("GetActor: %v", err)
	}
	if got.Status != protocol.ActorIdle || got.LastTurn == nil || got.LastTurn.End != "ok" {
		t.Fatalf("unexpected recovered actor state: status=%s lastTurn=%+v", got.Status, got.LastTurn)
	}
}
