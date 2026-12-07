package conformance_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestTieredModelCatalogAndPricingParity(t *testing.T) {
	harness.Spec(t, "PROV-013")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// 1. Verify Anthropic & OpenAI model catalogs mirror the old repo verbatim.
	var anthProv, oaiProv protocol.Provider
	rt.GetJSON(t, "/v1/providers/anthropic", &anthProv)
	rt.GetJSON(t, "/v1/providers/openai", &oaiProv)

	if anthProv.DefaultModel != "claude-opus-5-5" || len(anthProv.Models) != 4 {
		t.Fatalf("unexpected anthropic catalog: default=%s len=%d", anthProv.DefaultModel, len(anthProv.Models))
	}
	wantAnth := []string{"claude-fable-5-2", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
	for i, id := range wantAnth {
		if anthProv.Models[i].ID != id {
			t.Fatalf("anthropic model[%d]: want %s got %s", i, id, anthProv.Models[i].ID)
		}
	}

	if oaiProv.DefaultModel != "gpt-6.2-sol" || len(oaiProv.Models) != 4 {
		t.Fatalf("unexpected openai catalog: default=%s len=%d", oaiProv.DefaultModel, len(oaiProv.Models))
	}
	wantOAI := []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"}
	for i, id := range wantOAI {
		if oaiProv.Models[i].ID != id {
			t.Fatalf("openai model[%d]: want %s got %s", i, id, oaiProv.Models[i].ID)
		}
	}

	// 2. Verify Anthropic tiered long-context + 1h cache write + web search + multiplier pricing,
	//    and unknown newer model returning cost=nil.
	var anthMode string
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch anthMode {
		case "haiku-long":
			// totalInput = 150,000 (>100k tier: in=0.5, out=2.5, cw=0.625, cw1h=1.0, cr=0.05)
			// uncached=100,000 -> $0.05; cr=30,000 -> $0.0015; cw_short=10,000 -> $0.00625; cw1h=10,000 -> $0.01; out=20,000 -> $0.05
			// sum = 0.11775 + 2 web searches ($0.02) = $0.13775
			_, _ = w.Write([]byte(`{
				"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5",
				"content":[{"type":"text","text":"ok"}],
				"usage":{
					"input_tokens":100000,"cache_read_input_tokens":30000,"cache_creation_input_tokens":20000,
					"cache_creation":{"ephemeral_1h_input_tokens":10000},
					"output_tokens":20000,
					"server_tool_use":{"web_search_requests":2}
				}
			}`))
		case "unknown-model":
			_, _ = w.Write([]byte(`{
				"id":"msg_2","type":"message","role":"assistant","model":"claude-future-9",
				"content":[{"type":"text","text":"future"}],
				"usage":{"input_tokens":1000,"output_tokens":500}
			}`))
		}
	}))
	defer anthSrv.Close()

	anthMode = "haiku-long"
	res, pe := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "anthropic", APIKey: "sk-ant", BaseURL: anthSrv.URL, Model: "claude-haiku-5-5",
		Messages: []harness.TurnMessage{{Role: "user", Text: "long prompt"}},
	})
	if pe != nil {
		t.Fatalf("anthropic haiku-long failed: %+v", pe)
	}
	if res.Usage.Cost == nil || math.Abs(res.Usage.Cost.USD-0.13775) > 1e-9 {
		t.Fatalf("expected haiku long-context + 1h cache + websearch cost=$0.13775, got %+v", res.Usage.Cost)
	}

	anthMode = "unknown-model"
	res, pe = rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "anthropic", APIKey: "sk-ant", BaseURL: anthSrv.URL, Model: "claude-future-9",
		Messages: []harness.TurnMessage{{Role: "user", Text: "future"}},
	})
	if pe != nil || res.Usage.Cost != nil {
		t.Fatalf("expected unknown model to succeed with cost=nil, got err=%+v cost=%+v", pe, res.Usage.Cost)
	}

	// 3. Verify OpenAI long-context (>272k) + flex service tier (0.5x) + web search pricing.
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// gpt-6.2-sol >272k tier: in=4, cr=0.2, out=15; flex=0.5x
		// totalInput=300,000, cached=100,000 -> uncached=200,000 ($0.80), cached=100,000 ($0.02), out=10,000 ($0.15)
		// token sum = $0.97 * 0.5 = $0.485 + 1 web search ($0.01) = $0.495
		_, _ = w.Write([]byte(`{
			"model":"gpt-6.2-sol","service_tier":"flex",
			"output":[
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"flex ok"}]},
				{"type":"web_search_call","id":"ws_1"}
			],
			"usage":{
				"input_tokens":300000,"output_tokens":10000,
				"input_tokens_details":{"cached_tokens":100000}
			}
		}`))
	}))
	defer oaiSrv.Close()

	oaiRes, pe := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "openai", APIKey: "sk-oai", BaseURL: oaiSrv.URL, Model: "gpt-6.2-sol",
		Messages: []harness.TurnMessage{{Role: "user", Text: "flex"}},
	})
	if pe != nil {
		t.Fatalf("openai flex failed: %+v", pe)
	}
	if oaiRes.Usage.Cost == nil || math.Abs(oaiRes.Usage.Cost.USD-0.495) > 1e-9 {
		t.Fatalf("expected openai long-context flex + search cost=$0.495, got %+v", oaiRes.Usage.Cost)
	}
}

