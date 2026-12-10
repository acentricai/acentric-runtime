// Package fake provides deterministic, programmable ModelProvider implementations
// for black-box conformance suites (covering both api_key and sign_in providers).
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/anthropic"
)

// Provider is a programmable ModelProvider for deterministic conformance tests.
type Provider struct {
	desc protocol.Provider
	now  func() time.Time

	mu          sync.Mutex
	validKeys   map[string]bool // if non-empty, only keys in map pass VerifyAPIKey
	validCode   string
	signInEmail string
	verifyCalls int
	abandoned   []string
	ended       int
	scripted    []scriptedStep
	requests    []providers.GenerateRequest
	onGenerate  func(ctx context.Context, req providers.GenerateRequest) (providers.GenerateResult, error)
}

type scriptedStep struct {
	res *providers.GenerateResult
	err error
}

var _ providers.ModelProvider = (*Provider)(nil)

// NewAPIKeyProvider creates a deterministic api_key provider, charged by the token.
func NewAPIKeyProvider(id string, customBaseURL bool, now func() time.Time) *Provider {
	if now == nil {
		now = time.Now
	}
	return &Provider{
		desc: description(protocol.Provider{
			ID:         id,
			Name:       "Fake " + id,
			Auth:       protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey, CustomBaseURL: customBaseURL},
			Compaction: protocol.ProviderCompaction{Mode: protocol.CompactionSummary, Readable: true, KeptAtTurnChange: true},
		}, model(id+"-default", "Fake Default", fakePrices[id], protocol.InputImage)),
		now:       now,
		validKeys: map[string]bool{"valid-key": true, "valid-key-2": true},
	}
}

// NewSignInProvider creates a deterministic plan provider supporting interactive sign-ins.
func NewSignInProvider(id string, flow protocol.SignInFlow, now func() time.Time) *Provider {
	if now == nil {
		now = time.Now
	}
	return &Provider{
		desc: description(protocol.Provider{
			ID:         id,
			Name:       "Fake Plan " + id,
			Auth:       protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn, Flow: flow},
			Plan:       true,
			WebSearch:  true,
			Compaction: protocol.ProviderCompaction{Mode: protocol.CompactionAll, Readable: true, KeptAtTurnChange: true},
		}, model(id+"-plan", "Fake Plan Model", nil, protocol.InputImage, protocol.InputFile)),
		now:         now,
		validCode:   "good-code-123",
		signInEmail: "plan-user@example.com",
	}
}

// description is a fake's: it takes Anthropic's tool call IDs, its compaction blocks are read as
// Anthropic's are, and its access tokens are renewed a minute before they end.
func description(p protocol.Provider, models ...protocol.ProviderModel) protocol.Provider {
	p.Format = "fake-v1"
	p.RenewBefore = time.Minute.Milliseconds()
	p.Models = models
	return p
}

// model is a fake's model: its reasoning is tied to everything, and refused after a change,
// unless told otherwise.
func model(id, name string, price *protocol.ModelPrice, takes ...protocol.InputKind) protocol.ProviderModel {
	return protocol.ProviderModel{
		ID: id, Name: name,
		ContextWindow: 128_000, MaxOutput: 16_384,
		Input:  append([]protocol.InputKind{protocol.InputText}, takes...),
		Price:  price,
		Levels: protocol.EachLevel(),
		Reasoning: protocol.ModelReasoning{
			Kept:       true,
			BoundTo:    protocol.BoundToAll,
			OnMismatch: protocol.MismatchRefused,
		},
	}
}

// VerifyCalls returns how many times VerifyAPIKey was invoked.
func (p *Provider) VerifyCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.verifyCalls
}

// AbandonedCount returns how many pending sign-ins were abandoned.
func (p *Provider) AbandonedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.abandoned)
}

// EndedCount returns how many sign-in accounts had EndAccount invoked on deletion.
func (p *Provider) EndedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ended
}

// SetCompaction changes how the provider compacts a conversation. Its own compaction keeps the
// answer's "compaction" items.
func (p *Provider) SetCompaction(mode protocol.CompactionMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.desc.Compaction.Mode = mode
}

// eachModel changes each of the provider's models.
func (p *Provider) eachModel(change func(m *protocol.ProviderModel)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	models := slices.Clone(p.desc.Models)
	for i := range models {
		change(&models[i])
	}
	p.desc.Models = models
}

// SetBindsReasoning changes whether the provider's models tie their reasoning to what came
// before it.
func (p *Provider) SetBindsReasoning(binds bool) {
	p.eachModel(func(m *protocol.ProviderModel) {
		m.Reasoning.BoundTo = nil
		if binds {
			m.Reasoning.BoundTo = protocol.BoundToAll
		}
	})
}

