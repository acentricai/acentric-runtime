// Package anthropic implements the Anthropic Messages API ModelProvider.
package anthropic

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
	defaultBaseURL   = "https://api.anthropic.com"
	anthropicVersion = "2023-06-01"
	apiFormat        = "anthropic-messages"
	webSearchPrice   = 0.01
)

// CatalogModels returns Anthropic's canonical model catalog (shared with the Claude plan provider).
func CatalogModels() []protocol.ProviderModel {
	return []protocol.ProviderModel{
		{
			ID: "claude-fable-5-2", Name: "Claude Fable 5.2",
			ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"}, InputCostPer1M: 8, OutputCostPer1M: 40,
		},
		{
			ID: "claude-opus-5-5", Name: "Claude Opus 5.5",
			ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"}, InputCostPer1M: 4, OutputCostPer1M: 20,
		},
		{
			ID: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5",
			ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"}, InputCostPer1M: 2, OutputCostPer1M: 10,
		},
		{
			ID: "claude-haiku-5-5", Name: "Claude Haiku 5.5",
			ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"}, InputCostPer1M: 0.1, OutputCostPer1M: 0.5,
		},
	}
}

var modelPricing = map[string]*pricing.ModelPricing{
	"claude-fable-5-2": {
		Base: pricing.ModelCost{
			Input: 8, Output: 40,
			CacheWrite: pricing.FloatPtr(10), CacheWrite1h: pricing.FloatPtr(16), CacheRead: pricing.FloatPtr(0.2),
		},
	},
	"claude-opus-5-5": {
		Base: pricing.ModelCost{
			Input: 4, Output: 20,
			CacheWrite: pricing.FloatPtr(5), CacheWrite1h: pricing.FloatPtr(8), CacheRead: pricing.FloatPtr(0.2),
		},
	},
	"claude-sonnet-5-5": {
		Base: pricing.ModelCost{
			Input: 2, Output: 10,
			CacheWrite: pricing.FloatPtr(2.5), CacheWrite1h: pricing.FloatPtr(4), CacheRead: pricing.FloatPtr(0.1),
		},
	},
	"claude-haiku-5-5": {
		Base: pricing.ModelCost{
			Input: 0.1, Output: 0.5,
			CacheWrite: pricing.FloatPtr(0.125), CacheWrite1h: pricing.FloatPtr(0.2), CacheRead: pricing.FloatPtr(0.01),
		},
		Tiers: []pricing.Tier{
			{
				AboveInputTokens: 100_000,
				Cost: pricing.ModelCost{
					Input: 0.5, Output: 2.5,
					CacheWrite: pricing.FloatPtr(0.625), CacheWrite1h: pricing.FloatPtr(1), CacheRead: pricing.FloatPtr(0.05),
				},
			},
		},
	},
}

// Provider implements core.ModelProvider for the Anthropic Messages API.
type Provider struct {
	httpClient *http.Client
	models     []protocol.ProviderModel
}

var _ core.ModelProvider = (*Provider)(nil)

// New constructs an Anthropic provider. Pass nil httpClient to use a sensible default.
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
		ID:      "anthropic",
		Name:    "Anthropic",
		Auth:    protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey, CustomBaseURL: true},
		Billing: protocol.BillingMetered,
		Capabilities: protocol.ProviderCapabilities{
			WebSearch:  true,
			Images:     true,
			Files:      true,
			Compaction: protocol.CompactionOlder,
		},
		DefaultModel: "claude-opus-5-5",
		Models:       p.models,
	}
}

func (p *Provider) VerifyAPIKey(ctx context.Context, apiKey protocol.Secret, baseURL string) error {
	base := resolveBase(baseURL, defaultBaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/models?limit=1", nil)
	if err != nil {
		return &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: err.Error()}
	}
	req.Header.Set("x-api-key", apiKey.Expose())
	req.Header.Set("anthropic-version", anthropicVersion)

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
	return core.PendingSignInData{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "anthropic uses api_key auth"}
}

