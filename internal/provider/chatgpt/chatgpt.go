// Package chatgpt implements OpenAI's Sign in with ChatGPT plan provider
// (OAuth 2.0 + PKCE S256 + RS256 OIDC JWKS verification + SSE Responses API, [PROV-017]).
package chatgpt

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/openai"
	"github.com/acentricai/acentric-runtime/internal/provider/pricing"
)

const (
	defaultIssuer     = "https://auth.openai.com"
	defaultAPIBaseURL = "https://api.openai.com"
	apiFormat         = "openai-responses"
	registeringClient = "dynamic_agent_client"
	appName           = "Acentric"
	redirectURI       = "http://127.0.0.1:1455/auth/callback"
	oauthResource     = "https://api.openai.com/v1"
	planScope         = "chatgpt.tokens.use.direct"
	oauthScopes       = "openid profile email offline_access resource.invoke " + planScope
	signInWait        = 10 * time.Minute
	clockSkewSeconds  = 60
	webSearchPrice    = 0.01
)

var endedRefreshCodes = map[string]bool{
	"invalid_grant":             true,
	"invalid_refresh_token":     true,
	"token_expired":             true,
	"refresh_token_expired":     true,
	"refresh_token_invalidated": true,
	"refresh_token_reused":      true,
	"invalid_client":            true,
}

type chatGPTSession struct {
	ClientID     string   `json:"clientId"`
	RefreshToken string   `json:"refreshToken"`
	IDToken      string   `json:"idToken"`
	Subject      string   `json:"subject"`
	Email        *string  `json:"email"`
	Scopes       []string `json:"scopes"`
}

type pendingAuth struct {
	State    string
	Nonce    string
	Verifier string
	ClientID string // set on re-auth
	Subject  string // set on re-auth
}

// Options configures the ChatGPT subscription provider (defaults target OpenAI production endpoints).
type Options struct {
	HTTPClient *http.Client
	Issuer     string
	APIBaseURL string
	HostID     string
	Now        func() time.Time
}

// Provider implements core.ModelProvider, core.SignInReauthProvider, and core.CredentialRenewer for ChatGPT plans.
type Provider struct {
	httpClient *http.Client
	issuer     string
	apiBaseURL string
	hostID     string
	now        func() time.Time
	models     []protocol.ProviderModel

	mu      sync.Mutex
	pending map[string]*pendingAuth
}

var (
	_ core.ModelProvider        = (*Provider)(nil)
	_ core.SignInReauthProvider = (*Provider)(nil)
	_ core.CredentialRenewer    = (*Provider)(nil)
)

// New constructs a ChatGPT plan provider.
func New(opts Options) *Provider {
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	issuer := strings.TrimRight(opts.Issuer, "/")
	if issuer == "" {
		issuer = defaultIssuer
	}
	apiBase := strings.TrimRight(opts.APIBaseURL, "/")
	if apiBase == "" {
		apiBase = defaultAPIBaseURL
	}
	hostID := opts.HostID
	if hostID == "" {
		hostID = "acentric-" + randomToken(12)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Provider{
		httpClient: client,
		issuer:     issuer,
		apiBaseURL: apiBase,
		hostID:     hostID,
		now:        nowFn,
		models:     openai.CatalogModels(),
		pending:    make(map[string]*pendingAuth),
	}
}

func (p *Provider) Spec() protocol.Provider {
	return protocol.Provider{
		ID:      "chatgpt",
		Name:    "ChatGPT",
		Auth:    protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn, Flow: protocol.SignInFlowCallbackURL},
		Billing: protocol.BillingPlan,
		Capabilities: protocol.ProviderCapabilities{
			WebSearch:  true,
			Images:     true,
			Files:      true,
			Compaction: protocol.CompactionAll,
		},
		DefaultModel: "gpt-6.2-sol",
		Models:       p.models,
	}
}

func (p *Provider) VerifyAPIKey(_ context.Context, _ protocol.Secret, _ string) error {
	return &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "chatgpt uses sign_in auth"}
}

func (p *Provider) StartSignIn(ctx context.Context) (core.PendingSignInData, error) {
	return p.startSignIn(ctx, nil)
}

