// Package fake provides deterministic, programmable ModelProvider implementations
// for black-box conformance suites (covering both api_key and sign_in providers).
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
	"github.com/acentricai/acentric-runtime/internal/provider/anthropic"
)

// Provider is a programmable ModelProvider for deterministic conformance tests.
type Provider struct {
	spec protocol.Provider
	now  func() time.Time

	mu          sync.Mutex
	validKeys   map[string]bool // if non-empty, only keys in map pass VerifyAPIKey
	validCode   string
	signInEmail string
	verifyCalls int
	abandoned   []string
	ended       int
	scripted    []scriptedStep
	requests    []core.GenerateRequest
	onGenerate  func(ctx context.Context, req core.GenerateRequest) (core.GenerateResult, error)
	rules       provider.Rules
}

type scriptedStep struct {
	res *core.GenerateResult
	err error
}

var _ core.ModelProvider = (*Provider)(nil)

// NewAPIKeyProvider creates a deterministic metered api_key provider.
func NewAPIKeyProvider(id string, customBaseURL bool, now func() time.Time) *Provider {
	if now == nil {
		now = time.Now
	}
	return &Provider{
		spec: protocol.Provider{
			ID:      id,
			Name:    "Fake " + id,
			Auth:    protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey, CustomBaseURL: customBaseURL},
			Billing: protocol.BillingMetered,
			Capabilities: protocol.ProviderCapabilities{
				WebSearch:  false,
				Images:     true,
				Files:      false,
				Compaction: protocol.CompactionSummary,
			},
			Models: []protocol.ProviderModel{
				{ID: id + "-default", Name: "Fake Default", ContextWindow: 128_000, MaxOutputTokens: 16_384, Input: []string{"text", "image"}, Price: fakePrices[id]},
			},
		},
		rules:     fakeRules(true),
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
		spec: protocol.Provider{
			ID:      id,
			Name:    "Fake Plan " + id,
			Auth:    protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn, Flow: flow},
			Billing: protocol.BillingMetered,
			Capabilities: protocol.ProviderCapabilities{
				WebSearch:  true,
				Images:     true,
				Files:      true,
				Compaction: protocol.CompactionAll,
			},
			Models: []protocol.ProviderModel{
				{ID: id + "-plan", Name: "Fake Plan Model", ContextWindow: 128_000, MaxOutputTokens: 16_384, Input: []string{"text", "image", "file"}},
			},
		},
		rules:       fakeRules(false),
		now:         now,
		validCode:   "good-code-123",
		signInEmail: "plan-user@example.com",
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

// SetCompaction changes how the provider says it compacts a conversation ("older", "all",
// "inside" or "summary"). Its native compaction keeps the answer's "compaction" items.
func (p *Provider) SetCompaction(mode protocol.CompactionMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.spec.Capabilities.Compaction = mode
}

// SetBindsReasoning changes whether the provider's models tie their reasoning to what came
// before it.
func (p *Provider) SetBindsReasoning(binds bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rules.Other.Reasoning.BoundTo = nil
	if binds {
		p.rules.Other.Reasoning.BoundTo = provider.BoundToAll
	}
}

// SetToolsInPlace sets whether the provider's models are given tools in their conversation, by
// a message of its own, keeping their reasoning.
func (p *Provider) SetToolsInPlace(inPlace bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rules.Other.Reasoning.ToolsInPlace = inPlace
}

