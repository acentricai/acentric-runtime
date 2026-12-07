// Package openai implements the OpenAI Responses API ModelProvider.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/pricing"
)

const (
	defaultBaseURL = "https://api.openai.com"
	apiFormat      = "openai-responses"
	webSearchPrice = 0.01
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
			Input: []string{"text", "image", "file"}, InputCostPer1M: 8, OutputCostPer1M: 40,
		},
		{
			ID: "gpt-6.2-sol", Name: "GPT-6.2 Sol",
			ContextWindow: 1_050_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"}, InputCostPer1M: 2, OutputCostPer1M: 10,
		},
		{
			ID: "gpt-6.1-terra", Name: "GPT-6.1 Terra",
			ContextWindow: 1_050_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"}, InputCostPer1M: 1, OutputCostPer1M: 5,
		},
		{
			ID: "gpt-6-luna", Name: "GPT-6 Luna",
			ContextWindow: 1_050_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"}, InputCostPer1M: 0.1, OutputCostPer1M: 0.5,
		},
	}
	binds := map[string]bool{"gpt-6.2-astra": true, "gpt-6.2-sol": true, "gpt-6.1-terra": false, "gpt-6-luna": false}
	for i := range models {
		b := binds[models[i].ID]
		models[i].BindsReasoning = &b
		models[i].DearerAbove = 272_000
	}
	return models
}

func longContextPricing(base, high pricing.ModelCost) *pricing.ModelPricing {
	return &pricing.ModelPricing{
		Base: base,
		Tiers: []pricing.Tier{
			{AboveInputTokens: 272_000, Cost: high},
		},
	}
}

// CatalogPricing maps OpenAI model IDs to their tiered pricing schedules.
func CatalogPricing() map[string]*pricing.ModelPricing {
	return modelPricing
}

var modelPricing = map[string]*pricing.ModelPricing{
	"gpt-6.2-astra": longContextPricing(
		pricing.ModelCost{Input: 8, Output: 40, CacheRead: pricing.FloatPtr(0.4), CacheWrite: pricing.FloatPtr(10)},
		pricing.ModelCost{Input: 16, Output: 60, CacheRead: pricing.FloatPtr(0.8), CacheWrite: pricing.FloatPtr(20)},
	),
	"gpt-6.2-sol": longContextPricing(
		pricing.ModelCost{Input: 2, Output: 10, CacheRead: pricing.FloatPtr(0.1), CacheWrite: pricing.FloatPtr(2.5)},
		pricing.ModelCost{Input: 4, Output: 15, CacheRead: pricing.FloatPtr(0.2), CacheWrite: pricing.FloatPtr(5)},
	),
	"gpt-6.1-terra": longContextPricing(
		pricing.ModelCost{Input: 1, Output: 5, CacheRead: pricing.FloatPtr(0.05), CacheWrite: pricing.FloatPtr(1.25)},
		pricing.ModelCost{Input: 2, Output: 7.5, CacheRead: pricing.FloatPtr(0.1), CacheWrite: pricing.FloatPtr(2.5)},
	),
	"gpt-6-luna": longContextPricing(
		pricing.ModelCost{Input: 0.1, Output: 0.5, CacheRead: pricing.FloatPtr(0.01), CacheWrite: pricing.FloatPtr(0.125)},
		pricing.ModelCost{Input: 0.2, Output: 0.75, CacheRead: pricing.FloatPtr(0.02), CacheWrite: pricing.FloatPtr(0.25)},
	),
}

// Provider implements core.ModelProvider for the OpenAI Responses API.
type Provider struct {
	httpClient *http.Client
	models     []protocol.ProviderModel
}

var _ core.ModelProvider = (*Provider)(nil)

// New constructs an OpenAI provider. Pass nil httpClient to use a sensible default.
func New(httpClient *http.Client) *Provider {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Minute}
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
			Images:     true,
			Files:      true,
			Compaction: protocol.CompactionAll,
		},
		DefaultModel: "gpt-6.2-sol",
		Models:       p.models,
		// A model that is not known here is a newer one, and the newer ones all bind it.
		BindsReasoning: true,
	}
}

