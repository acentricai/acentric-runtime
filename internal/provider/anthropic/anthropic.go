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
//
// Each keeps its thinking from one turn to the next and ties it to what came before it: the
// instructions, the tools and every earlier message (Anthropic's preserved thinking).
func CatalogModels() []protocol.ProviderModel {
	models := []protocol.ProviderModel{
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
			// Its long-context price is for the whole request once the prompt is over 100,000 tokens.
			DearerAbove: 100_000,
		},
	}
	for i := range models {
		models[i].BindsReasoning = &bindsReasoning
	}
	return models
}

var bindsReasoning = true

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
		// A model that is not known here is a newer one, and the newer ones all bind it.
		BindsReasoning: true,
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
	payload, betas := buildBody(req, model)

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
	if len(betas) > 0 {
		httpReq.Header.Set("anthropic-beta", strings.Join(betas, ","))
	}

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
		Model      string           `json:"model"`
		StopReason string           `json:"stop_reason"`
		Content    []map[string]any `json:"content"`
		Usage      struct {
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
		Usage:      usage,
		StopReason: stopReasons[parsed.StopReason],
	}, nil
}

// stopReasons are Anthropic's, as the engine reads them. One not listed is a stop.
var stopReasons = map[string]core.StopReason{
	"end_turn":                      core.StopEnd,
	"stop_sequence":                 core.StopEnd,
	"max_tokens":                    core.StopLength,
	"model_context_window_exceeded": core.StopLength,
	"tool_use":                      core.StopToolUse,
	"pause_turn":                    core.StopPauseTurn,
	// It paused after shortening the conversation: sending the message back goes on.
	"compaction": core.StopPauseTurn,
	"refusal":    core.StopRefusal,
}

const (
	// defaultMaxTokens is what a call may write when the request does not say, thinking
	// included. The call is not streamed, so it is kept to what is written well within a
	// connection's life.
	defaultMaxTokens = 32_000
	// webSearchTool is Anthropic's web search, in the version sent.
	webSearchTool = "web_search_20260318"
	// compactionBeta is the beta a summary is asked for under (compaction on demand), and that
	// every later request carrying the block it answered with names.
	compactionBeta = "compact-2026-09-04"
)

// ephemeral marks what Anthropic keeps of what it has read, to read again at a lower price.
var ephemeral = map[string]any{"type": "ephemeral"}

// buildBody is the Messages API request for a step, and the betas it has to name.
//
// Each stored answer is sent back exactly as it came, its thinking blocks included, whatever
// model wrote it: the API drops, unbilled, a block the model cannot read, and a model that can
// read it reasons on from it. Which answers lose their reasoning is the engine's to decide.
func buildBody(req core.GenerateRequest, model string) (map[string]any, []string) {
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
				// An answer that was thinking and nothing else, with its thinking left out, is nothing.
				if len(m.Assistant.Content) > 0 {
					messages = append(messages, map[string]any{"role": "assistant", "content": m.Assistant.Content})
				}
			} else if m.Text != "" {
				messages = append(messages, map[string]any{"role": "assistant", "content": m.Text})
			}
		}
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}
	payload := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"messages":   messages,
		// The model thinks as much as the step needs, and gives its thinking summed up in
		// words: by itself it would give nothing of it.
		"thinking": map[string]any{"type": "adaptive", "display": "summarized"},
		// One mark on the last block that can be kept, moved along by each call.
		"cache_control": ephemeral,
	}
	if effort := effortOf(req.Reasoning); effort != "" {
		payload["output_config"] = map[string]any{"effort": effort}
	}
	if req.SystemPrompt != "" {
		// The instructions have a mark of their own: they and the tools stay kept when the
		// start of the conversation changes.
		payload["system"] = []map[string]any{{"type": "text", "text": req.SystemPrompt, "cache_control": ephemeral}}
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
		// What it finds goes to the model as it is, not through code the model writes to sift it.
		tools = append(tools, map[string]any{"type": webSearchTool, "name": "web_search", "allowed_callers": []string{"direct"}})
	}
	if len(tools) > 0 {
		payload["tools"] = tools
	}

	// A summary of what it is sent, in place of an answer. The instructions and the tools are
	// those of the calls around it: the reasoning of the turns after it stays good only so.
	if req.Compact {
		payload["compaction"] = map[string]any{"type": "summarize"}
	}
	var betas []string
	if req.Compact || startsCompacted(req.Messages) {
		betas = append(betas, compactionBeta)
	}
	return payload, betas
}

