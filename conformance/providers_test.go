package conformance_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestProvidersCatalog(t *testing.T) {
	harness.Spec(t, "PROV-001")
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Unauthenticated -> 401
	resp := rt.DoJSON(t, rt.NewClient(t), http.MethodGet, "/v1/providers", nil, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated on /v1/providers, got %d", resp.StatusCode)
	}

	// List providers
	var list protocol.ProviderListResponse
	resp = rt.GetJSON(t, "/v1/providers", &list)
	if resp.StatusCode != http.StatusOK || len(list.Items) < 2 {
		t.Fatalf("expected providers list, got %d (%d items)", resp.StatusCode, len(list.Items))
	}

	// Get single provider
	var anth protocol.Provider
	resp = rt.GetJSON(t, "/v1/providers/anthropic", &anth)
	if resp.StatusCode != http.StatusOK || anth.ID != "anthropic" || !anth.Auth.CustomBaseURL || anth.Capabilities.Compaction != protocol.CompactionOlder {
		t.Fatalf("unexpected anthropic spec: %d %+v", resp.StatusCode, anth)
	}

	// Unknown provider -> 404
	var env protocol.ErrorEnvelope
	resp = rt.GetJSON(t, "/v1/providers/nonexistent", &env)
	if resp.StatusCode != http.StatusNotFound || env.Error.Code != protocol.ErrNotFound {
		t.Fatalf("expected 404 not_found, got %d %+v", resp.StatusCode, env)
	}
}