// SetToolsInPlace sets whether the provider's models are given tools in their conversation, by
// a message of its own, keeping their reasoning.
func (p *Provider) SetToolsInPlace(inPlace bool) {
	p.eachModel(func(m *protocol.ProviderModel) { m.Reasoning.ToolsInPlace = inPlace })
}

// ToolsChange is the fake's message that gives a model tools: the names of those it gives.
func (p *Provider) ToolsChange(_ string, tools []providers.ToolSpec) map[string]any {
	names := make([]any, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return map[string]any{"type": "additional_tools", "tools": names}
}

// SetMaxInput sets the most tokens the provider's models read; zero is their whole window.
func (p *Provider) SetMaxInput(tokens int) {
	p.eachModel(func(m *protocol.ProviderModel) { m.MaxInput = tokens })
}

// SetModelInput sets what one of the provider's models takes.
func (p *Provider) SetModelInput(model string, input []protocol.InputKind) {
	p.eachModel(func(m *protocol.ProviderModel) {
		if m.ID == model {
			m.Input = input
		}
	})
}

// Describe is the fake, as it is now set.
func (p *Provider) Describe() protocol.Provider {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.desc
}

// Summary is the text of a compaction block, read as Anthropic's are.
func (p *Provider) Summary(msg protocol.AssistantMessage) (string, bool) {
	return anthropic.CompactionSummary(msg.Content)
}

// fakePrices are the fakes' models' prices, a million tokens: "fake" and "fake-alt" are priced,
// the others are not.
var fakePrices = map[string]*protocol.ModelPrice{
	"fake":     {Prices: protocol.Prices{Input: 1, Output: 2}},
	"fake-alt": {Prices: protocol.Prices{Input: 2, Output: 4}},
}

// priced is a result with its cost, where it has none and its model has a price: its uncached
// input and its output at the model's prices.
func (p *Provider) priced(res providers.GenerateResult, model string) providers.GenerateResult {
	if res.Usage.Cost != nil {
		return res
	}
	for _, m := range p.desc.Models {
		if m.ID == model && m.Price != nil {
			usd := float64(res.Usage.Input)/1_000_000*m.Price.Input + float64(res.Usage.Output)/1_000_000*m.Price.Output
			res.Usage.Cost = &protocol.Cost{USD: usd, Source: protocol.CostEstimated}
		}
	}
	return res
}

// Compacted keeps the one "compaction" item of an answer to a compaction request.
func (p *Provider) Compacted(msg protocol.AssistantMessage) (protocol.AssistantMessage, bool) {
	var items []map[string]any
	for _, block := range msg.Content {
		if block["type"] == "compaction" {
			items = append(items, block)
		}
	}
	if len(items) != 1 {
		return protocol.AssistantMessage{}, false
	}
	msg.Content = items
	return msg, true
}

// EnqueueResult appends a scripted response to be returned by Generate.
func (p *Provider) EnqueueResult(res providers.GenerateResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := res
	p.scripted = append(p.scripted, scriptedStep{res: &cp})
}

// EnqueueError appends a scripted error to be returned by Generate.
func (p *Provider) EnqueueError(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scripted = append(p.scripted, scriptedStep{err: err})
}

// SetGenerateHook installs a custom Generate handler (e.g. for blocking/interrupt tests).
func (p *Provider) SetGenerateHook(fn func(ctx context.Context, req providers.GenerateRequest) (providers.GenerateResult, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onGenerate = fn
}

// Requests returns a snapshot of all GenerateRequests received by this provider.
func (p *Provider) Requests() []providers.GenerateRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]providers.GenerateRequest, len(p.requests))
	copy(out, p.requests)
	return out
}

// ResetRequests clears recorded GenerateRequests.
func (p *Provider) ResetRequests() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = nil
}

func (p *Provider) VerifyAPIKey(_ context.Context, apiKey protocol.Secret, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verifyCalls++
	raw := apiKey.Expose()
	if raw == "unavailable-key" {
		return &providers.ProviderError{Kind: protocol.FailureNetwork, Message: "upstream unreachable", Retryable: true}
	}
	if !p.validKeys[raw] {
		return &providers.ProviderError{Kind: protocol.FailureAuth, Message: "invalid api key"}
	}
	return nil
}