func (p *Provider) CompleteSignIn(_ context.Context, _ string, _ protocol.CompleteSignInRequest) (core.SignInCredential, error) {
	return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "anthropic uses api_key auth"}
}

func (p *Provider) AbandonSignIn(_ context.Context, _ string) error { return nil }
func (p *Provider) EndAccount(_ context.Context, _ []byte) error    { return nil }

func (p *Provider) Generate(ctx context.Context, req core.GenerateRequest) (core.GenerateResult, error) {
	start := time.Now()
	model := req.Model
	if model == "" {
		model = p.Spec().DefaultModel
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}

	messages := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case "user":
			if len(m.Parts) > 0 {
				messages = append(messages, map[string]any{"role": "user", "content": encodeAnthropicParts(m.Parts)})
			} else {
				messages = append(messages, map[string]any{"role": "user", "content": m.Text})
			}
		case "tool":
			var content any = m.Text
			if len(m.Parts) > 0 {
				content = encodeAnthropicParts(m.Parts)
			}
			messages = append(messages, map[string]any{
				"role": "user",
				"content": []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": m.ToolCallID,
					"content":     content,
					"is_error":    m.IsError,
				}},
			})
		case "assistant":
			if m.Assistant != nil {
				messages = append(messages, map[string]any{"role": "assistant", "content": m.Assistant.Content})
			} else {
				messages = append(messages, map[string]any{"role": "assistant", "content": m.Text})
			}
		}
	}

	payload := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"messages":   messages,
	}
	if req.SystemPrompt != "" {
		payload["system"] = req.SystemPrompt
	}

	var tools []map[string]any
	for _, t := range req.Tools {
		tools = append(tools, map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": t.Schema,
		})
	}
	if req.WebSearch {
		tools = append(tools, map[string]any{
			"type": "web_search_20250305",
			"name": "web_search",
		})
	}
	if len(tools) > 0 {
		payload["tools"] = tools
	}

	if budget := thinkingBudget(req.Reasoning); budget > 0 {
		if maxTokens <= budget {
			payload["max_tokens"] = budget + 4096
		}
		payload["thinking"] = map[string]any{
			"type":          "enabled",
			"budget_tokens": budget,
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return core.GenerateResult{}, err
	}

	base := resolveBase(req.BaseURL, defaultBaseURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", bytes.NewReader(bodyBytes))
	if err != nil {
		return core.GenerateResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", req.Credential.Expose())
	httpReq.Header.Set("anthropic-version", anthropicVersion)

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
		Model   string           `json:"model"`
		Content []map[string]any `json:"content"`
		Usage   struct {
			InputTokens              int    `json:"input_tokens"`
			CacheCreationInputTokens int    `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int    `json:"cache_read_input_tokens"`
			OutputTokens             int    `json:"output_tokens"`
			ServiceTier              string `json:"service_tier"`
			InferenceGeo             string `json:"inference_geo"`
			Speed                    string `json:"speed"`
			CacheCreation            struct {
				Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
			ServerToolUse struct {
				WebSearchRequests int `json:"web_search_requests"`
			} `json:"server_tool_use"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return core.GenerateResult{}, fmt.Errorf("decode anthropic response: %w", err)
	}
	if parsed.Model != "" {
		model = parsed.Model
	}

	totalIn := parsed.Usage.InputTokens + parsed.Usage.CacheReadInputTokens + parsed.Usage.CacheCreationInputTokens
	usage := protocol.Usage{
		TotalInput:  totalIn,
		Input:       parsed.Usage.InputTokens,
		CacheRead:   parsed.Usage.CacheReadInputTokens,
		CacheWrite:  parsed.Usage.CacheCreationInputTokens,
		Output:      parsed.Usage.OutputTokens,
		WebSearches: parsed.Usage.ServerToolUse.WebSearchRequests,
		DurationMs:  time.Since(start).Milliseconds(),
	}
	if mult, ok := anthropicPriceMultiplier(parsed.Usage.ServiceTier, parsed.Usage.InferenceGeo, parsed.Usage.Speed); ok {
		usage.Cost = pricing.Estimate(usage, modelPricing[model], pricing.Options{
			Multiplier:      mult,
			CacheWrite1h:    parsed.Usage.CacheCreation.Ephemeral1hInputTokens,
			WebSearchUSD:    webSearchPrice,
			HasWebSearchFee: true,
		})
	}

	return core.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: "anthropic",
			API:      apiFormat,
			Model:    model,
			Content:  parsed.Content,
		},
		Usage: usage,
	}, nil
}