func TestFireworksProviderContract(t *testing.T) {
	harness.Spec(t, "PROV-014")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	var fwProv protocol.Provider
	resp := rt.GetJSON(t, "/v1/providers/fireworks", &fwProv)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected fireworks enabled by default, got %d", resp.StatusCode)
	}
	if fwProv.Billing != protocol.BillingMetered || fwProv.Auth.Type != protocol.ProviderAuthAPIKey || !fwProv.Auth.CustomBaseURL || !fwProv.Capabilities.Images || fwProv.Capabilities.Files || fwProv.Capabilities.WebSearch {
		t.Fatalf("unexpected fireworks metadata: %+v", fwProv)
	}
	if fwProv.DefaultModel != "accounts/fireworks/models/kimi-k3p1-pro" || len(fwProv.Models) != 4 {
		t.Fatalf("unexpected fireworks catalog: default=%s len=%d", fwProv.DefaultModel, len(fwProv.Models))
	}

	var mu sync.Mutex
	var lastEffort string
	var forceStatus int
	var forceBody string
	fwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fw-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		mu.Lock()
		st, fb := forceStatus, forceBody
		mu.Unlock()
		if st != 0 {
			w.WriteHeader(st)
			_, _ = w.Write([]byte(fb))
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if rm, ok := req["reasoning"].(map[string]any); ok {
			mu.Lock()
			lastEffort, _ = rm["effort"].(string)
			mu.Unlock()
		}
		model, _ := req["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"model": %q,
			"output": [{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fw-ok"}]}],
			"usage": {"input_tokens": 1000000, "output_tokens": 100000, "input_tokens_details": {"cached_tokens": 500000}}
		}`, model)
	}))
	defer fwSrv.Close()

	// Create fireworks account via HTTP (verifies /v1/models check).
	baseURL := fwSrv.URL
	var acc protocol.Account
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fireworks", Name: "fw-main", APIKey: "fw-secret", BaseURL: &baseURL,
	}, "", &acc)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 creating fireworks account, got %d", resp.StatusCode)
	}

	// Kimi K3.1 Pro: xhigh -> max; pricing: uncached 500k*$2=$1 + cached 500k*$0.2=$0.1 + out 100k*$10=$1 = $2.10
	fwRes, pe := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "fireworks", APIKey: "fw-secret", BaseURL: fwSrv.URL,
		Model: "accounts/fireworks/models/kimi-k3p1-pro", Reasoning: protocol.ReasoningXHigh,
		Messages: []harness.TurnMessage{{Role: "user", Text: "hi"}},
	})
	if pe != nil {
		t.Fatalf("fireworks kimi failed: %+v", pe)
	}
	mu.Lock()
	eff1 := lastEffort
	mu.Unlock()
	if eff1 != "max" {
		t.Fatalf("expected kimi xhigh -> effort=max, got %q", eff1)
	}
	if fwRes.Usage.Cost == nil || math.Abs(fwRes.Usage.Cost.USD-2.10) > 1e-9 {
		t.Fatalf("expected kimi cost=$2.10, got %+v", fwRes.Usage.Cost)
	}

	// DeepSeek V4.1 Flash: xhigh -> high
	_, pe = rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "fireworks", APIKey: "fw-secret", BaseURL: fwSrv.URL,
		Model: "accounts/fireworks/models/deepseek-v4p1-flash-1017", Reasoning: protocol.ReasoningXHigh,
		Messages: []harness.TurnMessage{{Role: "user", Text: "hi"}},
	})
	if pe != nil {
		t.Fatalf("fireworks deepseek failed: %+v", pe)
	}
	mu.Lock()
	eff2 := lastEffort
	mu.Unlock()
	if eff2 != "high" {
		t.Fatalf("expected deepseek xhigh -> effort=high, got %q", eff2)
	}

	// Fireworks-specific error classification: 402 (quota/rate_limit), 412 (auth), context overflow.
	checkErr := func(status int, body string, want protocol.FailureKind) {
		mu.Lock()
		forceStatus, forceBody = status, body
		mu.Unlock()
		_, err := rt.ProviderGenerate(t, harness.GenerateParams{
			Provider: "fireworks", APIKey: "fw-secret", BaseURL: fwSrv.URL,
			Messages: []harness.TurnMessage{{Role: "user", Text: "err"}},
		})
		if err == nil || err.Kind != want {
			t.Fatalf("status=%d body=%q: want %s got %+v", status, body, want, err)
		}
	}
	checkErr(http.StatusPaymentRequired, "insufficient quota", protocol.FailureRateLimit)
	checkErr(http.StatusPreconditionFailed, "account suspended", protocol.FailureAuth)
	checkErr(http.StatusBadRequest, "prompt is too long for model", protocol.FailureContextLength)
}

func TestSubscriptionFeatureFlagsAndSQLiteGate(t *testing.T) {
	harness.Spec(t, "PROV-015")

	// 1. Subscription providers are OFF by default (absent from GET /v1/providers).
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	resp := rt.GetJSON(t, "/v1/providers/chatgpt", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled chatgpt provider, got %d", resp.StatusCode)
	}
	resp = rt.GetJSON(t, "/v1/providers/claude", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled claude provider, got %d", resp.StatusCode)
	}

	// 2. Single-node SQLite gate: allowed on sqlite, refused on postgres/multi-server!
	if err := harness.ValidateSubscriptionConfig("sqlite", true, true); err != nil {
		t.Fatalf("expected sqlite + subscriptions valid, got: %v", err)
	}
	if err := harness.ValidateSubscriptionConfig("postgres", false, false); err != nil {
		t.Fatalf("expected postgres without subscriptions valid, got: %v", err)
	}
	for _, tc := range []struct {
		name            string
		chatgpt, claude bool
	}{
		{"chatgpt-only", true, false},
		{"claude-only", false, true},
		{"both", true, true},
	} {
		if err := harness.ValidateSubscriptionConfig("postgres", tc.chatgpt, tc.claude); err == nil {
			t.Fatalf("expected postgres + %s subscription providers to fail fast", tc.name)
		}
	}
}

func TestChatGPTPlanOAuthPKCEOIDCAndSSERenewal(t *testing.T) {
	harness.Spec(t, "PROV-016")
	harness.Spec(t, "PROV-017")
	harness.Spec(t, "PROV-019")

	// Generate real RSA-2048 keypair for real RS256 OIDC ID-token signing & JWKS verification!
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	const keyID = "test-kid-1"
	const issuedClientID = "client_registered_42"

	var (
		mu                sync.Mutex
		expectedChallenge string
		expectedNonce     string
		currentSub        = "sub_user_alice"
		currentAccessTok  = "tok_access_v1"
		currentRefreshTok = "tok_refresh_v1"
		refreshCount      atomic.Int32
		revokeCount       atomic.Int32
		failNextRefresh   bool
		seenSessionHeader string
		seenStreamField   bool
		seenStoreFalse    bool
		planErrorCode     string
		nowRef            func() time.Time
	)

	var srv *httptest.Server
	signIDToken := func(sub, email, aud, nonce string) string {
		hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": keyID})
		claims, _ := json.Marshal(map[string]any{
			"iss":   srv.URL,
			"sub":   sub,
			"email": email,
			"aud":   aud,
			"nonce": nonce,
			"exp":   nowRef().Add(10 * time.Minute).Unix(),
		})
		h64 := base64.RawURLEncoding.EncodeToString(hdr)
		c64 := base64.RawURLEncoding.EncodeToString(claims)
		digest := sha256.Sum256([]byte(h64 + "." + c64))
		sig, sErr := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, digest[:])
		if sErr != nil {
			t.Fatalf("sign jwt: %v", sErr)
		}
		return h64 + "." + c64 + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jwks.json":
			eBytes := big.NewInt(int64(privKey.PublicKey.E)).Bytes()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{{
					"kty": "RSA",
					"kid": keyID,
					"n":   base64.RawURLEncoding.EncodeToString(privKey.PublicKey.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(eBytes),
				}},
			})
		case "/api/accounts/oauth/token":
			_ = r.ParseForm()
			grant := r.Form.Get("grant_type")
			w.Header().Set("Content-Type", "application/json")
			switch grant {
			case "authorization_code":
				verifier := r.Form.Get("code_verifier")
				sum := sha256.Sum256([]byte(verifier))
				gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
				mu.Lock()
				wantCh, nonce, sub, at, rtTok := expectedChallenge, expectedNonce, currentSub, currentAccessTok, currentRefreshTok
				mu.Unlock()
				if gotChallenge != wantCh {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"PKCE mismatch"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  at,
					"refresh_token": rtTok,
					"expires_in":    120,
					"scope":         "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct",
					"id_token":      signIDToken(sub, "alice@chatgpt.test", r.Form.Get("client_id"), nonce),
				})
			case "refresh_token":
				refreshCount.Add(1)
				mu.Lock()
				shouldFail := failNextRefresh
				mu.Unlock()
				if shouldFail {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"refresh token revoked"}`))
					return
				}
				mu.Lock()
				currentAccessTok = fmt.Sprintf("tok_access_v%d", refreshCount.Load()+1)
				currentRefreshTok = fmt.Sprintf("tok_refresh_v%d", refreshCount.Load()+1)
				at, rtTok := currentAccessTok, currentRefreshTok
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  at,
					"refresh_token": rtTok,
					"expires_in":    120,
				})
			}
		case "/api/accounts/oauth/revoke":
			revokeCount.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/v1/responses":
			mu.Lock()
			wantTok := currentAccessTok
			errCode := planErrorCode
			mu.Unlock()
			if errCode != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":"plan error"}}`, errCode)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+wantTok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"stale token"}}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			seenSessionHeader = r.Header.Get("session-id")
			seenStreamField, _ = body["stream"].(bool)
			if st, ok := body["store"].(bool); ok && !st {
				seenStoreFalse = true
			}
			mu.Unlock()

			// Stream real SSE response.completed event!
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprintf(w, "event: response.in_progress\ndata: {\"type\":\"response.in_progress\"}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-6.2-sol\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello from chatgpt sse\"}]}],\"usage\":{\"input_tokens\":100,\"output_tokens\":25}}}\n\n")
		}
	}))
	defer srv.Close()

	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		ChatGPT: &harness.ChatGPTOptions{Issuer: srv.URL, APIBaseURL: srv.URL},
	})
	nowRef = rt.Now
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// 1. Verify ChatGPT provider is registered when enabled.
	var cgProv protocol.Provider
	if resp := rt.GetJSON(t, "/v1/providers/chatgpt", &cgProv); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected chatgpt provider enabled, got %d", resp.StatusCode)
	}
	if cgProv.Billing != protocol.BillingPlan || cgProv.Auth.Flow != protocol.SignInFlowCallbackURL {
		t.Fatalf("unexpected chatgpt spec: %+v", cgProv)
	}

	// 2. Start OAuth+PKCE sign-in.
	var si protocol.SignIn
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{
		Provider: "chatgpt", Name: "alice-plan",
	}, "", &si)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 start chatgpt sign-in, got %d", resp.StatusCode)
	}
	parsedAuth, err := url.Parse(si.URL)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	q := parsedAuth.Query()
	if q.Get("client_id") != "dynamic_agent_client" || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || q.Get("nonce") == "" {
		t.Fatalf("unexpected authorize query params: %s", si.URL)
	}
	mu.Lock()
	expectedChallenge = q.Get("code_challenge")
	expectedNonce = q.Get("nonce")
	mu.Unlock()

	// Wrong state returns recoverable error (sign-in stays pending).
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", protocol.CompleteSignInRequest{
		URL: "http://127.0.0.1:1455/auth/callback?state=wrong&code=abc&client_id=" + issuedClientID,
	}, "", nil)
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("expected wrong state to fail")
	}

	// Valid callback completes PKCE + RS256 OIDC verification and seals account!
	var acc protocol.Account
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", protocol.CompleteSignInRequest{
		URL: fmt.Sprintf("http://127.0.0.1:1455/auth/callback?state=%s&code=good_code&client_id=%s", q.Get("state"), issuedClientID),
	}, "", &acc)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 completing chatgpt sign-in, got %d", resp.StatusCode)
	}
	if acc.Credential != protocol.CredentialAccessToken || acc.SignIn == nil || acc.SignIn.Email == nil || *acc.SignIn.Email != "alice@chatgpt.test" {
		t.Fatalf("unexpected completed chatgpt account: %+v", acc)
	}

	// 3. Deploy agent & create actor using the ChatGPT plan account.
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "chatgpt"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "ChatGPT plan agent."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// cg-v1", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "cg", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.1.0"}, Code: "// cg-v1",
	}, "", nil)

	var created protocol.CreateActorResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/cg/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "chatgpt", ID: "gpt-6.2-sol", Reasoning: protocol.ReasoningMedium},
	}, "", &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create chatgpt actor: %d", resp.StatusCode)
	}
	actorID := created.Actor.ID

	// Turn 1: executes over SSE with session-id and store:false!
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"turn 1"}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	mu.Lock()
	sHdr, sStream, sStore := seenSessionHeader, seenStreamField, seenStoreFalse
	mu.Unlock()
	if sHdr != actorID || !sStream || !sStore {
		t.Fatalf("expected session-id=%s stream=true store=false, got hdr=%q stream=%v storeFalse=%v", actorID, sHdr, sStream, sStore)
	}

	// 4. [PROV-016] Advance clock past token expiry -> Turn 2 auto-renews token seamlessly!
	rt.Advance(90 * time.Second) // within 60s of 120s expiry
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"turn 2 after renew"}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	if refreshCount.Load() != 1 {
		t.Fatalf("expected 1 automatic OAuth refresh call, got %d", refreshCount.Load())
	}
	var actorAfterRenew protocol.Actor
	rt.GetJSON(t, "/v1/actors/"+actorID, &actorAfterRenew)
	if actorAfterRenew.LastTurn == nil || actorAfterRenew.LastTurn.End != "ok" {
		t.Fatalf("expected turn 2 ok after auto-renew, got %+v", actorAfterRenew.LastTurn)
	}

	// 5. [PROV-016] Simulate revoked refresh token -> Turn 3 marks account signIn.signedOut!
	mu.Lock()
	failNextRefresh = true
	mu.Unlock()
	rt.Advance(90 * time.Second)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"turn 3 revoked"}`),
	}, "", nil)
	rt.WaitActorIdle(t, actorID)

	var signedOutAcc protocol.Account
	rt.GetJSON(t, "/v1/accounts/"+acc.ID, &signedOutAcc)
	if signedOutAcc.SignIn == nil || signedOutAcc.SignIn.SignedOut == "" {
		t.Fatalf("expected account durably marked signIn.signedOut after invalid_grant, got %+v", signedOutAcc)
	}

	// 6. [PROV-019] Re-auth existing account -> reuses registered client_id, rejects wrong sub, clears signedOut!
	var reauth protocol.SignIn
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{
		Account: acc.ID,
	}, "", &reauth)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 reauth sign-in, got %d", resp.StatusCode)
	}
	rq := mustParseQuery(t, reauth.URL)
	if rq.Get("client_id") != issuedClientID {
		t.Fatalf("expected re-auth to reuse registered client_id %q, got %q", issuedClientID, rq.Get("client_id"))
	}
	mu.Lock()
	expectedChallenge = rq.Get("code_challenge")
	expectedNonce = rq.Get("nonce")
	currentSub = "sub_different_person"
	mu.Unlock()
	// Mismatched sub must be rejected!
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+reauth.ID+"/complete", protocol.CompleteSignInRequest{
		URL: fmt.Sprintf("http://127.0.0.1:1455/auth/callback?state=%s&code=c2&client_id=%s", rq.Get("state"), issuedClientID),
	}, "", nil)
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("expected mismatched subject on re-auth to be rejected")
	}

	// Retry re-auth with matching sub -> clears signedOut!
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{
		Account: acc.ID,
	}, "", &reauth)
	rq = mustParseQuery(t, reauth.URL)
	mu.Lock()
	expectedChallenge = rq.Get("code_challenge")
	expectedNonce = rq.Get("nonce")
	currentSub = "sub_user_alice"
	failNextRefresh = false
	mu.Unlock()
	var reauthedAcc protocol.Account
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+reauth.ID+"/complete", protocol.CompleteSignInRequest{
		URL: fmt.Sprintf("http://127.0.0.1:1455/auth/callback?state=%s&code=c3&client_id=%s", rq.Get("state"), issuedClientID),
	}, "", &reauthedAcc)
	if resp.StatusCode != http.StatusOK || reauthedAcc.SignIn == nil || reauthedAcc.SignIn.SignedOut != "" {
		t.Fatalf("expected re-auth to clear signedOut, got %d %+v", resp.StatusCode, reauthedAcc)
	}

	// 7. Verify plan-specific error classification (subscription_sharing_usage_limit_exceeded & chatpass_v2_*).
	mu.Lock()
	planErrorCode = "subscription_sharing_usage_limit_exceeded"
	mu.Unlock()
	_, pe := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "chatgpt", APIKey: currentAccessTok, Model: "gpt-6.2-sol",
		Messages: []harness.TurnMessage{{Role: "user", Text: "limit"}},
	})
	if pe == nil || pe.Kind != protocol.FailureRateLimit || !strings.Contains(pe.Message, "chatgpt.com/settings/usage") {
		t.Fatalf("expected rate_limit plan quota error, got %+v", pe)
	}
	mu.Lock()
	planErrorCode = "chatpass_v2_scope_not_authorized"
	mu.Unlock()
	_, pe = rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "chatgpt", APIKey: currentAccessTok, Model: "gpt-6.2-sol",
		Messages: []harness.TurnMessage{{Role: "user", Text: "auth"}},
	})
	if pe == nil || pe.Kind != protocol.FailureAuth {
		t.Fatalf("expected FailureAuth for chatpass_v2 error, got %+v", pe)
	}

	// 8. Archive actor and delete account -> invokes OAuth refresh token revocation!
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/archive", nil, "", nil)
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/accounts/"+acc.ID, nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 deleting chatgpt account, got %d", resp.StatusCode)
	}
	if revokeCount.Load() != 1 {
		t.Fatalf("expected 1 OAuth revoke call on account delete, got %d", revokeCount.Load())
	}
}

func TestClaudePlanLazySDKInstallSignInAndBridge(t *testing.T) {
	harness.Spec(t, "PROV-018")
	harness.Spec(t, "PROV-019")

	workTmp := t.TempDir()
	dataDir := filepath.Join(workTmp, "data")
	npmLog := filepath.Join(workTmp, "npm.log")
	cliLog := filepath.Join(workTmp, "claude-cli.log")

	// Create a fake `claude` CLI binary simulating `auth login`, `auth status`, and `auth logout`.
	fakeClaudeBin := filepath.Join(workTmp, "fake-claude")
	claudeScript := fmt.Sprintf(`#!/bin/sh