func (p *Provider) StartSignInAgain(ctx context.Context, existingCredential []byte) (core.PendingSignInData, error) {
	sess, err := parseSession(existingCredential)
	if err != nil {
		return core.PendingSignInData{}, err
	}
	return p.startSignIn(ctx, sess)
}

func (p *Provider) startSignIn(_ context.Context, before *chatGPTSession) (core.PendingSignInData, error) {
	verifier := randomToken(32)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	state := randomToken(32)
	nonce := randomToken(32)

	pa := &pendingAuth{
		State:    state,
		Nonce:    nonce,
		Verifier: verifier,
	}
	q := url.Values{}
	if before != nil && before.ClientID != "" {
		pa.ClientID = before.ClientID
		pa.Subject = before.Subject
		q.Set("client_id", before.ClientID)
		if before.IDToken != "" {
			q.Set("id_token_hint", before.IDToken)
		}
		if before.Email != nil && *before.Email != "" {
			q.Set("login_hint", *before.Email)
		}
	} else {
		q.Set("client_id", registeringClient)
		q.Set("agent_name_hint", appName)
	}
	q.Set("ext_agent_host_id", p.hostID)
	q.Set("response_type", "code")
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", oauthScopes)
	q.Set("resource", oauthResource)
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge_method", "S256")
	q.Set("code_challenge", challenge)

	p.mu.Lock()
	p.pending[state] = pa
	p.mu.Unlock()

	return core.PendingSignInData{
		Flow:      protocol.SignInFlowCallbackURL,
		URL:       p.issuer + "/api/accounts/authorize?" + q.Encode(),
		ExpiresAt: p.now().Add(signInWait).UnixMilli(),
		State:     state,
	}, nil
}

func (p *Provider) CompleteSignIn(ctx context.Context, stateID string, req protocol.CompleteSignInRequest) (core.SignInCredential, error) {
	p.mu.Lock()
	pa, ok := p.pending[stateID]
	p.mu.Unlock()
	if !ok {
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "sign-in state not found or expired"}
	}

	rawReturn := strings.TrimSpace(req.URL)
	if rawReturn == "" {
		rawReturn = strings.TrimSpace(req.Code)
	}
	answer := parseReturnedQuery(rawReturn)

	if answer.Get("state") != pa.State {
		return core.SignInCredential{}, &core.ProviderError{
			Kind:        protocol.FailureInvalidRequest,
			Message:     "That is not the address of this sign-in: paste the callback URL from the sign-in you just completed",
			Recoverable: true,
		}
	}
	if errCode := answer.Get("error"); errCode != "" {
		msg := "ChatGPT did not sign in: " + errCode
		if errCode == "access_denied" {
			msg = "The sign-in was declined at ChatGPT"
		} else if desc := answer.Get("error_description"); desc != "" {
			msg = "ChatGPT did not sign in: " + desc
		}
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureAuth, Message: msg}
	}
	code := answer.Get("code")
	if code == "" {
		return core.SignInCredential{}, &core.ProviderError{
			Kind:        protocol.FailureInvalidRequest,
			Message:     "That address has no sign-in code in it",
			Recoverable: true,
		}
	}

	namedClient := answer.Get("client_id")
	var clientID string
	if pa.ClientID == "" {
		if namedClient == "" || namedClient == registeringClient {
			return core.SignInCredential{}, &core.ProviderError{
				Kind:        protocol.FailureInvalidRequest,
				Message:     "ChatGPT did not finish registering Acentric for this account: sign in again",
				Recoverable: true,
			}
		}
		clientID = namedClient
	} else {
		if namedClient != "" && namedClient != pa.ClientID {
			return core.SignInCredential{}, &core.ProviderError{
				Kind:    protocol.FailureAuth,
				Message: "ChatGPT answered for another registration of Acentric than this account's",
			}
		}
		clientID = pa.ClientID
	}

	tokens, err := p.tokenCall(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {code},
		"code_verifier": {pa.Verifier},
		"redirect_uri":  {redirectURI},
		"resource":      {oauthResource},
	}, false)
	if err != nil {
		return core.SignInCredential{}, err
	}

	idToken, _ := tokens["id_token"].(string)
	if idToken == "" {
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureOther, Message: "ChatGPT sign-in returned no ID token"}
	}
	claims, err := p.verifyIDToken(ctx, idToken, clientID, pa.Nonce)
	if err != nil {
		return core.SignInCredential{}, err
	}
	sub, _ := claims["sub"].(string)
	if pa.Subject != "" && sub != pa.Subject {
		return core.SignInCredential{}, &core.ProviderError{
			Kind:    protocol.FailureAuth,
			Message: "That is another ChatGPT account than this one: sign in with the account it was made with",
		}
	}
	scopes := extractScopes(tokens)
	hasPlanScope := false
	for _, sc := range scopes {
		if sc == planScope {
			hasPlanScope = true
			break
		}
	}
	if !hasPlanScope {
		return core.SignInCredential{}, &core.ProviderError{
			Kind:    protocol.FailureAuth,
			Message: "Acentric was not allowed to use the ChatGPT plan: sign in again and allow it",
		}
	}
	refreshToken, _ := tokens["refresh_token"].(string)
	if refreshToken == "" {
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureOther, Message: "ChatGPT sign-in returned no refresh token"}
	}

	var email *string
	if e, _ := claims["email"].(string); e != "" {
		email = &e
	}
	sess := chatGPTSession{
		ClientID:     clientID,
		RefreshToken: refreshToken,
		IDToken:      idToken,
		Subject:      sub,
		Email:        email,
		Scopes:       scopes,
	}
	cred, err := p.buildCredential(tokens, sess)
	if err != nil {
		return core.SignInCredential{}, err
	}

	p.mu.Lock()
	delete(p.pending, stateID)
	p.mu.Unlock()
	return cred, nil
}