func (p *Provider) StartSignIn(_ context.Context) (providers.PendingSignInData, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.desc.Auth.Type != protocol.ProviderAuthSignIn {
		return providers.PendingSignInData{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "not a sign_in provider"}
	}
	state := fmt.Sprintf("state_%d", p.now().UnixNano())
	var userCode *string
	if p.desc.Auth.Flow == protocol.SignInFlowDeviceCode {
		uc := "ABCD-1234"
		userCode = &uc
	}
	return providers.PendingSignInData{
		Flow:      p.desc.Auth.Flow,
		URL:       "https://auth.fake.example/authorize?state=" + state,
		UserCode:  userCode,
		ExpiresAt: p.now().Add(10 * time.Minute).UnixMilli(),
		State:     state,
	}, nil
}

func (p *Provider) CompleteSignIn(_ context.Context, state string, req protocol.CompleteSignInRequest) (providers.SignInCredential, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.Code != p.validCode {
		return providers.SignInCredential{}, &providers.ProviderError{
			Kind:        protocol.FailureAuth,
			Message:     "invalid verification code, please retry",
			Recoverable: true,
		}
	}
	email := p.signInEmail
	payload, _ := json.Marshal(map[string]string{
		"accessToken": "tok_" + state,
		"email":       email,
	})
	return providers.SignInCredential{
		Kind:    protocol.CredentialAccessToken,
		Payload: payload,
		Email:   &email,
	}, nil
}

func (p *Provider) AbandonSignIn(_ context.Context, state string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.abandoned = append(p.abandoned, state)
	return nil
}

func (p *Provider) EndAccount(_ context.Context, _ []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ended++
	return nil
}

func (p *Provider) Generate(ctx context.Context, req providers.GenerateRequest) (providers.GenerateResult, error) {
	if req.Model == "" {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "a call has to name its model"}
	}
	p.mu.Lock()
	p.requests = append(p.requests, req)
	hook := p.onGenerate
	var step *scriptedStep
	if len(p.scripted) > 0 {
		s := p.scripted[0]
		p.scripted = p.scripted[1:]
		step = &s
	}
	p.mu.Unlock()

	model := req.Model
	if hook != nil {
		res, err := hook(ctx, req)
		return p.priced(res, model), err
	}
	if step != nil {
		if step.err != nil {
			return providers.GenerateResult{}, step.err
		}
		return p.priced(*step.res, model), nil
	}
	return p.priced(providers.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: p.desc.ID,
			Format:   "fake-v1",
			Model:    model,
			Content: []map[string]any{
				{"type": "reasoning", "text": "thinking with effort=" + string(req.Reasoning)},
				{"type": "text", "text": "fake reply"},
			},
		},
		Usage: protocol.Usage{
			TotalInput: 10, Input: 10, Output: 5, DurationMs: 1,
		},
	}, model), nil
}

func (p *Provider) Read(msg protocol.AssistantMessage) protocol.AssistantView {
	var textParts, reasonParts []string
	var calls []protocol.ToolCall
	for _, block := range msg.Content {
		switch block["type"] {
		case "text":
			if s, _ := block["text"].(string); s != "" {
				textParts = append(textParts, s)
			}
		case "reasoning":
			if s, _ := block["text"].(string); s != "" {
				reasonParts = append(reasonParts, s)
			}
		case "tool_call":
			id, _ := block["id"].(string)
			name, _ := block["name"].(string)
			raw, _ := json.Marshal(block["arguments"])
			calls = append(calls, protocol.ToolCall{ID: id, Name: name, Arguments: raw})
		}
	}
	return protocol.AssistantView{
		Text:      strings.Join(textParts, "\n"),
		Reasoning: strings.Join(reasonParts, "\n"),
		ToolCalls: calls,
	}
}

func (p *Provider) Encode(view protocol.AssistantView, model string) protocol.AssistantMessage {
	var content []map[string]any
	if view.Text != "" {
		content = append(content, map[string]any{"type": "text", "text": view.Text})
	}
	for _, tc := range view.ToolCalls {
		var args any = map[string]any{}
		if len(tc.Arguments) > 0 {
			_ = json.Unmarshal(tc.Arguments, &args)
		}
		content = append(content, map[string]any{
			"type":      "tool_call",
			"id":        tc.ID,
			"name":      tc.Name,
			"arguments": args,
		})
	}
	return protocol.AssistantMessage{
		Role:     "assistant",
		Provider: p.desc.ID,
		Format:   "fake-v1",
		Model:    model,
		Content:  content,
	}
}

func (p *Provider) WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage {
	filtered := make([]map[string]any, 0, len(msg.Content))
	for _, block := range msg.Content {
		if block["type"] == "reasoning" {
			continue
		}
		filtered = append(filtered, block)
	}
	msg.Content = filtered
	return msg
}
