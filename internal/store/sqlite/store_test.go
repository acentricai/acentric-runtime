package sqlite

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

func seedAgentAndActor(t *testing.T, s *Store) (agentID, actorID string) {
	t.Helper()
	ctx := context.Background()
	agentID, depID, actorID := "agt_1", "dep_1", "act_1"
	if err := s.CreateAgentWithDeployment(ctx, agents.AgentRecord{
		ID:             agentID,
		Name:           "worker",
		ActiveVersion:  1,
		ActiveDeployID: depID,
		LatestVersion:  1,
		LatestDeployID: depID,
		CreatedAt:      1000,
	}, agents.DeploymentRecord{
		ID:         depID,
		AgentID:    agentID,
		Version:    1,
		Hash:       "h1",
		BlobDigest: "d1",
		CreatedAt:  1000,
	}); err != nil {
		t.Fatalf("CreateAgentWithDeployment: %v", err)
	}
	if _, err := s.CreateActor(ctx, engine.ActorRecord{
		ID:                actorID,
		AgentID:           agentID,
		DeploymentID:      depID,
		DeploymentVersion: 1,
		Model:             protocol.ActorModel{Provider: "openai", ID: "gpt-5", Reasoning: protocol.ReasoningLow},
		Accounts:          map[string]string{"openai": "acc_1"},
		Status:            protocol.ActorIdle,
		Epoch:             1,
		CreatedAt:         1000,
	}, nil, nil, nil); err != nil {
		t.Fatalf("CreateActor: %v", err)
	}
	return agentID, actorID
}

func TestMigrationsForwardSchemaGuardAndSnapshot(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	if err := MakeOlder(dbPath); err != nil {
		t.Fatalf("MakeOlder: %v", err)
	}
	schema, exists, err := SchemaOf(dbPath)
	if err != nil || !exists || schema != Schema()-1 {
		t.Fatalf("SchemaOf older = (%d, %v, %v), want (%d, true, nil)", schema, exists, err, Schema()-1)
	}

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open upgrade: %v", err)
	}
	seedAgentAndActor(t, s)

	// Hot snapshot produces a valid standalone SQLite database with the same data.
	snapPath := filepath.Join(dir, "snap.db")
	if err := s.SnapshotTo(context.Background(), snapPath); err != nil {
		t.Fatalf("SnapshotTo: %v", err)
	}
	snap, err := Open(snapPath)
	if err != nil {
		t.Fatalf("Open snapshot: %v", err)
	}
	if _, err := snap.GetActor(context.Background(), "act_1"); err != nil {
		t.Fatalf("snapshot missing actor: %v", err)
	}
	_ = snap.Close()

	// Forward-schema guard refuses opening a DB migrated by a newer server version.
	if _, err := s.DB().Exec(`INSERT INTO schema_migrations (name) VALUES ('999_future.sql')`); err != nil {
		t.Fatalf("insert future migration: %v", err)
	}
	_ = s.Close()
	if _, err := Open(dbPath); err == nil {
		t.Fatal("expected Open to refuse a database from a newer schema version")
	}
}