func (p *Provider) AbandonSignIn(_ context.Context, stateID string) error {
	p.mu.Lock()
	delete(p.pending, stateID)
	p.mu.Unlock()
	return nil
}

func (p *Provider) RenewAccount(ctx context.Context, credBytes []byte) (core.SignInCredential, error) {
	before, err := parseSession(credBytes)
	if err != nil {
		return core.SignInCredential{}, err
	}
	tokens, err := p.tokenCall(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {before.ClientID},
		"refresh_token": {before.RefreshToken},
		"resource":      {oauthResource},
	}, true)
	if err != nil {
		return core.SignInCredential{}, err
	}

	updated := *before
	if rt, _ := tokens["refresh_token"].(string); rt != "" {
		updated.RefreshToken = rt
	}
	if idt, _ := tokens["id_token"].(string); idt != "" {
		updated.IDToken = idt
	}
	if _, hasScope := tokens["scope"]; hasScope {
		updated.Scopes = extractScopes(tokens)
	} else if _, hasScopes := tokens["scopes"]; hasScopes {
		updated.Scopes = extractScopes(tokens)
	}
	return p.buildCredential(tokens, updated)
}

func (p *Provider) EndAccount(ctx context.Context, credBytes []byte) error {
	sess, err := parseSession(credBytes)
	if err != nil {
		return err
	}
	form := url.Values{
		"token":           {sess.RefreshToken},
		"token_type_hint": {"refresh_token"},
		"client_id":       {sess.ClientID},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.issuer+"/api/accounts/oauth/revoke", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return &core.ProviderError{Kind: protocol.FailureNetwork, Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return &core.ProviderError{
			Kind:      protocol.FailureOther,
			Message:   fmt.Sprintf("ChatGPT answered %d when ending sign-in", resp.StatusCode),
			Retryable: resp.StatusCode >= 500,
		}
	}
	return nil
}

func (p *Provider) Generate(ctx context.Context, req core.GenerateRequest) (core.GenerateResult, error) {
	start := p.now()
	model := req.Model
	if model == "" {
		model = p.Spec().DefaultModel
	}

	input := make([]map[string]any, 0, len(req.Messages)+1)
	if req.SystemPrompt != "" {
		input = append(input, map[string]any{"role": "developer", "content": req.SystemPrompt})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "user":
			if len(m.Parts) > 0 {
				input = append(input, map[string]any{"role": "user", "content": encodeParts(m.Parts)})
			} else {
				input = append(input, map[string]any{"role": "user", "content": m.Text})
			}
		case "tool":
			var out any = m.Text
			if len(m.Parts) > 0 {
				out = encodeParts(m.Parts)
			}
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  out,
			})
		case "assistant":
			if m.Assistant != nil {
				for _, item := range m.Assistant.Content {
					cleaned := make(map[string]any, len(item))
					for k, v := range item {
						if k == "created_by" {
							continue
						}
						cleaned[k] = v
					}
					input = append(input, cleaned)
				}
			} else {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": []map[string]any{{"type": "output_text", "text": m.Text}},
				})
			}
		}
	}

	// ChatGPT plan preview constraints: stream:true, store:false, no max_output_tokens/metadata/temperature.
	payload := map[string]any{
		"model":               model,
		"input":               input,
		"stream":              true,
		"store":               false,
		"parallel_tool_calls": true,
		"include":             []string{"reasoning.encrypted_content"},
	}
	if req.SessionID != "" {
		payload["prompt_cache_key"] = req.SessionID
	}
	if effort := mapReasoningEffort(req.Reasoning); effort != "" {
		payload["reasoning"] = map[string]any{"effort": effort, "summary": "auto", "context": "all_turns"}
	}

	var tools []map[string]any
	for _, t := range req.Tools {
		tools = append(tools, map[string]any{
			"type":        "function",
			"name":        t.Name,
			"description": t.Description,
			"parameters":  t.Schema,
		})
	}
	if req.WebSearch {
		tools = append(tools, map[string]any{"type": "web_search", "external_web_access": true})
	}
	if len(tools) > 0 {
		payload["tools"] = tools
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return core.GenerateResult{}, err
	}

	apiBase := p.apiBaseURL
	if req.BaseURL != "" {
		apiBase = strings.TrimRight(req.BaseURL, "/")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/v1/responses", bytes.NewReader(bodyBytes))
	if err != nil {
		return core.GenerateResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("Authorization", "Bearer "+req.Credential.Expose())
	if req.SessionID != "" {
		httpReq.Header.Set("session-id", req.SessionID)
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return core.GenerateResult{}, &core.ProviderError{Kind: protocol.FailureNetwork, Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
		return core.GenerateResult{}, classifyPlanError(resp.StatusCode, resp.Header, string(errBody))
	}

	rawResponse, err := readResponsesStreamOrJSON(resp.Header.Get("Content-Type"), resp.Body)
	if err != nil {
		return core.GenerateResult{}, err
	}

	var parsed struct {
		Model  string           `json:"model"`
		Output []map[string]any `json:"output"`
		Usage  struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			InputTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputTokensDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rawResponse, &parsed); err != nil {
		return core.GenerateResult{}, fmt.Errorf("decode chatgpt response: %w", err)
	}
	if parsed.Model != "" {
		model = parsed.Model
	}

	webSearches := 0
	for _, item := range parsed.Output {
		if typ, _ := item["type"].(string); typ == "web_search_call" {
			webSearches++
		}
	}
	uncachedIn := parsed.Usage.InputTokens - parsed.Usage.InputTokensDetails.CachedTokens
	if uncachedIn < 0 {
		uncachedIn = 0
	}
	usage := protocol.Usage{
		TotalInput:  parsed.Usage.InputTokens,
		Input:       uncachedIn,
		CacheRead:   parsed.Usage.InputTokensDetails.CachedTokens,
		Output:      parsed.Usage.OutputTokens,
		Reasoning:   parsed.Usage.OutputTokensDetails.ReasoningTokens,
		WebSearches: webSearches,
		DurationMs:  p.now().Sub(start).Milliseconds(),
	}
	usage.Cost = pricing.Estimate(usage, openai.CatalogPricing()[model], pricing.Options{
		Multiplier:      1,
		WebSearchUSD:    webSearchPrice,
		HasWebSearchFee: true,
	})

	return core.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: "chatgpt",
			API:      apiFormat,
			Model:    model,
			Content:  parsed.Output,
		},
		Usage: usage,
	}, nil
}

