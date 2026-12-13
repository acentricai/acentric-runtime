package conformance_test

import (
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
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestAstraCatalogAndActorSelection(t *testing.T) {
	harness.Spec(t, "ACT-004")
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{ChatGPT: &harness.ChatGPTOptions{}})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "openai"}, {ID: "chatgpt"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Check model selection."},
	}
	rt.RegisterScriptedBundle("// astra", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "astra", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// astra",
	}, "", nil)

	for _, provider := range []string{"openai", "chatgpt"} {
		t.Run(provider, func(t *testing.T) {
			var p protocol.Provider
			rt.GetJSON(t, "/v1/providers/"+provider, &p)
			var ids []string
			for _, m := range p.Models {
				ids = append(ids, m.ID)
				if !slices.Equal(m.Reasoning.ReadableFrom, []string{m.ID}) {
					t.Errorf("%s reads %v, want only itself", m.ID, m.Reasoning.ReadableFrom)
				}
				if m.Reasoning.Persistent != (provider == "openai" && m.ID == "gpt-6.3-astra") {
					t.Fatalf("wrong persistent capability on %s/%s", provider, m.ID)
				}
			}
			if !slices.Equal(ids, []string{"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"}) {
				t.Fatalf("unexpected catalog: %v", ids)
			}
			m := p.Models[0]
			inputs := []protocol.InputKind{"text", "image", "file"}
			if provider == "openai" {
				inputs = append(inputs, "audio", "video")
			}
			for _, other := range p.Models[1:] {
				if other.Takes("audio") || other.Takes("video") {
					t.Fatalf("%s unexpectedly takes audio or video", other.ID)
				}
			}
			if m.Name != "GPT-6.3 Astra" || m.ContextWindow != 1_050_000 || m.MaxInput != 922_000 || m.MaxOutput != 128_000 ||
				!slices.Equal(m.Input, inputs) {
				t.Fatalf("unexpected Astra description: %+v", m)
			}
			if !m.Reasoning.Kept || !m.Reads(m.ID) || m.Reads("gpt-6.2-astra") ||
				m.Reasoning.LevelInPlace != (provider == "openai") || m.Reasoning.ToolsInPlace != (provider == "openai") {
				t.Fatalf("unexpected reasoning: %+v", m.Reasoning)
			}

			const path = "/v1/agents/astra/actors"
			req := protocol.CreateActorRequest{Model: protocol.ActorModel{Provider: provider, ID: "gpt-6.2-astra", Reasoning: protocol.ReasoningMedium}}
			var env protocol.ErrorEnvelope
			resp := rt.DoJSON(t, rt.Client, http.MethodPost, path, req, "", &env)
			if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest {
				t.Fatalf("create with retired model: %d %+v", resp.StatusCode, env)
			}
			req.Model.ID = m.ID
			var created protocol.CreateActorResponse
			resp = rt.DoJSON(t, rt.Client, http.MethodPost, path, req, "", &created)
			if resp.StatusCode != http.StatusCreated || created.Actor.Model != req.Model {
				t.Fatalf("create with Astra: %d %+v", resp.StatusCode, created.Actor.Model)
			}
			patch := protocol.UpdateActorRequest{Model: &protocol.UpdateActorModel{ID: str("gpt-6.2-astra")}}
			env = protocol.ErrorEnvelope{}
			resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/actors/"+created.Actor.ID, patch, "", &env)
			if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest {
				t.Fatalf("switch to retired model: %d %+v", resp.StatusCode, env)
			}
		})
	}
}