func TestActorEpochConcurrencyInputsMessagesAndTaskCounters(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	_, actorID := seedAgentAndActor(t, s)

	// Optimistic concurrency: valid epoch advances, stale epoch -> ErrConflict, missing -> ErrNotFound.
	rec, err := s.GetActor(ctx, actorID)
	if err != nil {
		t.Fatalf("GetActor: %v", err)
	}
	rec.Status = protocol.ActorWorking
	updated, err := s.UpdateActor(ctx, *rec, 1)
	if err != nil || updated.Epoch != 2 {
		t.Fatalf("UpdateActor(epoch 1) = (%+v, %v), want epoch 2", updated, err)
	}
	if _, err := s.UpdateActor(ctx, *rec, 1); !errors.Is(err, kit.ErrConflict) {
		t.Fatalf("stale UpdateActor err = %v, want kit.ErrConflict", err)
	}
	missing := *rec
	missing.ID = "act_missing"
	if _, err := s.UpdateActor(ctx, missing, 1); !errors.Is(err, kit.ErrNotFound) {
		t.Fatalf("missing UpdateActor err = %v, want kit.ErrNotFound", err)
	}

	// Idempotent external_id inputs + batched DrainPendingInputs.
	ext := "ext-1"
	in1, created, err := s.CreateActorInput(ctx, engine.ActorInputRecord{
		ID: "inp_1", ActorID: actorID, Type: "chat", Payload: []byte(`{}`), ExternalID: &ext, Status: "pending", CreatedAt: 10,
	})
	if err != nil || !created {
		t.Fatalf("CreateActorInput #1 = (%+v, %v, %v)", in1, created, err)
	}
	dup, created, err := s.CreateActorInput(ctx, engine.ActorInputRecord{
		ID: "inp_dup", ActorID: actorID, Type: "chat", Payload: []byte(`{}`), ExternalID: &ext, Status: "pending", CreatedAt: 11,
	})
	if err != nil || created || dup.ID != "inp_1" {
		t.Fatalf("duplicate CreateActorInput = (%+v, %v, %v), want inp_1 created=false", dup, created, err)
	}
	if _, _, err := s.CreateActorInput(ctx, engine.ActorInputRecord{
		ID: "inp_2", ActorID: actorID, Type: "chat", Payload: []byte(`{}`), Status: "pending", CreatedAt: 12,
	}); err != nil {
		t.Fatalf("CreateActorInput #2: %v", err)
	}
	drained, err := s.DrainPendingInputs(ctx, actorID, 99)
	if err != nil || len(drained) != 2 || drained[0].ID != "inp_1" || drained[1].ID != "inp_2" {
		t.Fatalf("DrainPendingInputs = (%+v, %v)", drained, err)
	}
	if n, err := s.CountPendingInputs(ctx, actorID); err != nil || n != 0 {
		t.Fatalf("CountPendingInputs after drain = (%d, %v), want 0", n, err)
	}

	// AppendMessage assigns strictly increasing seq; ListMessages respects asc/desc.
	e1, err := s.AppendMessage(ctx, actorID, "input", []byte(`{"text":"a"}`), 1)
	if err != nil || e1.Seq != 1 {
		t.Fatalf("AppendMessage #1 = (%+v, %v)", e1, err)
	}
	e2, err := s.AppendMessage(ctx, actorID, "assistant", []byte(`{"text":"b"}`), 2)
	if err != nil || e2.Seq != 2 {
		t.Fatalf("AppendMessage #2 = (%+v, %v)", e2, err)
	}
	desc, _, err := s.ListMessages(ctx, actorID, 0, 0, false, 10)
	if err != nil || len(desc) != 2 || desc[0].Seq != 2 || desc[1].Seq != 1 {
		t.Fatalf("ListMessages desc = (%+v, %v)", desc, err)
	}

	// Atomic RETURNING task counters per prefix.
	id1, err := s.NextTaskID(ctx, actorID, "s")
	id2, err2 := s.NextTaskID(ctx, actorID, "s")
	id3, err3 := s.NextTaskID(ctx, actorID, "b")
	if err != nil || err2 != nil || err3 != nil || id1 != "s1" || id2 != "s2" || id3 != "b1" {
		t.Fatalf("NextTaskID = (%q, %q, %q) errs=(%v, %v, %v)", id1, id2, id3, err, err2, err3)
	}
}