func (p *Provider) Read(msg protocol.AssistantMessage) protocol.AssistantView {
	return openai.New(nil).Read(msg)
}

func (p *Provider) Encode(view protocol.AssistantView, model string) protocol.AssistantMessage {
	encoded := openai.New(nil).Encode(view, model)
	encoded.Provider = "chatgpt"
	return encoded
}

func (p *Provider) WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage {
	return openai.New(nil).WithoutReasoning(msg)
}

// --- OAuth, JWKS & SSE helpers ---

func (p *Provider) tokenCall(ctx context.Context, form url.Values, isRefresh bool) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.issuer+"/api/accounts/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, &core.ProviderError{Kind: protocol.FailureNetwork, Message: "ChatGPT's sign-in could not be reached: " + err.Error(), Retryable: true}
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	var body map[string]any
	_ = json.Unmarshal(bodyBytes, &body)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && body != nil {
		return body, nil
	}
	errCode := extractErrorCode(body)
	errDesc, _ := body["error_description"].(string)
	if isRefresh && endedRefreshCodes[errCode] {
		return nil, &core.ProviderError{
			Kind:    protocol.FailureAuth,
			Message: "The ChatGPT sign-in has ended: sign the account in again",
		}
	}
	if !isRefresh && errCode == "invalid_grant" {
		return nil, &core.ProviderError{
			Kind:        protocol.FailureInvalidRequest,
			Message:     "ChatGPT did not accept that sign-in code; start or retry sign-in",
			Recoverable: true,
		}
	}
	msg := fmt.Sprintf("ChatGPT's sign-in answered %d", resp.StatusCode)
	if errDesc != "" {
		msg += ": " + errDesc
	} else if errCode != "" {
		msg += ": " + errCode
	}
	kind := protocol.FailureInvalidRequest
	if resp.StatusCode >= 500 {
		kind = protocol.FailureOverloaded
	}
	return nil, &core.ProviderError{Kind: kind, Message: msg, Retryable: resp.StatusCode >= 500}
}

