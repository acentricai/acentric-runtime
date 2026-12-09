// Package openai implements the OpenAI Responses API ModelProvider.
package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
	"github.com/acentricai/acentric-runtime/internal/provider/httpcall"
	"github.com/acentricai/acentric-runtime/internal/provider/pricing"
	"github.com/acentricai/acentric-runtime/internal/provider/responses"
)

const (
	defaultBaseURL = "https://api.openai.com"
	apiFormat      = "openai-responses"
	webSearchPrice = 0.01
	label          = "OpenAI"
)

// CatalogModels returns OpenAI's canonical model catalog (shared with the ChatGPT plan provider).
//
// From GPT-6.2 a model's reasoning is tied to what came before it: OpenAI throws away, without
// an error, the reasoning from before a change. Each model's long-context price is for the
// whole request once the prompt is over 272,000 tokens.
func CatalogModels() []protocol.ProviderModel {
	models := []protocol.ProviderModel{
		{
			ID: "gpt-6.2-astra", Name: "GPT-6.2 Astra",
			ContextWindow: 1_050_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"},
			Price: price(prices(8, 40, 0.4), prices(16, 60, 0.8), fastTiers),
		},
		{
			ID: "gpt-6.2-sol", Name: "GPT-6.2 Sol",
			ContextWindow: 1_050_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"},
			Price: price(prices(2, 10, 0.1), prices(4, 15, 0.2), fastTiers),
		},
		{
			ID: "gpt-6.1-terra", Name: "GPT-6.1 Terra",
			ContextWindow: 1_050_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"},
			Price: price(prices(1, 5, 0.05), prices(2, 7.5, 0.1), flexTiers),
		},
		{
			ID: "gpt-6-luna", Name: "GPT-6 Luna",
			ContextWindow: 1_050_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"},
			Price: price(prices(0.1, 0.5, 0.01), prices(0.2, 0.75, 0.02), flexTiers),
		},
	}
	return models
}

// price is a model's price: dearer for the whole of a call once its prompt is over 272,000
// tokens, and multiplied by the tier that served it.
func price(base, high protocol.Prices, tiers []protocol.PriceMultiplier) *protocol.ModelPrice {
	return &protocol.ModelPrice{Prices: base, LongContext: []protocol.LongContextPrice{{Over: 272_000, Prices: high}}, Multipliers: tiers}
}

// retentions are how long OpenAI keeps a cache entry, `30m` unless a call asks for `12h`, and
// what writing one costs: 1.25 and 2.5 times the input price.
var retentions = []pricing.Retention{{Name: "30m", TTL: 30 * time.Minute, OfInput: 1.25}, {Name: "12h", TTL: 12 * time.Hour, OfInput: 2.5}}

// prices are a model's prices from its input, output and cache read prices.
func prices(input, output, read float64) protocol.Prices {
	return protocol.Prices{Input: input, Output: output, CacheRead: pricing.FloatPtr(read), CacheWrites: pricing.Writes(input, retentions...)}
}

// The tiers a response's `service_tier` names, and what each multiplies the standard price by.
// A call asked for as priority comes back as "fast". A background answer says "default", and
// not which of its two discounts it had. Astra and Sol take ultrafast, which is three times the
// price until 2027-03-01, Pacific time, and six from then; Terra and Luna take flex, at half.
var (
	standardTiers = []protocol.PriceMultiplier{
		{Field: "service_tier", Value: "default", Times: 1},
		{Field: "service_tier", Value: "priority", Times: 2},
		{Field: "service_tier", Value: "fast", Times: 2},
	}
	fastTiers = append(slices.Clone(standardTiers),
		protocol.PriceMultiplier{Field: "service_tier", Value: "ultrafast", Times: 3},
		protocol.PriceMultiplier{Field: "service_tier", Value: "ultrafast", Times: 6, From: time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC).UnixMilli()},
	)
	flexTiers = append(slices.Clone(standardTiers),
		protocol.PriceMultiplier{Field: "service_tier", Value: "flex", Times: 0.5},
	)
)

// modelPricing is each model's price, from the catalog.
var modelPricing = pricing.ByModel(CatalogModels())

// Provider implements core.ModelProvider for the OpenAI Responses API.
type Provider struct {
	httpClient *http.Client
	models     []protocol.ProviderModel
}

var _ core.ModelProvider = (*Provider)(nil)

// New constructs an OpenAI provider. Pass nil httpClient to use a sensible default.
func New(httpClient *http.Client) *Provider {
	if httpClient == nil {
		httpClient = httpcall.Client()
	}
	return &Provider{
		httpClient: httpClient,
		models:     CatalogModels(),
	}
}

