// Package chatgpt implements OpenAI's Sign in with ChatGPT plan provider
// (OAuth 2.0 + PKCE S256 + RS256 OIDC JWKS verification + SSE Responses API).
package chatgpt

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/httpcall"
	"github.com/acentricai/acentric-runtime/internal/providers/openai"
	"github.com/acentricai/acentric-runtime/internal/providers/pricing"
	"github.com/acentricai/acentric-runtime/internal/providers/responses"
)

const (
	defaultIssuer     = "https://auth.openai.com"
	defaultAPIBaseURL = "https://api.openai.com"
	apiFormat         = protocol.FormatOpenAIResponses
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

// Provider implements providers.ModelProvider, providers.SignInReauthProvider, and providers.CredentialRenewer for ChatGPT plans.
type Provider struct {
	// httpClient signs in and out; callClient makes the calls of the model, whose limits are
	// httpcall's.
	httpClient *http.Client
	callClient *http.Client
	issuer     string
	apiBaseURL string
	hostID     string
	now        func() time.Time

	mu      sync.Mutex
	pending map[string]*pendingAuth
}

var (
	_ providers.ModelProvider        = (*Provider)(nil)
	_ providers.SignInReauthProvider = (*Provider)(nil)
	_ providers.CredentialRenewer    = (*Provider)(nil)
)

// NewHostID returns a UUIDv4 URN for a new installation. Servers persist it across restarts.
func NewHostID() string {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

// New constructs a ChatGPT plan provider.
func New(opts Options) *Provider {
	client, callClient := opts.HTTPClient, opts.HTTPClient
	if callClient == nil {
		callClient = httpcall.Client()
	}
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
		hostID = NewHostID()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Provider{
		httpClient: client,
		callClient: callClient,
		issuer:     issuer,
		apiBaseURL: apiBase,
		hostID:     hostID,
		now:        nowFn,
		pending:    make(map[string]*pendingAuth),
	}
}

// Compacted is the answer to a compaction request with only what stands for the conversation:
// a plan compacts on the server before it answers, so its first compaction item.
func (p *Provider) Compacted(msg protocol.AssistantMessage) (protocol.AssistantMessage, bool) {
	return openai.CompactedItems(msg, true)
}

func (p *Provider) VerifyAPIKey(_ context.Context, _ protocol.Secret, _ string) error {
	return &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "chatgpt uses sign_in auth"}
}

func (p *Provider) StartSignIn(ctx context.Context) (providers.PendingSignInData, error) {
	return p.startSignIn(ctx, nil)
}

func (p *Provider) StartSignInAgain(ctx context.Context, existingCredential []byte) (providers.PendingSignInData, error) {
	sess, err := parseSession(existingCredential)
	if err != nil {
		return providers.PendingSignInData{}, err
	}
	return p.startSignIn(ctx, sess)
}

func (p *Provider) startSignIn(_ context.Context, before *chatGPTSession) (providers.PendingSignInData, error) {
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

	return providers.PendingSignInData{
		Flow:      protocol.SignInFlowCallbackURL,
		URL:       p.issuer + "/api/accounts/authorize?" + q.Encode(),
		ExpiresAt: p.now().Add(signInWait).UnixMilli(),
		State:     state,
	}, nil
}

func (p *Provider) CompleteSignIn(ctx context.Context, stateID string, req protocol.CompleteSignInRequest) (_ providers.SignInCredential, retErr error) {
	p.mu.Lock()
	pa, ok := p.pending[stateID]
	p.mu.Unlock()
	if !ok {
		return providers.SignInCredential{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "sign-in state not found or expired"}
	}
	defer func() {
		if retErr == nil {
			return
		}
		if pErr, ok := retErr.(*providers.ProviderError); ok && pErr.Recoverable {
			return
		}
		p.mu.Lock()
		delete(p.pending, stateID)
		p.mu.Unlock()
	}()

	rawReturn := strings.TrimSpace(req.URL)
	if rawReturn == "" {
		rawReturn = strings.TrimSpace(req.Code)
	}
	answer := parseReturnedQuery(rawReturn)

	if answer.Get("state") != pa.State {
		return providers.SignInCredential{}, &providers.ProviderError{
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
		return providers.SignInCredential{}, &providers.ProviderError{Kind: protocol.FailureAuth, Message: msg}
	}
	code := answer.Get("code")
	if code == "" {
		return providers.SignInCredential{}, &providers.ProviderError{
			Kind:        protocol.FailureInvalidRequest,
			Message:     "That address has no sign-in code in it",
			Recoverable: true,
		}
	}

	namedClient := answer.Get("client_id")
	var clientID string
	if pa.ClientID == "" {
		if namedClient == "" || namedClient == registeringClient {
			return providers.SignInCredential{}, &providers.ProviderError{
				Kind:        protocol.FailureInvalidRequest,
				Message:     "ChatGPT did not finish registering Acentric for this account: sign in again",
				Recoverable: true,
			}
		}
		clientID = namedClient
	} else {
		if namedClient != "" && namedClient != pa.ClientID {
			return providers.SignInCredential{}, &providers.ProviderError{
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
		return providers.SignInCredential{}, err
	}

	idToken, _ := tokens["id_token"].(string)
	if idToken == "" {
		return providers.SignInCredential{}, &providers.ProviderError{Kind: protocol.FailureOther, Message: "ChatGPT sign-in returned no ID token"}
	}
	claims, err := p.verifyIDToken(ctx, idToken, clientID, pa.Nonce)
	if err != nil {
		return providers.SignInCredential{}, err
	}
	sub, _ := claims["sub"].(string)
	if pa.Subject != "" && sub != pa.Subject {
		return providers.SignInCredential{}, &providers.ProviderError{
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
		return providers.SignInCredential{}, &providers.ProviderError{
			Kind:    protocol.FailureAuth,
			Message: "Acentric was not allowed to use the ChatGPT plan: sign in again and allow it",
		}
	}
	refreshToken, _ := tokens["refresh_token"].(string)
	if refreshToken == "" {
		return providers.SignInCredential{}, &providers.ProviderError{Kind: protocol.FailureOther, Message: "ChatGPT sign-in returned no refresh token"}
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
		return providers.SignInCredential{}, err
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

func (p *Provider) RenewAccount(ctx context.Context, credBytes []byte) (providers.SignInCredential, error) {
	before, err := parseSession(credBytes)
	if err != nil {
		return providers.SignInCredential{}, err
	}
	tokens, err := p.tokenCall(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {before.ClientID},
		"refresh_token": {before.RefreshToken},
		"resource":      {oauthResource},
	}, true)
	if err != nil {
		return providers.SignInCredential{}, err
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
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for attempt := 0; ; attempt++ {
		err := p.revoke(ctx, form)
		var failure *providers.ProviderError
		if attempt >= 2 || !errors.As(err, &failure) || !failure.Retryable {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond << attempt):
		}
	}
}

func (p *Provider) revoke(ctx context.Context, form url.Values) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.issuer+"/api/accounts/oauth/revoke", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return &providers.ProviderError{Kind: protocol.FailureNetwork, Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return &providers.ProviderError{
			Kind:      protocol.FailureOther,
			Message:   fmt.Sprintf("ChatGPT answered %d when ending sign-in", resp.StatusCode),
			Retryable: resp.StatusCode >= 500,
		}
	}
	return nil
}

func (p *Provider) Generate(ctx context.Context, req providers.GenerateRequest) (providers.GenerateResult, error) {
	if req.ReasoningMode != "" {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "ChatGPT does not support persistent reasoning"}
	}
	if req.CacheRetention != "" {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "ChatGPT cannot be asked how long to keep its cache"}
	}
	start := p.now()
	m, ok := description.Model(req.Model)
	if !ok {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: fmt.Sprintf("%q is not one of ChatGPT's models", req.Model)}
	}
	model := m.ID

	// ChatGPT plan preview constraints: stream:true, store:false, no max_output_tokens/metadata/temperature.
	// A plan's calls take neither a compaction_trigger item nor a configuration_update: its
	// conversations are compacted on the server, at the least threshold, when asked.
	input, err := openai.BuildInput(req, m, true)
	if err != nil {
		return providers.GenerateResult{}, err
	}
	payload := map[string]any{
		"model":  model,
		"input":  input,
		"stream": true,
	}
	for k, v := range openai.ReasoningOptions(req, m) {
		payload[k] = v
	}
	if req.Compact {
		payload["context_management"] = openai.ThresholdCompaction()
	}

	if len(req.Tools) > 0 {
		// A plan takes the current function set in the developer prefix on every call.
		payload["input"] = append([]map[string]any{openai.AdditionalTools(req.Tools)}, input...)
	}
	if req.WebSearch {
		payload["tools"] = []map[string]any{{"type": "web_search", "external_web_access": true}}
	}

	apiBase := p.apiBaseURL
	if req.BaseURL != "" {
		apiBase = strings.TrimRight(req.BaseURL, "/")
	}
	headers := map[string]string{
		"Accept":        "text/event-stream",
		"Authorization": "Bearer " + req.Credential.Expose(),
	}
	// Without it, a plan keeps nothing of a conversation for its next call, whatever its
	// prompt_cache_key.
	if req.SessionID != "" {
		headers["session-id"] = req.SessionID
	}
	answer, err := httpcall.Post(ctx, p.callClient, httpcall.Request{
		Label:    profile.Label,
		URL:      apiBase + "/v1/responses",
		Headers:  headers,
		Body:     payload,
		Streamed: true,
	})
	if err != nil {
		return providers.GenerateResult{}, err
	}
	if !answer.OK() {
		return providers.GenerateResult{}, responses.HTTPFailure(profile, answer)
	}
	// It answers as a stream of events; a server that answers as JSON is read as JSON.
	var body any
	text := bytes.TrimSpace(bytes.TrimPrefix(answer.Text, []byte("\uFEFF")))
	if strings.Contains(strings.ToLower(answer.Header.Get("Content-Type")), "text/event-stream") || bytes.HasPrefix(text, []byte("event:")) || bytes.HasPrefix(text, []byte("data:")) || bytes.HasPrefix(text, []byte(":")) {
		assembled, err := responses.Assemble(profile, text)
		if err != nil {
			return providers.GenerateResult{}, err
		}
		body = assembled
	} else {
		body = answer.JSON()
	}
	result, err := responses.ReadAnswer(profile, model, body)
	if err != nil {
		return providers.GenerateResult{}, err
	}
	result.Usage.DurationMs = p.now().Sub(start).Milliseconds()
	return result, nil
}

// profile is how ChatGPT's responses are read: as OpenAI's, at OpenAI's standard prices, with
// the plan's own failures.
var profile = responses.Profile{
	ID:             "chatgpt",
	Label:          "ChatGPT",
	Format:         apiFormat,
	Pricing:        pricing.ByModel(description.Models),
	SearchPrice:    webSearchPrice,
	HasSearchPrice: true,
	Classify: func(f responses.Failure, message string) *providers.ProviderError {
		code := f.Code
		if code == "" {
			code = f.Type
		}
		if failure := classifyPlanCode(code, f.Message); failure != nil {
			return failure
		}
		if failure := classifyUsedUp(code, f.ResetsAt); failure != nil {
			return failure
		}
		return openai.TooLong(f, message)
	},
}

var openaiCodec openai.Provider

func (p *Provider) Read(msg protocol.AssistantMessage) protocol.AssistantView {
	return openaiCodec.Read(msg)
}

func (p *Provider) Encode(view protocol.AssistantView, model string) protocol.AssistantMessage {
	encoded := openaiCodec.Encode(view, model)
	encoded.Provider = "chatgpt"
	return encoded
}

func (p *Provider) WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage {
	return openaiCodec.WithoutReasoning(msg)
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
		return nil, &providers.ProviderError{Kind: protocol.FailureNetwork, Message: "ChatGPT's sign-in could not be reached: " + err.Error(), Retryable: true}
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
		return nil, &providers.ProviderError{
			Kind:    protocol.FailureAuth,
			Message: "The ChatGPT sign-in has ended: sign the account in again",
		}
	}
	if !isRefresh && errCode == "invalid_grant" {
		return nil, &providers.ProviderError{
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
	return nil, &providers.ProviderError{Kind: kind, Message: msg, Retryable: resp.StatusCode >= 500}
}

func (p *Provider) verifyIDToken(ctx context.Context, token, clientID, nonce string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT returned a malformed ID token"}
	}
	header, err := decodeJWTPart(parts[0])
	if err != nil {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT returned an unreadable ID token header"}
	}
	claims, err := decodeJWTPart(parts[1])
	if err != nil {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT returned unreadable ID token claims"}
	}
	if alg, _ := header["alg"].(string); alg != "RS256" {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token must be signed with RS256"}
	}
	kid, _ := header["kid"].(string)
	pubKey, err := p.fetchJWKSKey(ctx, kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token signature encoding invalid"}
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, digest[:], sig); err != nil {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token signature verification failed"}
	}

	if iss, _ := claims["iss"].(string); iss != p.issuer {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token issuer mismatch"}
	}
	if !audienceMatches(claims["aud"], clientID) {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token audience mismatch"}
	}
	exp, ok := claims["exp"].(float64)
	if !ok || int64(exp)+clockSkewSeconds < p.now().Unix() {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token has expired"}
	}
	if gotNonce, _ := claims["nonce"].(string); gotNonce != nonce {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token nonce mismatch"}
	}
	if sub, _ := claims["sub"].(string); sub == "" {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token has no subject"}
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
		return nil, &providers.ProviderError{Kind: protocol.FailureNetwork, Message: "ChatGPT signing keys unreachable: " + err.Error(), Retryable: true}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &providers.ProviderError{Kind: protocol.FailureNetwork, Message: fmt.Sprintf("ChatGPT JWKS returned %d", resp.StatusCode), Retryable: true}
	}
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&jwks); err != nil {
		return nil, &providers.ProviderError{Kind: protocol.FailureOther, Message: "invalid ChatGPT JWKS JSON"}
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
		if err != nil || len(eBytes) == 0 || len(eBytes) > 4 {
			continue
		}
		eInt := 0
		for _, b := range eBytes {
			eInt = (eInt << 8) | int(b)
		}
		if eInt < 2 {
			continue
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: eInt}, nil
	}
	return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "ChatGPT ID token signed with unpublished key"}
}