func (p *Provider) verifyIDToken(ctx context.Context, token, clientID, nonce string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT returned a malformed ID token"}
	}
	header, err := decodeJWTPart(parts[0])
	if err != nil {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT returned an unreadable ID token header"}
	}
	claims, err := decodeJWTPart(parts[1])
	if err != nil {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT returned unreadable ID token claims"}
	}
	if alg, _ := header["alg"].(string); alg != "RS256" {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token must be signed with RS256"}
	}
	kid, _ := header["kid"].(string)
	pubKey, err := p.fetchJWKSKey(ctx, kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token signature encoding invalid"}
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, digest[:], sig); err != nil {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token signature verification failed"}
	}

	if iss, _ := claims["iss"].(string); iss != p.issuer {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token issuer mismatch"}
	}
	if !audienceMatches(claims["aud"], clientID) {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token audience mismatch"}
	}
	exp, ok := claims["exp"].(float64)
	if !ok || int64(exp)+clockSkewSeconds < p.now().Unix() {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token has expired"}
	}
	if gotNonce, _ := claims["nonce"].(string); gotNonce != nonce {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token nonce mismatch"}
	}
	if sub, _ := claims["sub"].(string); sub == "" {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token has no subject"}
	}
	return claims, nil
}

func (p *Provider) fetchJWKSKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.issuer+"/.well-known/jwks.json", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, &core.ProviderError{Kind: protocol.FailureNetwork, Message: "ChatGPT signing keys unreachable: " + err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &core.ProviderError{Kind: protocol.FailureNetwork, Message: fmt.Sprintf("ChatGPT JWKS returned %d", resp.StatusCode), Retryable: true}
	}
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		return nil, &core.ProviderError{Kind: protocol.FailureOther, Message: "invalid ChatGPT JWKS JSON"}
	}
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" {
			continue
		}
		if kid != "" && k.Kid != kid {
			continue
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		eInt := 0
		for _, b := range eBytes {
			eInt = (eInt << 8) | int(b)
		}
		if eInt <= 0 {
			continue
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: eInt}, nil
	}
	return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token signed with unpublished key"}
}