func TestAccountsLifecycleDefaultsAndGuards(t *testing.T) {
	harness.Spec(t, "PROV-002")
	harness.Spec(t, "PROV-003")
	harness.Spec(t, "PROV-004")
	harness.Spec(t, "PROV-005")
	harness.Spec(t, "PROV-006")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	var env protocol.ErrorEnvelope

	// Unknown provider -> 404
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "nope", Name: "x", APIKey: "valid-key",
	}, "", &env)
	if resp.StatusCode != http.StatusNotFound || env.Error.Code != protocol.ErrNotFound {
		t.Fatalf("expected 404 for unknown provider, got %d %+v", resp.StatusCode, env)
	}

	// Sign-in-only provider -> 400
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake-plan", Name: "x", APIKey: "valid-key",
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest {
		t.Fatalf("expected 400 for sign_in provider on /v1/accounts, got %d %+v", resp.StatusCode, env)
	}

	// Disallowed baseUrl on fake-strict -> 400
	customURL := "https://proxy.example.com"
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake-strict", Name: "strict-1", APIKey: "valid-key", BaseURL: &customURL,
	}, "", &env)
	if resp.StatusCode != http.StatusBadRequest || env.Error.Code != protocol.ErrInvalidRequest {
		t.Fatalf("expected 400 for disallowed baseUrl, got %d %+v", resp.StatusCode, env)
	}

	// Bad API key -> 422 provider_failed; network error -> 503 unavailable
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "bad", APIKey: "wrong-key",
	}, "", &env)
	if resp.StatusCode != http.StatusUnprocessableEntity || env.Error.Code != protocol.ErrProviderFailed {
		t.Fatalf("expected 422 provider_failed, got %d %+v", resp.StatusCode, env)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "down", APIKey: "unavailable-key",
	}, "", &env)
	if resp.StatusCode != http.StatusServiceUnavailable || env.Error.Code != protocol.ErrUnavailable {
		t.Fatalf("expected 503 unavailable, got %d %+v", resp.StatusCode, env)
	}

	// First account automatically becomes default
	var acc1 protocol.Account
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "primary", APIKey: "valid-key", BaseURL: &customURL,
	}, "", &acc1)
	if resp.StatusCode != http.StatusCreated || !acc1.Default || acc1.BaseURL == nil || *acc1.BaseURL != customURL {
		t.Fatalf("unexpected acc1: %d %+v", resp.StatusCode, acc1)
	}

	// Duplicate name -> 409 name_taken
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "primary", APIKey: "valid-key",
	}, "", &env)
	if resp.StatusCode != http.StatusConflict || env.Error.Code != protocol.ErrNameTaken {
		t.Fatalf("expected 409 name_taken, got %d %+v", resp.StatusCode, env)
	}

	rt.Advance(time.Second)

	// Second account with default: true atomically moves default
	var acc2 protocol.Account
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "secondary", APIKey: "valid-key", Default: true,
	}, "", &acc2)
	if resp.StatusCode != http.StatusCreated || !acc2.Default {
		t.Fatalf("expected acc2 default=true, got %d %+v", resp.StatusCode, acc2)
	}
	var refreshed1 protocol.Account
	rt.GetJSON(t, "/v1/accounts/"+acc1.ID, &refreshed1)
	if refreshed1.Default {
		t.Fatalf("expected acc1 default=false after acc2 took default")
	}

	// List & filter by provider + pagination
	var page1 protocol.AccountListResponse
	resp = rt.GetJSON(t, "/v1/accounts?provider=fake&limit=1", &page1)
	if resp.StatusCode != http.StatusOK || len(page1.Items) != 1 || page1.Items[0].ID != acc2.ID || page1.NextCursor == nil {
		t.Fatalf("unexpected page1: %d %+v", resp.StatusCode, page1)
	}
	var page2 protocol.AccountListResponse
	resp = rt.GetJSON(t, "/v1/accounts?provider=fake&limit=1&cursor="+*page1.NextCursor, &page2)
	if resp.StatusCode != http.StatusOK || len(page2.Items) != 1 || page2.Items[0].ID != acc1.ID || page2.NextCursor != nil {
		t.Fatalf("unexpected page2: %d %+v", resp.StatusCode, page2)
	}

	// PATCH acc1: clear baseUrl with explicit null + rotate apiKey -> triggers re-verification!
	verifiesBefore := rt.FakeVerifyCalls()
	var patched protocol.Account
	resp = rt.DoJSON(t, rt.Client, http.MethodPatch, "/v1/accounts/"+acc1.ID, map[string]any{
		"name":    "primary-renamed",
		"apiKey":  "valid-key-2",
		"baseUrl": nil,
	}, "", &patched)
	if resp.StatusCode != http.StatusOK || patched.Name != "primary-renamed" || patched.BaseURL != nil {
		t.Fatalf("unexpected patched acc1: %d %+v", resp.StatusCode, patched)
	}
	if rt.FakeVerifyCalls() != verifiesBefore+1 {
		t.Fatalf("expected PATCH with apiKey+baseUrl change to re-verify")
	}

	// Deletion guard when active actors reference acc2 -> 409 conflict
	rt.SetAccountActors(acc2.ID, 2)
	var acc2WithActors protocol.Account
	rt.GetJSON(t, "/v1/accounts/"+acc2.ID, &acc2WithActors)
	if acc2WithActors.Actors != 2 {
		t.Fatalf("expected actors=2, got %d", acc2WithActors.Actors)
	}
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/accounts/"+acc2.ID, nil, "", &env)
	if resp.StatusCode != http.StatusConflict || env.Error.Code != protocol.ErrConflict {
		t.Fatalf("expected 409 conflict while actors reference account, got %d %+v", resp.StatusCode, env)
	}

	// Clear actor refs -> delete default acc2 -> acc1 promoted back to default!
	rt.SetAccountActors(acc2.ID, 0)
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/accounts/"+acc2.ID, nil, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 deleting acc2, got %d", resp.StatusCode)
	}
	rt.GetJSON(t, "/v1/accounts/"+acc1.ID, &refreshed1)
	if !refreshed1.Default {
		t.Fatalf("expected acc1 to be promoted to default after acc2 deletion")
	}
}