func (p *Provider) VerifyAPIKey(ctx context.Context, apiKey protocol.Secret, baseURL string) error {
	base := resolveBase(baseURL, defaultBaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/models", nil)
	if err != nil {
		return &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey.Expose())

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return &core.ProviderError{Kind: protocol.FailureNetwork, Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return classifyHTTPError(resp.StatusCode, resp.Header, string(body))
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
		model = p.Spec().DefaultModel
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
		// It reaches the web as it is now, not only what was kept of it.
		tools = append(tools, map[string]any{"type": "web_search", "external_web_access": true})
	}
	if len(tools) > 0 {
		payload["tools"] = tools
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return core.GenerateResult{}, err
	}

	base := resolveBase(req.BaseURL, defaultBaseURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/responses", bytes.NewReader(bodyBytes))
	if err != nil {
		return core.GenerateResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+req.Credential.Expose())

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return core.GenerateResult{}, &core.ProviderError{Kind: protocol.FailureNetwork, Message: err.Error(), Retryable: true}
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return core.GenerateResult{}, &core.ProviderError{Kind: protocol.FailureNetwork, Message: err.Error(), Retryable: true}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return core.GenerateResult{}, classifyHTTPError(resp.StatusCode, resp.Header, string(respBody))
	}

	var parsed struct {
		Model             string `json:"model"`
		ServiceTier       string `json:"service_tier"`
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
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
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return core.GenerateResult{}, fmt.Errorf("decode openai response: %w", err)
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
		DurationMs:  time.Since(start).Milliseconds(),
	}
	if mult, ok := openAIServiceTierMultiplier(parsed.ServiceTier); ok {
		usage.Cost = pricing.Estimate(usage, modelPricing[model], pricing.Options{
			Multiplier:      mult,
			WebSearchUSD:    webSearchPrice,
			HasWebSearchFee: true,
		})
	}

	return core.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: "openai",
			API:      apiFormat,
			Model:    model,
			Content:  parsed.Output,
		},
		Usage:      usage,
		StopReason: StopReasonOf(parsed.Status, parsed.IncompleteDetails != nil && parsed.IncompleteDetails.Reason == "max_output_tokens", parsed.Output),
	}, nil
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
	if effort := mapReasoningEffort(req.Reasoning); effort != "" {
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

// StopReasonOf reads why a response stopped.
func StopReasonOf(status string, outOfTokens bool, output []map[string]any) core.StopReason {
	for _, item := range output {
		if item["type"] != "message" {
			continue
		}
		parts, _ := item["content"].([]any)
		for _, raw := range parts {
			if part, ok := raw.(map[string]any); ok && part["type"] == "refusal" {
				return core.StopRefusal
			}
		}
	}
	if status == "incomplete" && outOfTokens {
		return core.StopLength
	}
	for _, item := range output {
		if item["type"] == "function_call" {
			return core.StopToolUse
		}
	}
	return core.StopEnd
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

func openAIServiceTierMultiplier(tier string) (float64, bool) {
	switch tier {
	case "", "default":
		return 1.0, true
	case "flex":
		return 0.5, true
	default:
		return 0, false
	}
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

func resolveBase(custom, fallback string) string {
	if custom != "" {
		return strings.TrimRight(custom, "/")
	}
	return fallback
}

func classifyHTTPError(status int, headers http.Header, body string) error {
	retryAfterMs := parseRetryAfterMs(headers.Get("Retry-After"))
	msg := strings.TrimSpace(body)
	if msg == "" {
		msg = http.StatusText(status)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &core.ProviderError{Kind: protocol.FailureAuth, Message: msg, Retryable: false}
	case status == http.StatusTooManyRequests:
		return &core.ProviderError{Kind: protocol.FailureRateLimit, Message: msg, Retryable: true, RetryAfterMs: retryAfterMs}
	case status == http.StatusServiceUnavailable || status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		return &core.ProviderError{Kind: protocol.FailureOverloaded, Message: msg, Retryable: true, RetryAfterMs: retryAfterMs}
	case status == http.StatusBadRequest:
		if strings.Contains(strings.ToLower(msg), "context_length") || strings.Contains(strings.ToLower(msg), "maximum context") {
			return &core.ProviderError{Kind: protocol.FailureContextLength, Message: msg, Retryable: false}
		}
		return &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: msg, Retryable: false}
	default:
		return &core.ProviderError{Kind: protocol.FailureOther, Message: msg, Retryable: status >= 500}
	}
}

func parseRetryAfterMs(val string) int64 {
	if val == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil && secs > 0 {
		return secs * 1000
	}
	return 0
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
			if p.Data != "" {
				mt := p.MediaType
				if mt == "" {
					mt = "application/pdf"
				}
				blocks = append(blocks, map[string]any{
					"type":      "input_file",
					"filename":  p.Filename,
					"file_data": "data:" + mt + ";base64," + p.Data,
				})
			}
		}
	}
	return blocks
}
