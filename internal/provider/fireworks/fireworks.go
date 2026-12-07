// Package fireworks implements the Fireworks Responses API ModelProvider ([PROV-014]).
package fireworks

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
	defaultBaseURL = "https://api.fireworks.ai/inference"
	apiFormat      = "fireworks-responses"
	windowTokens   = 1_048_576
)

var fireworksPricing = map[string]*pricing.ModelPricing{
	"accounts/fireworks/models/kimi-k3p1-pro": {
		Base: pricing.ModelCost{Input: 2, Output: 10, CacheRead: pricing.FloatPtr(0.2)},
	},
	"accounts/fireworks/models/deepseek-v4p1-flash-1017": {
		Base: pricing.ModelCost{Input: 0.3, Output: 1.2, CacheRead: pricing.FloatPtr(0.006)},
	},
	"accounts/fireworks/models/glm-5p3-flash": {
		Base: pricing.ModelCost{Input: 0.15, Output: 0.5, CacheRead: pricing.FloatPtr(0.03)},
	},
	"accounts/fireworks/models/glm-5p3": {
		Base: pricing.ModelCost{Input: 1.4, Output: 4.4, CacheRead: pricing.FloatPtr(0.26)},
	},
}

// Provider implements core.ModelProvider for Fireworks' Responses API.
type Provider struct {
	httpClient *http.Client
	models     []protocol.ProviderModel
}

var _ core.ModelProvider = (*Provider)(nil)

// New constructs a Fireworks provider. Pass nil httpClient to use a sensible default.
func New(httpClient *http.Client) *Provider {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Minute}
	}
	return &Provider{
		httpClient: httpClient,
		models: []protocol.ProviderModel{
			{
				ID: "accounts/fireworks/models/kimi-k3p1-pro", Name: "Kimi K3.1 Pro",
				ContextWindow: windowTokens, Input: []string{"text", "image"},
				InputCostPer1M: 2, OutputCostPer1M: 10,
			},
			{
				ID: "accounts/fireworks/models/deepseek-v4p1-flash-1017", Name: "DeepSeek V4.1 Flash 1017",
				ContextWindow: windowTokens, Input: []string{"text", "image"},
				InputCostPer1M: 0.3, OutputCostPer1M: 1.2,
			},
			{
				ID: "accounts/fireworks/models/glm-5p3-flash", Name: "GLM 5.3 Flash",
				ContextWindow: windowTokens, Input: []string{"text", "image"},
				InputCostPer1M: 0.15, OutputCostPer1M: 0.5,
			},
			{
				ID: "accounts/fireworks/models/glm-5p3", Name: "GLM 5.3",
				ContextWindow: windowTokens, Input: []string{"text"},
				InputCostPer1M: 1.4, OutputCostPer1M: 4.4,
			},
		},
	}
}

func (p *Provider) Spec() protocol.Provider {
	return protocol.Provider{
		ID:      "fireworks",
		Name:    "Fireworks",
		Auth:    protocol.ProviderAuth{Type: protocol.ProviderAuthAPIKey, CustomBaseURL: true},
		Billing: protocol.BillingMetered,
		Capabilities: protocol.ProviderCapabilities{
			WebSearch:  false,
			Images:     true,
			Files:      false,
			Compaction: protocol.CompactionSummary,
		},
		DefaultModel: "accounts/fireworks/models/kimi-k3p1-pro",
		Models:       p.models,
		// Its models' reasoning is not tied to what came before it: it is kept across changes.
		BindsReasoning: false,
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
	return core.PendingSignInData{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "fireworks uses api_key auth"}
}

func (p *Provider) CompleteSignIn(_ context.Context, _ string, _ protocol.CompleteSignInRequest) (core.SignInCredential, error) {
	return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "fireworks uses api_key auth"}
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

	payload := map[string]any{
		"model": model,
		"input": input,
	}
	if req.SystemPrompt != "" {
		payload["instructions"] = req.SystemPrompt
	}
	if effort := mapReasoningEffort(model, req.Reasoning); effort != "" {
		payload["reasoning"] = map[string]any{"effort": effort}
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Schema,
			})
		}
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
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return core.GenerateResult{}, fmt.Errorf("decode fireworks response: %w", err)
	}
	if parsed.Model != "" {
		model = parsed.Model
	}

	uncachedIn := parsed.Usage.InputTokens - parsed.Usage.InputTokensDetails.CachedTokens
	if uncachedIn < 0 {
		uncachedIn = 0
	}
	usage := protocol.Usage{
		TotalInput: parsed.Usage.InputTokens,
		Input:      uncachedIn,
		CacheRead:  parsed.Usage.InputTokensDetails.CachedTokens,
		Output:     parsed.Usage.OutputTokens,
		Reasoning:  parsed.Usage.OutputTokensDetails.ReasoningTokens,
		DurationMs: time.Since(start).Milliseconds(),
	}
	usage.Cost = pricing.Estimate(usage, fireworksPricing[model], pricing.Options{Multiplier: 1})

	return core.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: "fireworks",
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
			calls = append(calls, protocol.ToolCall{ID: callID, Name: name, Arguments: json.RawMessage(argsStr)})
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
		Provider: "fireworks",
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

func mapReasoningEffort(model string, r protocol.Reasoning) string {
	if model == "accounts/fireworks/models/deepseek-v4p1-flash-1017" {
		switch r {
		case protocol.ReasoningLow:
			return "low"
		case protocol.ReasoningMedium, protocol.ReasoningHigh, protocol.ReasoningXHigh:
			return "high"
		case protocol.ReasoningMax:
			return "max"
		default:
			return ""
		}
	}
	switch r {
	case protocol.ReasoningLow:
		return "low"
	case protocol.ReasoningMedium, protocol.ReasoningHigh:
		return "high"
	case protocol.ReasoningXHigh, protocol.ReasoningMax:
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
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "prompt is too long") || strings.Contains(lower, "exceeds maximum context length") {
		return &core.ProviderError{Kind: protocol.FailureContextLength, Message: msg, Retryable: false}
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPreconditionFailed:
		return &core.ProviderError{Kind: protocol.FailureAuth, Message: msg, Retryable: false}
	case http.StatusPaymentRequired:
		return &core.ProviderError{Kind: protocol.FailureRateLimit, Message: msg, Retryable: false}
	case http.StatusTooManyRequests:
		return &core.ProviderError{Kind: protocol.FailureRateLimit, Message: msg, Retryable: true, RetryAfterMs: retryAfterMs}
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		return &core.ProviderError{Kind: protocol.FailureOverloaded, Message: msg, Retryable: true, RetryAfterMs: retryAfterMs}
	case http.StatusBadRequest:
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
		}
	}
	return blocks
}