// startsCompacted says whether a conversation starts with what a compaction left: an answer
// that holds its block.
func startsCompacted(messages []core.ConversationMessage) bool {
	if len(messages) == 0 || messages[0].Role != "assistant" || messages[0].Assistant == nil {
		return false
	}
	for _, block := range messages[0].Assistant.Content {
		if block["type"] == "compaction" {
			return true
		}
	}
	return false
}

// Compacted is the answer to a compaction request with only its one block, exactly as it came.
func (p *Provider) Compacted(msg protocol.AssistantMessage) (protocol.AssistantMessage, bool) {
	var blocks []map[string]any
	for _, block := range msg.Content {
		if _, ok := block["content"].(string); ok && block["type"] == "compaction" {
			blocks = append(blocks, block)
		}
	}
	if len(blocks) != 1 {
		return protocol.AssistantMessage{}, false
	}
	msg.Content = blocks
	return msg, true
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

// effortOf is the effort a reasoning level is sent as: each level as itself.
func effortOf(r protocol.Reasoning) string {
	switch r {
	case protocol.ReasoningLow, protocol.ReasoningMedium, protocol.ReasoningHigh, protocol.ReasoningXHigh, protocol.ReasoningMax:
		return string(r)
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

// classifyHTTPError reads a failure of Anthropic's: `{ type: "error", error: { type, message } }`,
// or, from before its API read the request, other shapes or text.
func classifyHTTPError(status int, headers http.Header, body string) error {
	retryAfterMs := parseRetryAfterMs(headers.Get("Retry-After"))
	msg := strings.TrimSpace(body)
	var parsed struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &parsed) == nil && parsed.Error.Message != "" {
		msg = parsed.Error.Message
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	errType := parsed.Error.Type
	lower := strings.ToLower(msg)
	fail := func(kind protocol.FailureKind, retryable bool) error {
		pe := &core.ProviderError{Kind: kind, Message: msg, Retryable: retryable}
		if retryable {
			pe.RetryAfterMs = retryAfterMs
		}
		// Anthropic says itself, at times, whether the call is worth making again.
		switch headers.Get("x-should-retry") {
		case "true":
			pe.Retryable = true
		case "false":
			pe.Retryable = false
		}
		return pe
	}
	if errType == "invalid_request_error" || (errType == "" && status == http.StatusBadRequest) {
		switch {
		case strings.HasPrefix(lower, "prompt is too long"):
			return fail(protocol.FailureContextLength, false)
		// What a model whose thinking is tied to what came before it says when that has changed.
		case strings.Contains(lower, "bound to a different conversation"):
			return fail(protocol.FailureStaleReasoning, false)
		}
	}
	switch errType {
	case "authentication_error", "permission_error":
		return fail(protocol.FailureAuth, false)
	case "rate_limit_error":
		return fail(protocol.FailureRateLimit, true)
	case "overloaded_error":
		return fail(protocol.FailureOverloaded, true)
	// Larger than a request may be, in bytes: what makes it smaller is what makes one too long shorter.
	case "request_too_large":
		return fail(protocol.FailureContextLength, false)
	case "invalid_request_error":
		return fail(protocol.FailureInvalidRequest, false)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fail(protocol.FailureAuth, false)
	case status == http.StatusTooManyRequests:
		return fail(protocol.FailureRateLimit, true)
	case status == http.StatusRequestEntityTooLarge:
		return fail(protocol.FailureContextLength, false)
	case status == 529 || status == http.StatusServiceUnavailable || status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		return fail(protocol.FailureOverloaded, true)
	case status == http.StatusBadRequest:
		return fail(protocol.FailureInvalidRequest, false)
	default:
		return fail(protocol.FailureOther, status >= 500)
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