func (p *Provider) buildCredential(tokens map[string]any, sess chatGPTSession) (providers.SignInCredential, error) {
	accessToken, _ := tokens["access_token"].(string)
	if accessToken == "" {
		return providers.SignInCredential{}, &providers.ProviderError{Kind: protocol.FailureOther, Message: "ChatGPT returned no access token"}
	}
	expiresSec := int64(3600)
	if f, ok := tokens["expires_in"].(float64); ok && f > 0 {
		expiresSec = int64(f)
	}
	sessRaw, err := json.Marshal(sess)
	if err != nil {
		return providers.SignInCredential{}, err
	}
	env := providers.AccessTokenEnvelope{
		AccessToken: accessToken,
		ExpiresAt:   p.now().Add(time.Duration(expiresSec) * time.Second).UnixMilli(),
		Session:     sessRaw,
	}
	payload, err := json.Marshal(env)
	if err != nil {
		return providers.SignInCredential{}, err
	}
	return providers.SignInCredential{
		Kind:    protocol.CredentialAccessToken,
		Payload: payload,
		Email:   sess.Email,
	}, nil
}

func parseSession(raw []byte) (*chatGPTSession, error) {
	var env providers.AccessTokenEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "This is not a valid ChatGPT sign-in: sign in again"}
	}
	var sess chatGPTSession
	if len(env.Session) == 0 || json.Unmarshal(env.Session, &sess) != nil || sess.ClientID == "" || sess.RefreshToken == "" {
		return nil, &providers.ProviderError{Kind: protocol.FailureAuth, Message: "This is not a valid ChatGPT sign-in: sign in again"}
	}
	return &sess, nil
}

