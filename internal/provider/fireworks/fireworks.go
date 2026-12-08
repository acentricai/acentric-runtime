// Package fireworks implements the Fireworks Responses API ModelProvider ([PROV-014]).
package fireworks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/httpcall"
	"github.com/acentricai/acentric-runtime/internal/provider/pricing"
	"github.com/acentricai/acentric-runtime/internal/provider/responses"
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
		httpClient = httpcall.Client()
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
	return httpcall.Check(ctx, p.httpClient, profile.Label, resolveBase(baseURL, defaultBaseURL)+"/v1/models",
		map[string]string{"Authorization": "Bearer " + apiKey.Expose()})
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
				parts, err := encodeParts(m.Parts)
				if err != nil {
					return core.GenerateResult{}, err
				}
				input = append(input, map[string]any{"role": "user", "content": parts})
			} else {
				input = append(input, map[string]any{"role": "user", "content": m.Text})
			}
		case "tool":
			var out any = m.Text
			if len(m.Parts) > 0 {
				parts, err := encodeParts(m.Parts)
				if err != nil {
					return core.GenerateResult{}, err
				}
				out = parts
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
	// What it has read of a conversation is kept for the calls that name it.
	if req.SessionID != "" {
		payload["prompt_cache_key"] = req.SessionID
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

	answer, err := httpcall.Post(ctx, p.httpClient, httpcall.Request{
		Label:   profile.Label,
		URL:     resolveBase(req.BaseURL, defaultBaseURL) + "/v1/responses",
		Headers: map[string]string{"Authorization": "Bearer " + req.Credential.Expose()},
		Body:    payload,
	})
	if err != nil {
		return core.GenerateResult{}, err
	}
	if !answer.OK() {
		return core.GenerateResult{}, responses.HTTPFailure(profile, answer)
	}
	result, err := responses.ReadAnswer(profile, model, answer.JSON())
	if err != nil {
		return core.GenerateResult{}, err
	}
	result.Usage.DurationMs = time.Since(start).Milliseconds()
	return result, nil
}

var tooLong = regexp.MustCompile(`(?i)prompt is too long|exceeds maximum context length`)

// profile is how Fireworks' responses are read. A response does not say which tier served it,
// and a call here asks for no other.
var profile = responses.Profile{
	ID:              "fireworks",
	Label:           "Fireworks",
	API:             apiFormat,
	Pricing:         fireworksPricing,
	PriceMultiplier: func(map[string]any) (float64, bool) { return 1, true },
	Classify: func(f responses.Failure, message string) *core.ProviderError {
		switch {
		case tooLong.MatchString(message):
			return httpcall.Fail(httpcall.ContextOverflow, message)
		case f.Status == http.StatusPaymentRequired:
			return httpcall.Fail(httpcall.Quota, message)
		// An account that was suspended.
		case f.Status == http.StatusPreconditionFailed:
			return httpcall.Fail(httpcall.Auth, message)
		}
		return nil
	},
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

// encodeParts are parts as Fireworks takes them. A file is refused: Fireworks drops one without
// an error.
func encodeParts(parts []protocol.ContentPart) ([]map[string]any, error) {
	blocks := make([]map[string]any, 0, len(parts))
	for i, p := range parts {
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
			return nil, &core.ProviderError{Kind: protocol.FailureInvalidRequest,
				Message: fmt.Sprintf("part %d is a file, which Fireworks would drop without a word", i)}
		}
	}
	return blocks, nil
}