// ToolsChange is the fake's message that gives a model tools: the names of those it gives.
func (p *Provider) ToolsChange(_ string, tools []core.ToolSpec) map[string]any {
	names := make([]any, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return map[string]any{"type": "additional_tools", "tools": names}
}

// SetMaxInput sets the most tokens the provider's models read; zero is their whole window.
func (p *Provider) SetMaxInput(tokens int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rules.Other.MaxInput = tokens
}

// SetModelInput sets what the provider's catalog says one of its models takes.
func (p *Provider) SetModelInput(model string, input []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	models := make([]protocol.ProviderModel, len(p.spec.Models))
	copy(models, p.spec.Models)
	for i := range models {
		if models[i].ID == model {
			models[i].Input = input
		}
	}
	p.spec.Models = models
}

// Rules is what the fake is declared to do: its models bind their reasoning to everything
// unless told otherwise, it takes Anthropic's tool call IDs, and its compaction blocks are read
// as Anthropic's are.
func (p *Provider) Rules() provider.Rules {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rules
}

func fakeRules(chargedPerToken bool) provider.Rules {
	return provider.Rules{
		Format:          "fake-v1",
		CallIDs:         provider.AnyCallID,
		ChargedPerToken: chargedPerToken,
		RenewBefore:     time.Minute,
		Compaction:      provider.CompactionRules{Summary: anthropic.CompactionSummary, KeptAtTurnChange: true},
		Other: provider.ModelRules{
			Levels: provider.Each(),
			Reasoning: provider.ReasoningRules{
				Kept:       true,
				BoundTo:    provider.BoundToAll,
				OnMismatch: provider.MismatchRefused,
			},
		},
	}
}

// fakePrices are the fakes' models' prices, a million tokens: "fake" and "fake-alt" are priced,
// the others are not.
var fakePrices = map[string]*protocol.ModelPrice{
	"fake":     {Prices: protocol.Prices{Input: 1, Output: 2}},
	"fake-alt": {Prices: protocol.Prices{Input: 2, Output: 4}},
}

// priced is a result with its cost, where it has none and its model has a price: its uncached
// input and its output at the model's prices.
func (p *Provider) priced(res core.GenerateResult, model string) core.GenerateResult {
	if res.Usage.Cost != nil {
		return res
	}
	for _, m := range p.spec.Models {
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
func (p *Provider) EnqueueResult(res core.GenerateResult) {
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
func (p *Provider) SetGenerateHook(fn func(ctx context.Context, req core.GenerateRequest) (core.GenerateResult, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onGenerate = fn
}

// Requests returns a snapshot of all GenerateRequests received by this provider.
func (p *Provider) Requests() []core.GenerateRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]core.GenerateRequest, len(p.requests))
	copy(out, p.requests)
	return out
}

// ResetRequests clears recorded GenerateRequests.
func (p *Provider) ResetRequests() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = nil
}

func (p *Provider) Spec() protocol.Provider {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.spec
}

func (p *Provider) VerifyAPIKey(_ context.Context, apiKey protocol.Secret, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verifyCalls++
	raw := apiKey.Expose()
	if raw == "unavailable-key" {
		return &core.ProviderError{Kind: protocol.FailureNetwork, Message: "upstream unreachable", Retryable: true}
	}
	if !p.validKeys[raw] {
		return &core.ProviderError{Kind: protocol.FailureAuth, Message: "invalid api key"}
	}
	return nil
}

func (p *Provider) StartSignIn(_ context.Context) (core.PendingSignInData, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.spec.Auth.Type != protocol.ProviderAuthSignIn {
		return core.PendingSignInData{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "not a sign_in provider"}
	}
	state := fmt.Sprintf("state_%d", p.now().UnixNano())
	var userCode *string
	if p.spec.Auth.Flow == protocol.SignInFlowDeviceCode {
		uc := "ABCD-1234"
		userCode = &uc
	}
	return core.PendingSignInData{
		Flow:      p.spec.Auth.Flow,
		URL:       "https://auth.fake.example/authorize?state=" + state,
		UserCode:  userCode,
		ExpiresAt: p.now().Add(10 * time.Minute).UnixMilli(),
		State:     state,
	}, nil
}

func (p *Provider) CompleteSignIn(_ context.Context, state string, req protocol.CompleteSignInRequest) (core.SignInCredential, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.Code != p.validCode {
		return core.SignInCredential{}, &core.ProviderError{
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
	return core.SignInCredential{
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

func (p *Provider) Generate(ctx context.Context, req core.GenerateRequest) (core.GenerateResult, error) {
	if req.Model == "" {
		return core.GenerateResult{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "a call has to name its model"}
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
			return core.GenerateResult{}, step.err
		}
		return p.priced(*step.res, model), nil
	}
	return p.priced(core.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: p.spec.ID,
			API:      "fake-v1",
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
		Provider: p.spec.ID,
		API:      "fake-v1",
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
