package kit

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestAESGCMSealerRoundTripAndTamperDetection(t *testing.T) {
	if _, err := NewAESGCMSealer([]byte("short")); err == nil {
		t.Fatal("expected error for non-32-byte key")
	}

	key := bytes.Repeat([]byte{0x42}, 32)
	s, err := NewAESGCMSealer(key)
	if err != nil {
		t.Fatalf("NewAESGCMSealer: %v", err)
	}

	plain := []byte("top-secret-api-key")
	ct1, err := s.Seal(plain)
	if err != nil {
		t.Fatalf("Seal #1: %v", err)
	}
	ct2, err := s.Seal(plain)
	if err != nil {
		t.Fatalf("Seal #2: %v", err)
	}
	if bytes.Equal(ct1, ct2) {
		t.Fatal("expected distinct nonces across identical plaintexts")
	}

	got, err := s.Open(ct1)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("Open = %q, want %q", got, plain)
	}

	// Tampering with ciphertext or version header must fail authentication.
	tampered := append([]byte(nil), ct1...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := s.Open(tampered); err == nil {
		t.Fatal("expected error opening tampered ciphertext")
	}
	badVer := append([]byte(nil), ct1...)
	badVer[0] = 99
	if _, err := s.Open(badVer); err == nil {
		t.Fatal("expected error opening unsupported seal version")
	}
	if _, err := s.Open([]byte{1, 2, 3}); err == nil {
		t.Fatal("expected error opening short ciphertext")
	}
}

func TestMultiKeySealerRotationAndNoKeySealer(t *testing.T) {
	oldKey := bytes.Repeat([]byte{0x11}, 32)
	newKey := bytes.Repeat([]byte{0x22}, 32)

	oldSealer, err := NewAESGCMSealer(oldKey)
	if err != nil {
		t.Fatalf("old sealer: %v", err)
	}
	legacyCiphertext, err := oldSealer.Seal([]byte("legacy-secret"))
	if err != nil {
		t.Fatalf("legacy seal: %v", err)
	}

	multi, err := NewMultiKeySealer(newKey, oldKey)
	if err != nil {
		t.Fatalf("NewMultiKeySealer: %v", err)
	}

	// Opens ciphertexts sealed under old keys.
	pt, err := multi.Open(legacyCiphertext)
	if err != nil || string(pt) != "legacy-secret" {
		t.Fatalf("Open(legacy) = %q, %v; want legacy-secret", pt, err)
	}

	// Seals new ciphertexts strictly under the current key.
	freshCT, err := multi.Seal([]byte("fresh-secret"))
	if err != nil {
		t.Fatalf("fresh seal: %v", err)
	}
	if _, err := oldSealer.Open(freshCT); err == nil {
		t.Fatal("old key must not decrypt fresh ciphertext")
	}
	if pt, err := multi.Open(freshCT); err != nil || string(pt) != "fresh-secret" {
		t.Fatalf("Open(fresh) = %q, %v; want fresh-secret", pt, err)
	}
	// Structural errors (truncated / unsupported version) surface directly rather than generic auth failure.
	if _, err := multi.Open([]byte{99, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}); err == nil || errors.Is(err, errAuthFailed) {
		t.Fatalf("expected unsupported seal version error, got %v", err)
	}

	// NoKeySealer refuses both Seal and Open with ErrNoSecretKey (which wraps ErrUnavailable).
	var none NoKeySealer
	if _, err := none.Seal([]byte("x")); !errors.Is(err, ErrNoSecretKey) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("NoKeySealer.Seal err = %v, want ErrNoSecretKey/ErrUnavailable", err)
	}
	if _, err := none.Open(freshCT); !errors.Is(err, ErrNoSecretKey) || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("NoKeySealer.Open err = %v, want ErrNoSecretKey/ErrUnavailable", err)
	}
}

func TestObservingTracksDurationAndIsolatesPanics(t *testing.T) {
	var obs Observing
	var started []TurnStarted
	var ended []TurnEnded

	obs.Set(Observer{
		TurnStarted: func(ev TurnStarted) {
			started = append(started, ev)
			panic("boom in TurnStarted")
		},
		TurnEnded: func(ev TurnEnded) {
			ended = append(ended, ev)
			panic("boom in TurnEnded")
		},
	})

	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	obs.Started("act_1", "agt_1", t0)
	obs.Ended("act_1", "agt_1", "done", "", t0.Add(250*time.Millisecond))
	// Ending an actor whose turn was not started by this process yields a negative duration.
	obs.Ended("act_unknown", "agt_1", "recovered", "", t0.Add(500*time.Millisecond))

	if len(started) != 1 || started[0].Actor != "act_1" || started[0].Agent != "agt_1" {
		t.Fatalf("unexpected started events: %+v", started)
	}
	if len(ended) != 2 {
		t.Fatalf("expected 2 ended events, got %d", len(ended))
	}
	if ended[0].Duration != 250*time.Millisecond {
		t.Fatalf("ended[0].Duration = %v, want 250ms", ended[0].Duration)
	}
	if ended[1].Duration >= 0 {
		t.Fatalf("ended[1].Duration = %v, want < 0", ended[1].Duration)
	}
}

func TestHelpersValidationAndAuthz(t *testing.T) {
	if !IsValidSlug("my-agent_1") {
		t.Fatal("expected valid slug")
	}
	for _, bad := range []string{"", "Upper", "-dash", "agt_123", "mch_abc", "act_xyz"} {
		if IsValidSlug(bad) {
			t.Errorf("IsValidSlug(%q) = true, want false", bad)
		}
	}

	if !IsValidSecretName("OPENAI_API_KEY") || IsValidSecretName("1INVALID") || IsValidSecretName("bad-name") {
		t.Fatal("IsValidSecretName mismatch")
	}
	if !IsValidMCPName("github-mcp_1") || IsValidMCPName("") || IsValidMCPName("bad name") {
		t.Fatal("IsValidMCPName mismatch")
	}

	if ClampLimit(0) != 50 || ClampLimit(-5) != 50 || ClampLimit(12) != 12 || ClampLimit(999) != 200 {
		t.Fatal("ClampLimit mismatch")
	}

	h1, err := RandomHex(16)
	if err != nil || len(h1) != 32 {
		t.Fatalf("RandomHex(16) = %q, %v", h1, err)
	}
	if _, err := RandomHex(-1); err == nil {
		t.Fatal("expected error for negative RandomHex count")
	}
	if !ConstantTimeEqual(HashToken("tok"), HashToken("tok")) || ConstantTimeEqual("a", "ab") {
		t.Fatal("ConstantTimeEqual / HashToken mismatch")
	}

	p := protocol.Principal{
		Kind: protocol.PrincipalKey,
		Scope: &protocol.KeyScope{
			Kind:  protocol.ScopeAgent,
			Agent: "writer",
		},
		Permissions: []protocol.Permission{protocol.PermAgentsDeploy, protocol.PermActorsWrite},
	}
	if !CanAgentByIDOrName(p, protocol.PermAgentsDeploy, "agt_1", "writer") {
		t.Fatal("expected agent permission match by name")
	}
	if !CanActorByAgent(p, protocol.PermActorsWrite, "agt_1", "writer", "act_9") {
		t.Fatal("expected actor permission match by agent name")
	}
}