func (p *Provider) Read(msg protocol.AssistantMessage) protocol.AssistantView {
	var textParts, reasonParts []string
	var calls []protocol.ToolCall
	for _, block := range msg.Content {
		typ, _ := block["type"].(string)
		switch typ {
		case "text":
			if s, _ := block["text"].(string); s != "" {
				textParts = append(textParts, s)
			}
		case "thinking":
			if s, _ := block["thinking"].(string); s != "" {
				reasonParts = append(reasonParts, s)
			}
		case "tool_use":
			id, _ := block["id"].(string)
			name, _ := block["name"].(string)
			rawArgs, _ := json.Marshal(block["input"])
			calls = append(calls, protocol.ToolCall{ID: id, Name: name, Arguments: rawArgs})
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
		var input any = map[string]any{}
		if len(tc.Arguments) > 0 {
			_ = json.Unmarshal(tc.Arguments, &input)
		}
		content = append(content, map[string]any{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Name,
			"input": input,
		})
	}
	return protocol.AssistantMessage{
		Role:     "assistant",
		Provider: "anthropic",
		API:      apiFormat,
		Model:    model,
		Content:  content,
	}
}

func (p *Provider) WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage {
	filtered := make([]map[string]any, 0, len(msg.Content))
	for _, block := range msg.Content {
		typ, _ := block["type"].(string)
		if typ == "thinking" || typ == "redacted_thinking" {
			continue
		}
		filtered = append(filtered, block)
	}
	msg.Content = filtered
	return msg
}

func anthropicPriceMultiplier(tier, geo, speed string) (float64, bool) {
	mult := 1.0
	switch tier {
	case "", "standard":
	case "batch":
		mult *= 0.5
	default:
		return 0, false
	}
	if geo == "us" {
		mult *= 1.1
	}
	if speed == "fast" {
		mult *= 2.0
	}
	return mult, true
}

func thinkingBudget(r protocol.Reasoning) int {
	switch r {
	case protocol.ReasoningLow:
		return 2048
	case protocol.ReasoningMedium:
		return 8192
	case protocol.ReasoningHigh:
		return 16384
	case protocol.ReasoningXHigh:
		return 24576
	case protocol.ReasoningMax:
		return 32768
	default:
		return 0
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
	case status == 529 || status == http.StatusServiceUnavailable || status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		return &core.ProviderError{Kind: protocol.FailureOverloaded, Message: msg, Retryable: true, RetryAfterMs: retryAfterMs}
	case status == http.StatusBadRequest:
		if strings.Contains(strings.ToLower(msg), "prompt is too long") || strings.Contains(strings.ToLower(msg), "context") {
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

func encodeAnthropicParts(parts []protocol.ContentPart) []map[string]any {
	blocks := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
		case "image":
			if p.Data != "" {
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": p.MediaType,
						"data":       p.Data,
					},
				})
			} else if p.URL != "" {
				blocks = append(blocks, map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "url", "url": p.URL},
				})
			}
		case "file":
			if p.Data != "" {
				blocks = append(blocks, map[string]any{
					"type": "document",
					"source": map[string]any{
						"type":       "base64",
						"media_type": p.MediaType,
						"data":       p.Data,
					},
				})
			}
		}
	}
	return blocks
}