func (p *Provider) Spec() protocol.Provider {
	return protocol.Provider{
		ID:      "openai",
		Name:    "OpenAI",
		Auth:    protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey, CustomBaseURL: true},
		Billing: protocol.BillingMetered,
		Capabilities: protocol.ProviderCapabilities{
			WebSearch:  true,
			Compaction: protocol.CompactionAll,
		},
		Models: p.models,
	}
}

func (p *Provider) VerifyAPIKey(ctx context.Context, apiKey protocol.Secret, baseURL string) error {
	return httpcall.Check(ctx, p.httpClient, label, resolveBase(baseURL, defaultBaseURL)+"/v1/models",
		map[string]string{"Authorization": "Bearer " + apiKey.Expose()})
}

func (p *Provider) StartSignIn(_ context.Context) (core.PendingSignInData, error) {
	return core.PendingSignInData{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "openai uses api_key auth"}
}

func (p *Provider) CompleteSignIn(_ context.Context, _ string, _ protocol.CompleteSignInRequest) (core.SignInCredential, error) {
	return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "openai uses api_key auth"}
}

func (p *Provider) AbandonSignIn(_ context.Context, _ string) error { return nil }
func (p *Provider) EndAccount(_ context.Context, _ []byte) error    { return nil }

func (p *Provider) Generate(ctx context.Context, req core.GenerateRequest) (core.GenerateResult, error) {
	start := time.Now()
	model := req.Model
	if model == "" {
		return core.GenerateResult{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "a call has to name its model"}
	}

	payload := map[string]any{
		"model": model,
		"input": BuildInput(req, false),
	}
	for k, v := range ReasoningOptions(req) {
		payload[k] = v
	}
	if req.MaxTokens > 0 {
		payload["max_output_tokens"] = req.MaxTokens
	}

	tools := functionTools(req.Tools)
	if req.WebSearch {
		// It reaches the web as it is now, not only what was kept of it.
		tools = append(tools, map[string]any{"type": "web_search", "external_web_access": true})
	}
	if len(tools) > 0 {
		payload["tools"] = tools
	}
	if req.CacheRetention != "" {
		i := slices.IndexFunc(p.models, func(m protocol.ProviderModel) bool { return m.ID == model })
		if i < 0 || !hasRetention(p.models[i], req.CacheRetention) {
			return core.GenerateResult{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: fmt.Sprintf("%s has no cache retention %s", model, req.CacheRetention)}
		}
		payload["prompt_cache_options"] = map[string]any{"ttl": req.CacheRetention}
	}
	if req.AllowedTools != nil {
		payload["tool_choice"] = allowedTools(req.AllowedTools, req.WebSearch)
	}

	answer, err := httpcall.Post(ctx, p.httpClient, httpcall.Request{
		Label:   label,
		URL:     resolveBase(req.BaseURL, defaultBaseURL) + "/v1/responses",
		Headers: map[string]string{"Authorization": "Bearer " + req.Credential.Expose()},
		Body:    payload,
	})
	if err != nil {
		return core.GenerateResult{}, err
	}
	if !answer.OK() {
		return core.GenerateResult{}, responses.HTTPFailure(Profile, answer)
	}
	result, err := responses.ReadAnswer(Profile, model, answer.JSON())
	if err != nil {
		return core.GenerateResult{}, err
	}
	result.Usage.DurationMs = time.Since(start).Milliseconds()
	return result, nil
}

// Profile is how OpenAI's responses are read.
var Profile = responses.Profile{
	ID:      "openai",
	Label:   label,
	API:     apiFormat,
	Pricing: modelPricing,
	Served: func(response map[string]any) (map[string]string, time.Time) {
		tier, _ := response["service_tier"].(string)
		var served time.Time
		if at, ok := response["created_at"].(float64); ok && at > 0 {
			served = time.Unix(int64(at), 0)
		}
		return map[string]string{"service_tier": tier}, served
	},
	SearchPrice:    webSearchPrice,
	HasSearchPrice: true,
	Classify:       TooLong,
}

var tooLongMessage = regexp.MustCompile(`(?i)exceeds the context window|maximum context length`)

// TooLong reads a request refused as longer than the model reads, which OpenAI says only in words.
func TooLong(f responses.Failure, message string) *core.ProviderError {
	if f.Status == http.StatusBadRequest && tooLongMessage.MatchString(message) {
		return httpcall.Fail(httpcall.ContextOverflow, message)
	}
	return nil
}

// outputOnlyFields are written on output items, and refused when they are sent back.
var outputOnlyFields = []string{"created_by"}

// compactionTrigger ends the input of a request that asks for the conversation to be
// compacted, not answered.
var compactionTrigger = map[string]any{"type": "compaction_trigger"}