func TestUnifiedSignInsAndExpirationAndRetry(t *testing.T) {
	harness.Spec(t, "PROV-007")
	harness.Spec(t, "PROV-008")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Start sign-in for fake-plan
	var si protocol.SignIn
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{
		Provider: "fake-plan",
		Name:     "my-plan",
	}, "", &si)
	if resp.StatusCode != http.StatusCreated || si.ID == "" || si.Flow != protocol.SignInFlowCode || si.URL == "" {
		t.Fatalf("unexpected sign-in start: %d %+v", resp.StatusCode, si)
	}

	// GET pending sign-in
	var fetched protocol.SignIn
	resp = rt.GetJSON(t, "/v1/sign-ins/"+si.ID, &fetched)
	if resp.StatusCode != http.StatusOK || fetched.ID != si.ID {
		t.Fatalf("unexpected GET sign-in: %d %+v", resp.StatusCode, fetched)
	}

	// Recoverable typoed code -> 422 provider_failed, sign-in stays alive for retry!
	var env protocol.ErrorEnvelope
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", protocol.CompleteSignInRequest{
		Code: "typo-code",
	}, "", &env)
	if resp.StatusCode != http.StatusUnprocessableEntity || env.Error.Code != protocol.ErrProviderFailed {
		t.Fatalf("expected 422 on typoed code, got %d %+v", resp.StatusCode, env)
	}

	// Retry with valid code -> 200 Account with signIn.email populated
	var acc protocol.Account
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", protocol.CompleteSignInRequest{
		Code: "good-code-123",
	}, "", &acc)
	if resp.StatusCode != http.StatusOK || acc.Credential != protocol.CredentialAccessToken || acc.SignIn == nil || acc.SignIn.Email == nil || *acc.SignIn.Email != "plan-user@example.com" {
		t.Fatalf("unexpected completed sign-in account: %d %+v", resp.StatusCode, acc)
	}

	// Re-auth existing account
	var reauth protocol.SignIn
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{Account: acc.ID}, "", &reauth)
	if resp.StatusCode != http.StatusCreated || reauth.Account == nil || *reauth.Account != acc.ID {
		t.Fatalf("unexpected re-auth start: %d %+v", resp.StatusCode, reauth)
	}
	var updated protocol.Account
	resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins/"+reauth.ID+"/complete", protocol.CompleteSignInRequest{
		Code: "good-code-123",
	}, "", &updated)
	if resp.StatusCode != http.StatusOK || updated.ID != acc.ID {
		t.Fatalf("unexpected re-auth complete: %d %+v", resp.StatusCode, updated)
	}

	// Cancel pending sign-in invokes AbandonSignIn
	var toCancel protocol.SignIn
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{Provider: "fake-plan", Name: "cancel-me"}, "", &toCancel)
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sign-ins/"+toCancel.ID, nil, "", nil)
	if resp.StatusCode != http.StatusNoContent || rt.FakePlanAbandoned() != 1 {
		t.Fatalf("expected 204 and abandoned=1, got %d abandoned=%d", resp.StatusCode, rt.FakePlanAbandoned())
	}

	// Expiration cleanup calls AbandonSignIn and rejects with 404
	var toExpire protocol.SignIn
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{Provider: "fake-plan", Name: "expire-me"}, "", &toExpire)
	rt.Advance(15 * time.Minute)
	resp = rt.GetJSON(t, "/v1/sign-ins/"+toExpire.ID, &env)
	if resp.StatusCode != http.StatusNotFound || rt.FakePlanAbandoned() != 2 {
		t.Fatalf("expected 404 on expired sign-in and abandoned=2, got %d abandoned=%d", resp.StatusCode, rt.FakePlanAbandoned())
	}

	// Deleting sign-in account calls EndAccount
	resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/accounts/"+acc.ID, nil, "", nil)
	if resp.StatusCode != http.StatusNoContent || rt.FakePlanEnded() != 1 {
		t.Fatalf("expected 204 and ended=1, got %d ended=%d", resp.StatusCode, rt.FakePlanEnded())
	}
}