func TestAccountsDefaultPromotionExactRefCountAndAtomicReseal(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	seedAgentAndActor(t, s)

	// CountAccountActors matches map values (acc_1), NOT provider keys ("openai").
	if n, err := s.CountAccountActors(ctx, "acc_1"); err != nil || n != 1 {
		t.Fatalf("CountAccountActors(acc_1) = (%d, %v), want 1", n, err)
	}
	if n, err := s.CountAccountActors(ctx, "openai"); err != nil || n != 0 {
		t.Fatalf("CountAccountActors(provider key 'openai') = (%d, %v), want 0", n, err)
	}

	oldSealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x11}, 32))
	newSealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x22}, 32))
	wrongSealer, _ := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x33}, 32))

	sealed1, _ := oldSealer.Seal([]byte("secret-1"))
	sealed2, _ := oldSealer.Seal([]byte("secret-2"))

	// First account becomes default automatically; deleting it promotes the remaining one.
	a1, err := s.CreateAccount(ctx, providers.AccountRecord{
		ID: "acc_1", Provider: "openai", Name: "first", Credential: protocol.CredentialAPIKey, SealedCredential: sealed1, CreatedAt: 100,
	})
	if err != nil || !a1.Default {
		t.Fatalf("CreateAccount #1 = (%+v, %v), want Default=true", a1, err)
	}
	a2, err := s.CreateAccount(ctx, providers.AccountRecord{
		ID: "acc_2", Provider: "openai", Name: "second", Credential: protocol.CredentialAPIKey, SealedCredential: sealed2, CreatedAt: 200,
	})
	if err != nil || a2.Default {
		t.Fatalf("CreateAccount #2 = (%+v, %v), want Default=false", a2, err)
	}
	if err := s.DeleteAccount(ctx, "acc_1"); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	got2, err := s.GetAccount(ctx, "acc_2")
	if err != nil || !got2.Default {
		t.Fatalf("expected acc_2 promoted to default after deleting acc_1, got %+v (err=%v)", got2, err)
	}

	// ResealAll rolls back atomically on wrong key, and rotates cleanly with right key.
	if _, err := s.ResealAll(ctx, wrongSealer, newSealer); err == nil {
		t.Fatal("expected ResealAll with wrong oldSealer to fail")
	}
	count, err := s.ResealAll(ctx, oldSealer, newSealer)
	if err != nil || count != 1 {
		t.Fatalf("ResealAll = (%d, %v), want (1, nil)", count, err)
	}
	rotated, err := s.GetAccount(ctx, "acc_2")
	if err != nil {
		t.Fatalf("GetAccount after reseal: %v", err)
	}
	plain, err := newSealer.Open(rotated.SealedCredential)
	if err != nil || string(plain) != "secret-2" {
		t.Fatalf("Open after reseal = (%q, %v), want secret-2", plain, err)
	}
}

func TestAddDeploymentAtomicVersioningAndDedupe(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	ctx := context.Background()
	agentID, _ := seedAgentAndActor(t, s)

	// Adding a deployment with the same hash as latest deduplicates atomically.
	ag, dep, created, err := s.AddDeployment(ctx, agents.DeploymentRecord{
		ID: "dep_dup", AgentID: agentID, Hash: "h1", BlobDigest: "d1", CreatedAt: 2000,
	}, true)
	if err != nil || created || dep.ID != "dep_1" || dep.Version != 1 || ag.LatestVersion != 1 {
		t.Fatalf("dedupe AddDeployment = (%+v, %+v, %v, %v)", ag, dep, created, err)
	}

	// Distinct hash allocates version 2 atomically without requiring caller-supplied Version.
	ag, dep, created, err = s.AddDeployment(ctx, agents.DeploymentRecord{
		ID: "dep_2", AgentID: agentID, Hash: "h2", BlobDigest: "d2", CreatedAt: 3000,
	}, false)
	if err != nil || !created || dep.Version != 2 || ag.LatestVersion != 2 || ag.ActiveVersion != 1 {
		t.Fatalf("v2 AddDeployment = (%+v, %+v, %v, %v)", ag, dep, created, err)
	}

	// Missing agent returns kit.ErrNotFound cleanly instead of a raw FK error.
	if _, _, _, err := s.AddDeployment(ctx, agents.DeploymentRecord{
		ID: "dep_orphan", AgentID: "agt_missing", Hash: "h3", BlobDigest: "d3", CreatedAt: 4000,
	}, true); !errors.Is(err, kit.ErrNotFound) {
		t.Fatalf("missing agent AddDeployment err = %v, want ErrNotFound", err)
	}
}