// BuildInput is the Responses input for a step. The instructions go first, as a developer
// message, in place of the instructions field: from GPT-6.2 that field goes after the input,
// where nothing of it is kept for the next call. Stored output items are sent back as they
// came, sealed reasoning and compaction items included. A step that compacts on a key ends
// with the compaction trigger; on a plan (threshold) it does not.
func BuildInput(req core.GenerateRequest, threshold bool) []map[string]any {
	input := make([]map[string]any, 0, len(req.Messages)+2)
	if req.SystemPrompt != "" {
		input = append(input, map[string]any{
			"type": "message", "role": "developer",
			"content": []map[string]any{{"type": "input_text", "text": req.SystemPrompt}},
		})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "user":
			if len(m.Parts) > 0 {
				input = append(input, map[string]any{"role": "user", "content": encodeOpenAIParts(m.Parts)})
			} else {
				input = append(input, map[string]any{"role": "user", "content": m.Text})
			}
		case "tool":
			var out any = m.Text
			if len(m.Parts) > 0 {
				out = encodeOpenAIParts(m.Parts)
			}
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  out,
			})
		case "native":
			// The provider's own item, as it was written, such as a configuration_update.
			input = append(input, m.Native)
		case "assistant":
			if m.Assistant != nil {
				for _, item := range m.Assistant.Content {
					cleaned := make(map[string]any, len(item))
					for k, v := range item {
						if !slices.Contains(outputOnlyFields, k) {
							cleaned[k] = v
						}
					}
					input = append(input, cleaned)
				}
			} else if m.Text != "" {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": []map[string]any{{"type": "output_text", "text": m.Text}},
				})
			}
		}
	}
	if req.Compact && !threshold {
		input = append(input, compactionTrigger)
	}
	return input
}

// ReasoningChange is the item that changes the reasoning level from where it is in the input on
// ([HAR-033]). The request's own level then stays what it was, and what OpenAI keeps of the
// conversation stays good. A plan's calls refuse it, so ChatGPT has none.
func (p *Provider) ReasoningChange(model string, level protocol.Reasoning) map[string]any {
	return map[string]any{
		"type":      "configuration_update",
		"reasoning": map[string]any{"effort": rules.Model(model).Level(level)},
	}
}

var _ core.ReasoningChanger = (*Provider)(nil)

// ToolsChange is the item that gives the model tools from where it is in a conversation on:
// the tools the call was sent with stay as they were, and so does the reasoning bound to them.
func (p *Provider) ToolsChange(_ string, tools []core.ToolSpec) map[string]any {
	return map[string]any{"type": "additional_tools", "role": "developer", "tools": functionTools(tools)}
}

var _ core.ToolsChanger = (*Provider)(nil)

// functionTools are tools as the Responses API takes them.
func functionTools(specs []core.ToolSpec) []map[string]any {
	var tools []map[string]any
	for _, t := range specs {
		tools = append(tools, map[string]any{
			"type":        "function",
			"name":        t.Name,
			"description": t.Description,
			"parameters":  t.Schema,
		})
	}
	return tools
}

// allowedTools is a call's choice of tools that lets the model call only those named, and web
// search where it is on. The tools it was sent with stay as they were.
func allowedTools(names []string, webSearch bool) any {
	allowed := make([]map[string]any, 0, len(names)+1)
	for _, name := range names {
		allowed = append(allowed, map[string]any{"type": "function", "name": name})
	}
	if webSearch {
		allowed = append(allowed, map[string]any{"type": "web_search"})
	}
	if len(allowed) == 0 {
		return "none"
	}
	return map[string]any{"type": "allowed_tools", "mode": "auto", "tools": allowed}
}

// leastCompactThreshold is the least threshold of compaction on the server: any conversation
// worth compacting is over it.
const leastCompactThreshold = 1000

// ReasoningOptions are a request's own fields for its reasoning. Nothing is kept at OpenAI, so
// the reasoning comes back sealed, to be sent again; the reasoning of earlier turns is reasoned
// from too; what a model gives of its reasoning is given in words.
func ReasoningOptions(req core.GenerateRequest) map[string]any {
	opts := map[string]any{
		"store":               false,
		"include":             []string{"reasoning.encrypted_content"},
		"parallel_tool_calls": true,
	}
	if effort := rules.Model(req.Model).Level(req.Reasoning); effort != "" {
		opts["reasoning"] = map[string]any{"effort": effort, "summary": "auto", "context": "all_turns"}
	}
	if req.SessionID != "" {
		opts["prompt_cache_key"] = req.SessionID
	}
	return opts
}