func (p *Provider) buildCredential(tokens map[string]any, sess chatGPTSession) (core.SignInCredential, error) {
	accessToken, _ := tokens["access_token"].(string)
	if accessToken == "" {
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureOther, Message: "ChatGPT returned no access token"}
	}
	expiresSec := int64(3600)
	if f, ok := tokens["expires_in"].(float64); ok && f > 0 {
		expiresSec = int64(f)
	}
	sessRaw, err := json.Marshal(sess)
	if err != nil {
		return core.SignInCredential{}, err
	}
	env := core.AccessTokenEnvelope{
		AccessToken: accessToken,
		ExpiresAt:   p.now().Add(time.Duration(expiresSec) * time.Second).UnixMilli(),
		Session:     sessRaw,
	}
	payload, err := json.Marshal(env)
	if err != nil {
		return core.SignInCredential{}, err
	}
	return core.SignInCredential{
		Kind:    protocol.CredentialAccessToken,
		Payload: payload,
		Email:   sess.Email,
	}, nil
}

func parseSession(raw []byte) (*chatGPTSession, error) {
	var env core.AccessTokenEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "This is not a valid ChatGPT sign-in: sign in again"}
	}
	var sess chatGPTSession
	if len(env.Session) == 0 || json.Unmarshal(env.Session, &sess) != nil || sess.ClientID == "" || sess.RefreshToken == "" {
		return nil, &core.ProviderError{Kind: protocol.FailureAuth, Message: "This is not a valid ChatGPT sign-in: sign in again"}
	}
	return &sess, nil
}

func readResponsesStreamOrJSON(contentType string, body io.Reader) ([]byte, error) {
	if !strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		b, err := io.ReadAll(body)
		if err != nil {
			return nil, &core.ProviderError{Kind: protocol.FailureNetwork, Message: err.Error(), Retryable: true}
		}
		return b, nil
	}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var dataLines []string
	var completedResp json.RawMessage

	flushEvent := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		joined := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = nil
		if joined == "" || joined == "[DONE]" {
			return nil
		}
		var evt struct {
			Type     string          `json:"type"`
			Response json.RawMessage `json:"response"`
			Error    struct {
				Code    string `json:"code"`
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(joined), &evt); err != nil {
			return nil
		}
		switch evt.Type {
		case "response.completed", "response.incomplete":
			if len(evt.Response) > 0 {
				completedResp = evt.Response
			}
		case "response.failed":
			return classifyPlanErrorBody(http.StatusBadRequest, evt.Response)
		case "error":
			code := evt.Error.Code
			if code == "" {
				code = evt.Error.Type
			}
			return classifyPlanCode(code, evt.Error.Message, http.StatusBadRequest)
		}
		return nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flushEvent(); err != nil {
				return nil, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, &core.ProviderError{Kind: protocol.FailureNetwork, Message: err.Error(), Retryable: true}
	}
	if err := flushEvent(); err != nil {
		return nil, err
	}
	if len(completedResp) == 0 {
		return nil, &core.ProviderError{Kind: protocol.FailureOther, Message: "ChatGPT stream ended without a completed response", Retryable: true}
	}
	return completedResp, nil
}

func classifyPlanError(status int, headers http.Header, body string) error {
	var parsed struct {
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &parsed)
	code := parsed.Error.Code
	if code == "" {
		code = parsed.Error.Type
	}
	msg := parsed.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(body)
	}
	if err := classifyPlanCode(code, msg, status); err != nil {
		return err
	}

	retryAfterMs := int64(0)
	if secs, err := strconv.ParseInt(strings.TrimSpace(headers.Get("Retry-After")), 10, 64); err == nil && secs > 0 {
		retryAfterMs = secs * 1000
	}
	lower := strings.ToLower(msg)
	if status == http.StatusBadRequest && (strings.Contains(lower, "exceeds the context window") || strings.Contains(lower, "maximum context length")) {
		return &core.ProviderError{Kind: protocol.FailureContextLength, Message: msg}
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return &core.ProviderError{Kind: protocol.FailureAuth, Message: msg}
	case http.StatusTooManyRequests:
		return &core.ProviderError{Kind: protocol.FailureRateLimit, Message: msg, Retryable: true, RetryAfterMs: retryAfterMs}
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		return &core.ProviderError{Kind: protocol.FailureOverloaded, Message: msg, Retryable: true, RetryAfterMs: retryAfterMs}
	case http.StatusBadRequest:
		return &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: msg}
	default:
		return &core.ProviderError{Kind: protocol.FailureOther, Message: msg, Retryable: status >= 500}
	}
}