func classifyPlanCode(code, message string) *providers.ProviderError {
	switch code {
	case "subscription_sharing_usage_limit_exceeded":
		return &providers.ProviderError{
			Kind:    protocol.FailureRateLimit,
			Message: "The ChatGPT plan's limit for Acentric is reached: see https://chatgpt.com/settings/usage",
		}
	case "subscription_sharing_user_not_eligible":
		return &providers.ProviderError{
			Kind:    protocol.FailureRateLimit,
			Message: "This ChatGPT account or workspace may not use its plan in Acentric",
		}
	case "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
		return &providers.ProviderError{Kind: protocol.FailureOverloaded, Message: nonEmpty(message, code), Retryable: true}
	case "subscription_sharing_unsupported_capability", "subscription_sharing_route_not_supported":
		return &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: nonEmpty(message, code)}
	case "subscription_sharing_invalid_user", "chatpass_v2_scope_not_authorized", "chatpass_v2_invalid_authorization_context":
		return &providers.ProviderError{Kind: protocol.FailureAuth, Message: nonEmpty(message, code)}
	default:
		return nil
	}
}

// classifyUsedUp reads a plan whose limit is used up, as ChatGPT's Codex backend says it: 429
// `usage_limit_reached` with when it resets. It is not tried again before then.
func classifyUsedUp(code string, resetsAt int64) *providers.ProviderError {
	switch code {
	case "usage_limit_reached":
		msg := "The ChatGPT plan's usage limit is reached"
		if resetsAt > 0 {
			msg += ": it resets at " + time.Unix(resetsAt, 0).UTC().Format("2006-01-02 15:04 UTC")
		}
		return &providers.ProviderError{Kind: protocol.FailureRateLimit, Message: msg}
	case "usage_not_included":
		return &providers.ProviderError{Kind: protocol.FailureRateLimit, Message: "This ChatGPT plan does not include it"}
	default:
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