// ThresholdCompaction is what asks a plan's server to compact the input before it answers.
func ThresholdCompaction() []map[string]any {
	return []map[string]any{{"type": "compaction", "compact_threshold": leastCompactThreshold}}
}

// CompactedItems is an answer to a compaction request with only what stands for the
// conversation: its one compaction item. Compacted on a plan's server before it answered (first
// is true), the first item stands for all it was sent, and any after it for that and the
// answer, which is no part of it.
func CompactedItems(msg protocol.AssistantMessage, first bool) (protocol.AssistantMessage, bool) {
	var items []map[string]any
	for _, item := range msg.Content {
		if item["type"] == "compaction" {
			items = append(items, item)
		}
	}
	if len(items) == 0 || (!first && len(items) != 1) {
		return protocol.AssistantMessage{}, false
	}
	msg.Content = items[:1]
	return msg, true
}

// Compacted is the answer to a compaction request with only its one compaction item.
func (p *Provider) Compacted(msg protocol.AssistantMessage) (protocol.AssistantMessage, bool) {
	return CompactedItems(msg, false)
}

func (p *Provider) Read(msg protocol.AssistantMessage) protocol.AssistantView {
	var textParts, reasonParts []string
	var calls []protocol.ToolCall
	for _, item := range msg.Content {
		typ, _ := item["type"].(string)
		switch typ {
		case "message":
			if parts, ok := item["content"].([]any); ok {
				for _, raw := range parts {
					if part, ok := raw.(map[string]any); ok {
						if t, _ := part["text"].(string); t != "" {
							textParts = append(textParts, t)
						}
					}
				}
			}
		case "reasoning":
			if summaries, ok := item["summary"].([]any); ok {
				for _, raw := range summaries {
					if part, ok := raw.(map[string]any); ok {
						if t, _ := part["text"].(string); t != "" {
							reasonParts = append(reasonParts, t)
						}
					}
				}
			}
		case "function_call":
			callID, _ := item["call_id"].(string)
			name, _ := item["name"].(string)
			argsStr, _ := item["arguments"].(string)
			if argsStr == "" {
				argsStr = "{}"
			}
			calls = append(calls, protocol.ToolCall{
				ID:        callID,
				Name:      name,
				Arguments: json.RawMessage(argsStr),
			})
		}
	}
	return protocol.AssistantView{
		Text:      strings.Join(textParts, "\n"),
		Reasoning: strings.Join(reasonParts, "\n"),
		ToolCalls: calls,
	}
}

func (p *Provider) Encode(view protocol.AssistantView, model string) protocol.AssistantMessage {
	var output []map[string]any
	if view.Text != "" {
		output = append(output, map[string]any{
			"type":    "message",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": view.Text}},
		})
	}
	for _, tc := range view.ToolCalls {
		args := "{}"
		if len(tc.Arguments) > 0 {
			args = string(tc.Arguments)
		}
		output = append(output, map[string]any{
			"type":      "function_call",
			"call_id":   tc.ID,
			"name":      tc.Name,
			"arguments": args,
		})
	}
	return protocol.AssistantMessage{
		Role:     "assistant",
		Provider: "openai",
		API:      apiFormat,
		Model:    model,
		Content:  output,
	}
}

func (p *Provider) WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage {
	filtered := make([]map[string]any, 0, len(msg.Content))
	for _, item := range msg.Content {
		if typ, _ := item["type"].(string); typ == "reasoning" {
			continue
		}
		filtered = append(filtered, item)
	}
	msg.Content = filtered
	return msg
}

// hasRetention says a model keeps a cache for the retention a call names.
func hasRetention(m protocol.ProviderModel, name string) bool {
	_, ok := provider.Retention(m, name)
	return ok
}

func resolveBase(custom, fallback string) string {
	if custom != "" {
		return strings.TrimRight(custom, "/")
	}
	return fallback
}

func encodeOpenAIParts(parts []protocol.ContentPart) []map[string]any {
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
				blocks = append(blocks, map[string]any{
					"type":      "input_image",
					"image_url": "data:" + mt + ";base64," + p.Data,
				})
			} else if p.URL != "" {
				blocks = append(blocks, map[string]any{
					"type":      "input_image",
					"image_url": p.URL,
				})
			}
		case "file":
			block := map[string]any{"type": "input_file"}
			switch {
			case p.Data != "":
				mt := p.MediaType
				if mt == "" {
					mt = "application/pdf"
				}
				block["file_data"] = "data:" + mt + ";base64," + p.Data
			case p.URL != "":
				block["file_url"] = p.URL
			default:
				continue
			}
			if p.Filename != "" {
				block["filename"] = p.Filename
			}
			blocks = append(blocks, block)
		}
	}
	return blocks
}
