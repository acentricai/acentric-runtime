package chatgpt

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func signRS256JWT(t *testing.T, key *rsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	hRaw, _ := json.Marshal(header)
	cRaw, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hRaw) + "." + base64.RawURLEncoding.EncodeToString(cRaw)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("rsa.SignPKCS1v15: %v", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestVerifyIDTokenAndPendingCleanupOnFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	otherPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey(other): %v", err)
	}

	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/jwks.json" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{
				{
					"kty": "RSA",
					"kid": "k1",
					"n":   base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.PublicKey.E)).Bytes()),
				},
			},
		})
	}))
	defer jwksSrv.Close()

	p := New(Options{
		HTTPClient: jwksSrv.Client(),
		Issuer:     jwksSrv.URL,
		Now:        func() time.Time { return now },
	})

	validClaims := map[string]any{
		"iss":   jwksSrv.URL,
		"aud":   "cid_1",
		"sub":   "user_1",
		"nonce": "nonce_1",
		"exp":   float64(now.Add(10 * time.Minute).Unix()),
		"email": "u@example.com",
	}
	tok := signRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "k1"}, validClaims)
	got, err := p.verifyIDToken(ctx, tok, "cid_1", "nonce_1")
	if err != nil || got["sub"] != "user_1" {
		t.Fatalf("verifyIDToken(valid) = (%+v, %v)", got, err)
	}

	// Wrong signing key, expired token, wrong nonce, and wrong audience must all fail.
	badSig := signRS256JWT(t, otherPriv, map[string]any{"alg": "RS256", "kid": "k1"}, validClaims)
	if _, err := p.verifyIDToken(ctx, badSig, "cid_1", "nonce_1"); err == nil {
		t.Fatal("expected signature verification failure")
	}
	if _, err := p.verifyIDToken(ctx, tok, "wrong_cid", "nonce_1"); err == nil {
		t.Fatal("expected audience mismatch failure")
	}
	if _, err := p.verifyIDToken(ctx, tok, "cid_1", "wrong_nonce"); err == nil {
		t.Fatal("expected nonce mismatch failure")
	}
	expiredClaims := map[string]any{
		"iss": jwksSrv.URL, "aud": "cid_1", "sub": "user_1", "nonce": "nonce_1",
		"exp": float64(now.Add(-5 * time.Minute).Unix()),
	}
	expTok := signRS256JWT(t, priv, map[string]any{"alg": "RS256", "kid": "k1"}, expiredClaims)
	if _, err := p.verifyIDToken(ctx, expTok, "cid_1", "nonce_1"); err == nil {
		t.Fatal("expected expired token failure")
	}

	// Non-recoverable CompleteSignIn error (access_denied) must delete pending state instead of leaking it.
	started, err := p.StartSignIn(ctx)
	if err != nil {
		t.Fatalf("StartSignIn: %v", err)
	}
	_, err = p.CompleteSignIn(ctx, started.State, protocol.CompleteSignInRequest{
		URL: "http://127.0.0.1:1455/auth/callback?state=" + started.State + "&error=access_denied",
	})
	if err == nil {
		t.Fatal("expected error for access_denied")
	}
	p.mu.Lock()
	_, stillPresent := p.pending[started.State]
	p.mu.Unlock()
	if stillPresent {
		t.Fatal("non-recoverable CompleteSignIn leaked pending auth state")
	}
}