echo "CMD:$* HOME:$HOME CONFIG:$CLAUDE_CONFIG_DIR" >> %q
if [ "$1" = "auth" ] && [ "$2" = "login" ]; then
  echo "Open https://claude.ai/oauth/authorize?flow=test to sign in."
  read code
  if [ "$code" = "valid-claude-code" ]; then
    echo "logged-in" > "$CLAUDE_CONFIG_DIR/.auth"
    exit 0
  fi
  echo "invalid code" >&2
  exit 1
fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  if [ -f "$CLAUDE_CONFIG_DIR/.auth" ]; then
    echo '{"loggedIn":true,"email":"plan@claude.test","subscriptionType":"max"}'
    exit 0
  fi
  echo '{"loggedIn":false}'
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "logout" ]; then
  rm -f "$CLAUDE_CONFIG_DIR/.auth"
  exit 0
fi
exit 0
`, cliLog)
	if err := os.WriteFile(fakeClaudeBin, []byte(claudeScript), 0o755); err != nil {
		t.Fatalf("write fake claude cli: %v", err)
	}

	// Create a fake `npm` executable that lazily "installs" pinned @anthropic-ai/claude-agent-sdk into cwd!
	fakeNPMBin := filepath.Join(workTmp, "fake-npm")
	sdkVer := harness.ClaudeSDKVersion()
	npmScript := fmt.Sprintf(`#!/bin/sh
