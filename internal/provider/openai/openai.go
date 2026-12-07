// Package openai implements the OpenAI Responses API ModelProvider.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
func CatalogModels() []protocol.ProviderModel {
	return []protocol.ProviderModel{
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

	input := make([]map[string]any, 0, len(req.Messages))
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
				input = append(input, m.Assistant.Content...)
			} else {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": []map[string]any{{"type": "output_text", "text": m.Text}},
				})
			}
		}
	}

	payload := map[string]any{
		"model": model,
		"input": input,
	}
	if req.SystemPrompt != "" {
		payload["instructions"] = req.SystemPrompt
	}
	if req.MaxTokens > 0 {
		payload["max_output_tokens"] = req.MaxTokens
	}
	if effort := mapReasoningEffort(req.Reasoning); effort != "" {
		payload["reasoning"] = map[string]any{"effort": effort}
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
		tools = append(tools, map[string]any{"type": "web_search_preview"})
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
		Model       string           `json:"model"`
		ServiceTier string           `json:"service_tier"`
		Output      []map[string]any `json:"output"`
		Usage       struct {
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
		Usage: usage,
	}, nil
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