func TestTieredModelCatalogAndPricingParity(t *testing.T) {

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// 1. Check the Anthropic catalog.
	var anthProv protocol.Provider
	rt.GetJSON(t, "/v1/providers/anthropic", &anthProv)

	if len(anthProv.Models) != 4 {
		t.Fatalf("unexpected anthropic catalog: len=%d", len(anthProv.Models))
	}
	wantAnth := []string{"claude-fable-5-2", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
	for i, id := range wantAnth {
		if anthProv.Models[i].ID != id {
			t.Fatalf("anthropic model[%d]: want %s got %s", i, id, anthProv.Models[i].ID)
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
			harness.WriteAnthropicStream(t, w, `{
				"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku-5-5",
				"content":[{"type":"text","text":"ok"}],
				"usage":{
					"input_tokens":100000,"cache_read_input_tokens":30000,"cache_creation_input_tokens":20000,
					"cache_creation":{"ephemeral_1h_input_tokens":10000},
					"output_tokens":20000,
					"server_tool_use":{"web_search_requests":2}
				}
			}`)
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

	// 3. Verify OpenAI long-context (>272k) + flex service tier (0.5x) + web search pricing.
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// gpt-6.1-terra >272k tier: in=2, cr=0.1, out=7.5; flex=0.5x
		// totalInput=300,000, cached=100,000 -> uncached=200,000 ($0.40), cached=100,000 ($0.01), out=10,000 ($0.075)
		// token sum = $0.485 * 0.5 = $0.2425 + 1 web search ($0.01) = $0.2525
		_, _ = w.Write([]byte(`{
			"object":"response","status":"completed","model":"gpt-6.1-terra","service_tier":"flex",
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
		Provider: "openai", APIKey: "sk-oai", BaseURL: oaiSrv.URL, Model: "gpt-6.1-terra",
		Messages: []harness.TurnMessage{{Role: "user", Text: "flex"}},
	})
	if pe != nil {
		t.Fatalf("openai flex failed: %+v", pe)
	}
	if oaiRes.Usage.Cost == nil || math.Abs(oaiRes.Usage.Cost.USD-0.2525) > 1e-9 {
		t.Fatalf("expected openai long-context flex + search cost=$0.2525, got %+v", oaiRes.Usage.Cost)
	}

	t.Run("Astra prices the whole prompt above 272000 tokens", func(t *testing.T) {
		api := newStandIn(t)
		for _, tc := range []struct {
			input int
			usd   float64
		}{
			{272000, (268000*8 + 1000*0.4 + 1000*10 + 2000*20 + 100*40) / 1e6},
			{272001, (268001*16 + 1000*0.8 + 1000*20 + 2000*40 + 100*60) / 1e6},
		} {
			api.answers(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
				fmt.Fprintf(w, `{"object":"response","model":"gpt-6.3-astra","status":"completed","output":[],
                    "usage":{"input_tokens":%d,"output_tokens":100,"input_tokens_details":{
                        "cached_tokens":1000,"cache_write_tokens":3000,
                        "cache_write_tokens_details":{"ttl_30m_tokens":1000,"ttl_12h_tokens":2000}}}}`, tc.input)
			})
			res, pe := rt.ProviderGenerate(t, harness.GenerateParams{
				Provider: "openai", APIKey: "k", BaseURL: api.server.URL, Model: "gpt-6.3-astra",
				Messages: []harness.TurnMessage{{Role: "user", Text: "hello"}},
			})
			if pe != nil || res.Usage.Cost == nil || math.Abs(res.Usage.Cost.USD-tc.usd) > 1e-12 {
				t.Fatalf("%d tokens: want $%v, got %+v, error %+v", tc.input, tc.usd, res.Usage.Cost, pe)
			}
		}
	})

	t.Run("An answer is priced by the tier that served it", func(t *testing.T) {
		var answer string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(answer))
		}))
		defer srv.Close()
		// gpt-6.2-sol: in=2, out=10 -> 1,000 in and 100 out is $0.003 at the standard price.
		const standard = (1000*2.0 + 100*10.0) / 1e6
		const astra = (1000*8.0 + 100*40.0) / 1e6
		const luna = (1000*0.1 + 100*0.5) / 1e6
		before := time.Date(2027, 2, 28, 12, 0, 0, 0, time.UTC).Unix()
		after := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC).Unix()
		for _, c := range []struct {
			model, tier string
			created     int64
			cost        float64 // -1 is none
		}{
			{"gpt-6.3-astra", "default", before, astra},
			{"gpt-6.3-astra", "priority", before, 2 * astra},
			{"gpt-6.3-astra", "fast", before, 2 * astra},
			{"gpt-6.3-astra", "ultrafast", before, -1},
			{"gpt-6.3-astra", "ultrafast", after, -1},
			{"gpt-6.3-astra", "flex", before, -1},
			{"gpt-6.2-sol", "default", before, standard},
			{"gpt-6.2-sol", "priority", before, 2 * standard},
			{"gpt-6.2-sol", "fast", before, 2 * standard},
			{"gpt-6.2-sol", "ultrafast", before, 3 * standard},
			{"gpt-6.2-sol", "ultrafast", after, 6 * standard},
			{"gpt-6.2-sol", "scale", before, -1},
			// Each model's price says the tiers it takes.
			{"gpt-6.2-sol", "flex", before, -1},
			{"gpt-6-luna", "flex", before, 0.5 * luna},
			{"gpt-6-luna", "ultrafast", before, -1},
		} {
			answer = fmt.Sprintf(`{"object":"response","status":"completed","model":%q,"service_tier":%q,"created_at":%d,
				"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],
				"usage":{"input_tokens":1000,"output_tokens":100}}`, c.model, c.tier, c.created)
			res, pe := rt.ProviderGenerate(t, harness.GenerateParams{
				Provider: "openai", APIKey: "sk-oai", BaseURL: srv.URL, Model: c.model,
				Messages: []harness.TurnMessage{{Role: "user", Text: "tier"}},
			})
			if pe != nil {
				t.Fatalf("%s: %+v", c.tier, pe)
			}
			if c.cost < 0 && res.Usage.Cost != nil || c.cost >= 0 && (res.Usage.Cost == nil || math.Abs(res.Usage.Cost.USD-c.cost) > 1e-12) {
				t.Fatalf("%s %s at %d: expected cost %v, got %+v", c.model, c.tier, c.created, c.cost, res.Usage.Cost)
			}
		}
	})
}

func TestFireworksProviderContract(t *testing.T) {

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	var fwProv protocol.Provider
	resp := rt.GetJSON(t, "/v1/providers/fireworks", &fwProv)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected fireworks enabled by default, got %d", resp.StatusCode)
	}
	if fwProv.Auth.Type != protocol.ProviderAuthAPIKey || !fwProv.Auth.CustomBaseURL || fwProv.WebSearch {
		t.Fatalf("unexpected fireworks metadata: %+v", fwProv)
	}
	if len(fwProv.Models) != 4 {
		t.Fatalf("unexpected fireworks catalog: len=%d", len(fwProv.Models))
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
			"object": "response", "status": "completed",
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
			Provider: "fireworks", Model: "accounts/fireworks/models/kimi-k3p1-pro", APIKey: "fw-secret", BaseURL: fwSrv.URL,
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

	// 2. Plans only on SQLite: allowed on sqlite, refused on postgres.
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

	harness.Spec(t, "CGP-001")
	harness.Spec(t, "CGP-002")
	harness.Spec(t, "CGP-004")
	harness.Spec(t, "CGP-005")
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
		catalogOffline    atomic.Bool
		failNextRefresh   bool
		seenSessionHeader string
		seenStreamField   bool
		seenStoreFalse    bool
		planErrorCode     string
		planErrorBody     string
		planErrorCalls    int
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
			if r.FormValue("token_type_hint") != "refresh_token" || r.FormValue("client_id") != issuedClientID || r.FormValue("token") == "" {
				t.Error("incomplete revocation request")
			}
			if revokeCount.Add(1) != 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/v1/models":
			if catalogOffline.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			mu.Lock()
			token := currentAccessTok
			mu.Unlock()
			if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+token {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":[{"slug":"gpt-6-luna","display_name":"Plan Luna","visibility":"list"},{"slug":"gpt-6.2-astra","visibility":"list"},{"slug":"gpt-6.1-terra","visibility":"hide"},{"slug":"gpt-6.3-astra","visibility":"list"}]}`)
		case "/v1/responses":
			mu.Lock()
			wantTok := currentAccessTok
			errCode := planErrorCode
			errBody := planErrorBody
			if errBody != "" {
				planErrorCalls++
			}
			mu.Unlock()
			if errBody != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(errBody))
				return
			}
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
			w.Header()["Content-Type"] = nil // Suppress Go’s automatic type detection.
			_, _ = fmt.Fprint(w, ": heartbeat\r\n\r\n")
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
	if cgProv.Auth.Flow != protocol.SignInFlowCallbackURL {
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
	if !regexp.MustCompile(`^urn:uuid:[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`).MatchString(q.Get("ext_agent_host_id")) {
		t.Fatal("invalid host identifier")
	}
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
		Agent: "cg", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// cg-v1",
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
	// Priced as the same call through the API: Sol's $2 a million in and $10 out.
	var usage protocol.UsageReport
	rt.GetJSON(t, "/v1/usage", &usage)
	if usage.Totals.Cost == nil || math.Abs(*usage.Totals.Cost-0.00045) > 1e-12 {
		t.Fatalf("expected the plan's call priced at $0.00045, got %v", usage.Totals.Cost)
	}

	// 4. Advance clock past token expiry -> Turn 2 auto-renews token seamlessly!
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

	var restricted protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{Name: "no-account-access", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermActorsRead}}, "", &restricted)
	if resp := rt.DoJSON(t, rt.NewClient(t), http.MethodGet, "/v1/providers/chatgpt?account="+acc.ID, nil, restricted.Token, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unprivileged catalog query: %d", resp.StatusCode)
	}
	var listed protocol.Provider
	if resp := rt.GetJSON(t, "/v1/providers/chatgpt?account="+acc.ID, &listed); resp.StatusCode != 200 || len(listed.Models) != 2 || listed.Models[0].ID != "gpt-6-luna" || listed.Models[0].Name != "Plan Luna" || listed.Models[1].ID != "gpt-6.3-astra" {
		t.Fatalf("account catalog: status %d, models %+v", resp.StatusCode, listed.Models)
	}
	catalogOffline.Store(true)
	if resp := rt.GetJSON(t, "/v1/providers/chatgpt?account="+acc.ID, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("catalog outage: %d", resp.StatusCode)
	}
	catalogOffline.Store(false)
	rt.GetJSON(t, "/v1/providers/chatgpt", &listed)
	if len(listed.Models) != 4 || listed.Models[0].ID != "gpt-6.3-astra" {
		t.Fatal("account query mutated shared catalog")
	}
	// 5. Simulate revoked refresh token -> Turn 3 marks account signIn.signedOut!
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

	if resp := rt.GetJSON(t, "/v1/providers/chatgpt?account="+acc.ID, nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("signed-out catalog query: %d", resp.StatusCode)
	}
	// 6. Re-auth existing account -> reuses registered client_id, rejects wrong sub, clears signedOut!
	var reauth protocol.SignIn
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{
		Account: acc.ID,
	}, "", &reauth)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 reauth sign-in, got %d", resp.StatusCode)
	}
	rq := mustParseQuery(t, reauth.URL)
	if rq.Get("ext_agent_host_id") != q.Get("ext_agent_host_id") || rq.Get("state") == q.Get("state") || rq.Get("nonce") == q.Get("nonce") || rq.Get("code_challenge") == q.Get("code_challenge") {
		t.Fatal("reauthorization must keep only host identity stable")
	}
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

	t.Run("A used-up plan is not tried again before it resets", func(t *testing.T) {
		resets := time.Date(2026, 12, 12, 23, 43, 0, 0, time.UTC)
		mu.Lock()
		planErrorCode = ""
		planErrorBody = fmt.Sprintf(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_at":%d,"resets_in_seconds":3600}}`, resets.Unix())
		planErrorCalls = 0
		mu.Unlock()
		defer func() {
			mu.Lock()
			planErrorBody = ""
			mu.Unlock()
		}()
		_, pe := rt.ProviderGenerate(t, harness.GenerateParams{
			Provider: "chatgpt", APIKey: currentAccessTok, Model: "gpt-6.2-sol",
			Messages: []harness.TurnMessage{{Role: "user", Text: "used up"}},
		})
		if pe == nil || pe.Kind != protocol.FailureRateLimit || pe.Retryable || !strings.Contains(pe.Message, "2026-12-12 23:43 UTC") {
			t.Fatalf("expected a rate_limit not tried again, with its reset time, got %+v", pe)
		}
		mu.Lock()
		calls := planErrorCalls
		mu.Unlock()
		if calls != 1 {
			t.Fatalf("expected one call, got %d", calls)
		}
	})

	// 8. Archive actor and delete account -> invokes OAuth refresh token revocation!
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actorID+"/archive", nil, "", nil)
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/accounts/"+acc.ID, nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 deleting chatgpt account, got %d", resp.StatusCode)
	}
	if revokeCount.Load() != 2 {
		t.Fatalf("expected OAuth revocation with one retry, got %d", revokeCount.Load())
	}

	// Even when the provider stays unavailable, forget the local account and
	// explicitly report the unconfirmed remote sign-out.
	var again protocol.SignIn
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{Provider: "chatgpt", Name: "offline"}, "", &again)
	q = mustParseQuery(t, again.URL)
	mu.Lock()
	expectedChallenge, expectedNonce = q.Get("code_challenge"), q.Get("nonce")
	mu.Unlock()
	var offline protocol.Account
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+again.ID+"/complete", protocol.CompleteSignInRequest{URL: fmt.Sprintf("http://127.0.0.1:1455/auth/callback?state=%s&code=c4&client_id=%s", q.Get("state"), issuedClientID)}, "", &offline)
	var failure protocol.ErrorEnvelope
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/accounts/"+offline.ID, nil, "", &failure)
	if resp.StatusCode != http.StatusUnprocessableEntity || failure.Error.Code != protocol.ErrProviderFailed || !strings.Contains(failure.Error.Message, "deleted locally") || revokeCount.Load() != 5 {
		t.Fatalf("unconfirmed revocation: %d %+v attempts=%d", resp.StatusCode, failure.Error, revokeCount.Load())
	}
	if resp := rt.GetJSON(t, "/v1/accounts/"+offline.ID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("account retained after deletion: %d", resp.StatusCode)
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