echo "NPM:$* CWD:$(pwd)" >> %q
mkdir -p node_modules/@anthropic-ai/claude-agent-sdk
cat > node_modules/@anthropic-ai/claude-agent-sdk/package.json <<'EOF'
{"name":"@anthropic-ai/claude-agent-sdk","version":"%s","type":"module","main":"index.mjs","exports":{".":"./index.mjs"}}
EOF
cat > node_modules/@anthropic-ai/claude-agent-sdk/index.mjs <<'EOF'
export async function* query({ prompt, options }) {
  yield {
    type: 'assistant',
    message: {
      model: options.model || 'claude-opus-5-5',
      content: [
        { type: 'text', text: 'claude-sdk-reply:' + prompt + ':autoMem=' + process.env.CLAUDE_CODE_DISABLE_AUTO_MEMORY + ':noUpd=' + process.env.DISABLE_AUTOUPDATER }
      ],
      usage: { input_tokens: 120, output_tokens: 30, cache_read_input_tokens: 20, cache_creation_input_tokens: 0 }
    }
  };
}
EOF
exit 0
`, npmLog, sdkVer)
	if err := os.WriteFile(fakeNPMBin, []byte(npmScript), 0o755); err != nil {
		t.Fatalf("write fake npm: %v", err)
	}

	// 1. Lazy install runs on first EnsureClaudeSDK when SDK is absent, and does NOT re-run on second call!
	sdkDir, _, ver, ran1, err := harness.EnsureClaudeSDK(context.Background(), harness.ClaudeOptions{
		DataDir:        dataDir,
		BinaryOverride: fakeClaudeBin,
		NPMBinary:      fakeNPMBin,
	})
	if err != nil || !ran1 || ver != sdkVer {
		t.Fatalf("first EnsureClaudeSDK: err=%v ran=%v ver=%q", err, ran1, ver)
	}
	_, _, _, ran2, err := harness.EnsureClaudeSDK(context.Background(), harness.ClaudeOptions{
		DataDir:        dataDir,
		BinaryOverride: fakeClaudeBin,
		NPMBinary:      fakeNPMBin,
	})
	if err != nil || ran2 {
		t.Fatalf("expected second EnsureClaudeSDK to reuse installed SDK without running npm, err=%v ran=%v", err, ran2)
	}
	// Explicit ACENTRIC_CLAUDE_SDK override never runs npm!
	_, _, _, ran3, err := harness.EnsureClaudeSDK(context.Background(), harness.ClaudeOptions{
		DataDir:        filepath.Join(workTmp, "other-data"),
		SDKDirOverride: sdkDir,
		BinaryOverride: fakeClaudeBin,
		NPMBinary:      "/nonexistent/npm",
	})
	if err != nil || ran3 {
		t.Fatalf("expected SDKDirOverride to skip npm completely, err=%v ran=%v", err, ran3)
	}

	// 2. Boot Runtime with Claude Plan enabled!
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		Claude: &harness.ClaudeOptions{
			DataDir:        dataDir,
			BinaryOverride: fakeClaudeBin,
			NPMBinary:      fakeNPMBin,
		},
	})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	var cProv protocol.Provider
	if resp := rt.GetJSON(t, "/v1/providers/claude", &cProv); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected claude provider enabled, got %d", resp.StatusCode)
	}
	if cProv.Billing != protocol.BillingPlan || cProv.Auth.Flow != protocol.SignInFlowCode || cProv.Capabilities.Compaction != protocol.CompactionInside {
		t.Fatalf("unexpected claude spec: %+v", cProv)
	}

	// 3. Sign in via POST /v1/sign-ins -> code flow -> isolated per-account folder.
	var si protocol.SignIn
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{
		Provider: "claude", Name: "claude-max",
	}, "", &si)
	if resp.StatusCode != http.StatusCreated || !strings.HasPrefix(si.URL, "https://claude.ai/") {
		t.Fatalf("expected 201 claude sign-in with URL, got %d %+v", resp.StatusCode, si)
	}

	// Empty code is recoverable (sign-in stays pending).
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", protocol.CompleteSignInRequest{Code: "   "}, "", nil)
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("expected empty code to fail")
	}

	var acc protocol.Account
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", protocol.CompleteSignInRequest{
		Code: "valid-claude-code",
	}, "", &acc)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 completing claude sign-in, got %d", resp.StatusCode)
	}
	if acc.Credential != protocol.CredentialLocalSignIn || acc.SignIn == nil || acc.SignIn.Email == nil || *acc.SignIn.Email != "plan@claude.test" {
		t.Fatalf("unexpected claude account: %+v", acc)
	}

	// Locate the single isolated account home directory created under <dataDir>/claude/accounts/.
	entries, err := os.ReadDir(filepath.Join(dataDir, "claude", "accounts"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 isolated claude account home dir, got %d (err=%v)", len(entries), err)
	}
	firstHomeName := entries[0].Name()

	// 4. Execute a real actor turn through the real Node NDJSON bridge importing our fake SDK!
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "claude"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Claude plan agent."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// claude-v1", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "cl", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.1.0"}, Code: "// claude-v1",
	}, "", nil)

	var created protocol.CreateActorResponse
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/cl/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "claude", ID: "claude-opus-5-5", Reasoning: protocol.ReasoningHigh},
	}, "", &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create claude actor: %d", resp.StatusCode)
	}

	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/inputs", protocol.SendInputRequest{
		Type: "msg", Payload: json.RawMessage(`{"text":"hello claude"}`),
	}, "", nil)
	rt.WaitActorIdle(t, created.Actor.ID)

	var msgs protocol.MessageListResponse
	rt.GetJSON(t, "/v1/actors/"+created.Actor.ID+"/messages", &msgs)
	allJSON := marshalToString(msgs.Items)
	if !strings.Contains(allJSON, "claude-sdk-reply:") || !strings.Contains(allJSON, "autoMem=1") || !strings.Contains(allJSON, "noUpd=1") {
		t.Fatalf("expected real Node bridge response with host-isolation env vars, got: %s", allJSON)
	}

	// 5. [PROV-019] Re-auth existing Claude account -> reuses the EXACT SAME isolated <home> directory!
	var reauth protocol.SignIn
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{Account: acc.ID}, "", &reauth)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("start claude reauth: %d", resp.StatusCode)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+reauth.ID+"/complete", protocol.CompleteSignInRequest{
		Code: "valid-claude-code",
	}, "", &acc)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("complete claude reauth: %d", resp.StatusCode)
	}
	entriesAfterReauth, _ := os.ReadDir(filepath.Join(dataDir, "claude", "accounts"))
	if len(entriesAfterReauth) != 1 || entriesAfterReauth[0].Name() != firstHomeName {
		t.Fatalf("expected re-auth to reuse exact same home dir %q, got %+v", firstHomeName, entriesAfterReauth)
	}

	// 6. Archive actor and delete account -> invokes `claude auth logout` and removes isolated folder!
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+created.Actor.ID+"/archive", nil, "", nil)
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/accounts/"+acc.ID, nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete claude account: %d", resp.StatusCode)
	}
	entriesAfterDel, _ := os.ReadDir(filepath.Join(dataDir, "claude", "accounts"))
	if len(entriesAfterDel) != 0 {
		t.Fatalf("expected isolated claude home dir removed on delete, found %d", len(entriesAfterDel))
	}
	cliLogBytes, _ := os.ReadFile(cliLog)
	if !strings.Contains(string(cliLogBytes), "CMD:auth logout") {
		t.Fatalf("expected claude auth logout invoked on delete, log=%s", string(cliLogBytes))
	}
}

func mustParseQuery(t *testing.T, rawURL string) url.Values {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse URL %q: %v", rawURL, err)
	}
	return u.Query()
}