func classifyPlanErrorBody(status int, respRaw json.RawMessage) error {
	var parsed struct {
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(respRaw, &parsed)
	code := parsed.Error.Code
	if code == "" {
		code = parsed.Error.Type
	}
	if err := classifyPlanCode(code, parsed.Error.Message, status); err != nil {
		return err
	}
	return &core.ProviderError{Kind: protocol.FailureOther, Message: parsed.Error.Message}
}

func classifyPlanCode(code, message string, status int) error {
	switch code {
	case "subscription_sharing_usage_limit_exceeded":
		return &core.ProviderError{
			Kind:    protocol.FailureRateLimit,
			Message: "The ChatGPT plan's limit for Acentric is reached: see https://chatgpt.com/settings/usage",
		}
	case "subscription_sharing_user_not_eligible":
		return &core.ProviderError{
			Kind:    protocol.FailureRateLimit,
			Message: "This ChatGPT account or workspace may not use its plan in Acentric",
		}
	case "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
		return &core.ProviderError{Kind: protocol.FailureOverloaded, Message: nonEmpty(message, code), Retryable: true}
	case "subscription_sharing_unsupported_capability", "subscription_sharing_route_not_supported":
		return &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: nonEmpty(message, code)}
	case "subscription_sharing_invalid_user", "chatpass_v2_scope_not_authorized", "chatpass_v2_invalid_authorization_context":
		return &core.ProviderError{Kind: protocol.FailureAuth, Message: nonEmpty(message, code)}
	default:
		_ = status
		return nil
	}
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

func parseReturnedQuery(raw string) url.Values {
	if u, err := url.Parse(raw); err == nil && u.RawQuery != "" {
		return u.Query()
	}
	if idx := strings.Index(raw, "?"); idx >= 0 {
		q, _ := url.ParseQuery(raw[idx+1:])
		return q
	}
	q, _ := url.ParseQuery(raw)
	return q
}

func decodeJWTPart(seg string) (map[string]any, error) {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func audienceMatches(rawAud any, expected string) bool {
	switch v := rawAud.(type) {
	case string:
		return v == expected
	case []any:
		for _, item := range v {
			if s, _ := item.(string); s == expected {
				return true
			}
		}
	}
	return false
}

func extractScopes(tokens map[string]any) []string {
	raw := tokens["scope"]
	if raw == nil {
		raw = tokens["scopes"]
	}
	switch v := raw.(type) {
	case string:
		return strings.Fields(v)
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, _ := item.(string); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func extractErrorCode(body map[string]any) string {
	if body == nil {
		return ""
	}
	switch v := body["error"].(type) {
	case string:
		return v
	case map[string]any:
		if s, _ := v["code"].(string); s != "" {
			return s
		}
	}
	return ""
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func mapReasoningEffort(r protocol.Reasoning) string {
	switch r {
	case protocol.ReasoningLow:
		return "low"
	case protocol.ReasoningMedium:
		return "medium"
	case protocol.ReasoningHigh:
		return "high"
	case protocol.ReasoningXHigh:
		return "xhigh"
	case protocol.ReasoningMax:
		return "max"
	default:
		return ""
	}
}

func encodeParts(parts []protocol.ContentPart) []map[string]any {
	blocks := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			blocks = append(blocks, map[string]any{"type": "input_text", "text": p.Text})
		case "image":
			if p.Data != "" {
				mt := p.MediaType
				if mt == "" {
					mt = "image/png"
				}
				blocks = append(blocks, map[string]any{"type": "input_image", "image_url": "data:" + mt + ";base64," + p.Data})
			} else if p.URL != "" {
				blocks = append(blocks, map[string]any{"type": "input_image", "image_url": p.URL})
			}
		case "file":
			if p.Data != "" {
				mt := p.MediaType
				if mt == "" {
					mt = "application/pdf"
				}
				blocks = append(blocks, map[string]any{"type": "input_file", "filename": p.Filename, "file_data": "data:" + mt + ";base64," + p.Data})
			}
		}
	}
	return blocks
}