func TestAccountsAuthorizationScope(t *testing.T) {
	harness.Spec(t, "PROV-009")
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Create an engine key with accounts:manage, an engine key without it, and an agent key
	var allowedKey, deniedEngine, agentKey protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "accounts-key", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine},
		Permissions: []protocol.Permission{protocol.PermAccountsManage},
	}, "", &allowedKey)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "no-accounts-engine", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine},
		Permissions: []protocol.Permission{protocol.PermActorsRead},
	}, "", &deniedEngine)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "agent-key", Scope: protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: "support"},
	}, "", &agentKey)

	anon := rt.NewClient(t)
	if resp := rt.DoJSON(t, anon, http.MethodGet, "/v1/accounts", nil, allowedKey.Token, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for engine accounts:manage key, got %d", resp.StatusCode)
	}
	for name, tok := range map[string]string{"deniedEngine": deniedEngine.Token, "agentKey": agentKey.Token} {
		var env protocol.ErrorEnvelope
		resp := rt.DoJSON(t, anon, http.MethodGet, "/v1/accounts", nil, tok, &env)
		if resp.StatusCode != http.StatusForbidden || env.Error.Code != protocol.ErrForbidden {
			t.Fatalf("%s expected 403 forbidden, got %d %+v", name, resp.StatusCode, env)
		}
		resp = rt.DoJSON(t, anon, http.MethodPost, "/v1/sign-ins", protocol.StartSignInRequest{Provider: "fake-plan", Name: "x"}, tok, &env)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s expected 403 on /v1/sign-ins, got %d", name, resp.StatusCode)
		}
	}
}

func TestProviderWireAdaptersAndCrossProviderProjection(t *testing.T) {
	harness.Spec(t, "PROV-010")
	harness.Spec(t, "PROV-011")
	harness.Spec(t, "PROV-012")

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// 1. Loopback Anthropic Messages API server
	anthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") == "rate-limited" {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limit"}`))
			return
		}
		if r.Header.Get("x-api-key") != "anth-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"bad key"}`))
			return
		}
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["thinking"] == nil {
			t.Errorf("expected thinking config on anthropic request")
		}
		harness.WriteAnthropicStream(t, w, `{
			"model": "claude-sonnet-5-5",
			"content": [
				{"type": "thinking", "thinking": "Let me inspect the order."},
				{"type": "text", "text": "Checking order #42."},
				{"type": "tool_use", "id": "tu_1", "name": "get_order", "input": {"id": 42}}
			],
			"stop_reason": "tool_use",
			"usage": {"input_tokens": 100, "cache_read_input_tokens": 50, "output_tokens": 40}
		}`)
	}))
	defer anthServer.Close()

	// Verify real Anthropic account creation through HTTP API using custom baseUrl
	anthURL := anthServer.URL
	var anthAcc protocol.Account
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "anthropic", Name: "anth-loopback", APIKey: "anth-secret", BaseURL: &anthURL,
	}, "", &anthAcc)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for loopback anthropic account, got %d", resp.StatusCode)
	}

	// Generate on Anthropic + verify usage/cost + Read + WithoutReasoning
	anthRes, pErr := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider:  "anthropic",
		APIKey:    "anth-secret",
		BaseURL:   anthServer.URL,
		Model:     "claude-sonnet-5-5",
		Reasoning: protocol.ReasoningHigh,
		WebSearch: true,
		Messages:  []harness.TurnMessage{{Role: "user", Text: "Find order 42"}},
		Tools:     []harness.ToolDef{{Name: "get_order", Description: "Look up order", Schema: map[string]any{"type": "object"}}},
	})
	if pErr != nil {
		t.Fatalf("anthropic Generate failed: %+v", pErr)
	}
	if anthRes.Usage.TotalInput != 150 || anthRes.Usage.CacheRead != 50 || anthRes.Usage.Output != 40 || anthRes.Usage.Cost == nil || anthRes.Usage.Cost.Source != protocol.CostEstimated {
		t.Fatalf("unexpected anthropic usage: %+v", anthRes.Usage)
	}

	view := rt.ProviderRead(t, "anthropic", anthRes.Message)
	if view.Text != "Checking order #42." || view.Reasoning != "Let me inspect the order." || len(view.ToolCalls) != 1 || view.ToolCalls[0].Name != "get_order" {
		t.Fatalf("unexpected anthropic Read view: %+v", view)
	}

	stripped := rt.ProviderWithoutReasoning(t, "anthropic", anthRes.Message)
	strippedView := rt.ProviderRead(t, "anthropic", stripped)
	if strippedView.Reasoning != "" || strippedView.Text != "Checking order #42." || len(strippedView.ToolCalls) != 1 {
		t.Fatalf("WithoutReasoning failed: %+v", strippedView)
	}

	// Failure classification on Anthropic 429
	_, pErr = rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "anthropic", Model: "claude-sonnet-5-5", APIKey: "rate-limited", BaseURL: anthServer.URL,
		Messages: []harness.TurnMessage{{Role: "user", Text: "hi"}},
	})
	if pErr == nil || pErr.Kind != protocol.FailureRateLimit || !pErr.Retryable || pErr.RetryAfterMs != 7000 {
		t.Fatalf("expected rate_limit retryable with RetryAfterMs=7000, got %+v", pErr)
	}

	// 2. Cross-provider projection: project Anthropic turn -> OpenAI wire format!
	projectedForOpenAI := rt.ProviderEncode(t, "openai", view, "gpt-6.2-sol")
	oaiReadBack := rt.ProviderRead(t, "openai", projectedForOpenAI)
	if oaiReadBack.Reasoning != "" || oaiReadBack.Text != "Checking order #42." || len(oaiReadBack.ToolCalls) != 1 || oaiReadBack.ToolCalls[0].ID != "tu_1" {
		t.Fatalf("cross-provider projection anthropic->openai lost fields or kept reasoning: %+v", oaiReadBack)
	}

	// 3. Loopback OpenAI Responses API server
	oaiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer oai-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if rMap, ok := req["reasoning"].(map[string]any); !ok || rMap["effort"] != "xhigh" {
			t.Errorf("expected reasoning.effort=xhigh for xhigh on openai, got %#v", req["reasoning"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object": "response", "status": "completed",
			"model": "gpt-6.2-sol",
			"output": [
				{"type": "reasoning", "summary": [{"type": "summary_text", "text": "Reasoning on oai."}]},
				{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Order #42 shipped."}]},
				{"type": "web_search_call", "id": "ws_1"}
			],
			"usage": {
				"input_tokens": 200,
				"output_tokens": 80,
				"input_tokens_details": {"cached_tokens": 40},
				"output_tokens_details": {"reasoning_tokens": 30}
			}
		}`))
	}))
	defer oaiServer.Close()

	oaiRes, pErr := rt.ProviderGenerate(t, harness.GenerateParams{
		Provider:  "openai",
		APIKey:    "oai-secret",
		BaseURL:   oaiServer.URL,
		Model:     "gpt-6.2-sol",
		Reasoning: protocol.ReasoningXHigh,
		WebSearch: true,
		Messages: []harness.TurnMessage{
			{Role: "user", Text: "Find order 42"},
			{Role: "assistant", Assistant: &projectedForOpenAI},
			{Role: "tool", ToolCallID: "tu_1", Text: `{"status":"shipped"}`},
		},
	})
	if pErr != nil {
		t.Fatalf("openai Generate failed: %+v", pErr)
	}
	if oaiRes.Usage.TotalInput != 200 || oaiRes.Usage.CacheRead != 40 || oaiRes.Usage.Reasoning != 30 || oaiRes.Usage.WebSearches != 1 {
		t.Fatalf("unexpected openai usage: %+v", oaiRes.Usage)
	}
	finalView := rt.ProviderRead(t, "openai", oaiRes.Message)
	if !strings.Contains(finalView.Text, "Order #42 shipped.") || !strings.Contains(finalView.Reasoning, "Reasoning on oai.") {
		t.Fatalf("unexpected openai Read view: %+v", finalView)
	}
}
