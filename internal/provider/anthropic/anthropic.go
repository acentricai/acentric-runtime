// Package anthropic implements the Anthropic Messages API ModelProvider.
package anthropic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/httpcall"
	"github.com/acentricai/acentric-runtime/internal/provider/pricing"
)

const (
	defaultBaseURL   = "https://api.anthropic.com"
	anthropicVersion = "2023-06-01"
	apiFormat        = "anthropic-messages"
	webSearchPrice   = 0.01
	// label names Anthropic in a failure.
	label = "Anthropic"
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
			Input: []string{"text", "image", "file"},
			Price: &protocol.ModelPrice{Prices: protocol.Prices{Input: 8, Output: 40, CacheRead: f(0.2), CacheWrite: f(10), CacheWrite1h: f(16)}},
		},
		{
			ID: "claude-opus-5-5", Name: "Claude Opus 5.5",
			ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"},
			Price: &protocol.ModelPrice{Prices: protocol.Prices{Input: 4, Output: 20, CacheRead: f(0.2), CacheWrite: f(5), CacheWrite1h: f(8)}},
		},
		{
			ID: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5",
			ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"},
			Price: &protocol.ModelPrice{Prices: protocol.Prices{Input: 2, Output: 10, CacheRead: f(0.1), CacheWrite: f(2.5), CacheWrite1h: f(4)}},
		},
		{
			ID: "claude-haiku-5-5", Name: "Claude Haiku 5.5",
			ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
			Input: []string{"text", "image", "file"},
			// Its long-context price is for the whole request once the prompt is over 100,000 tokens.
			Price: &protocol.ModelPrice{
				Prices: protocol.Prices{Input: 0.1, Output: 0.5, CacheRead: f(0.01), CacheWrite: f(0.125), CacheWrite1h: f(0.2)},
				Above:  []protocol.PriceTier{{InputTokens: 100_000, Prices: protocol.Prices{Input: 0.5, Output: 2.5, CacheRead: f(0.05), CacheWrite: f(0.625), CacheWrite1h: f(1)}}},
			},
		},
	}
	return models
}

// modelPricing is each model's price, from the catalog.
var modelPricing = pricing.ByModel(CatalogModels())

var f = pricing.FloatPtr

// Provider implements core.ModelProvider for the Anthropic Messages API.
type Provider struct {
	httpClient *http.Client
	models     []protocol.ProviderModel
	// base is where Anthropic's API is for accounts that do not say: its own, without a server's
	// ACENTRIC_ANTHROPIC_API_URL.
	base string
}

// WithBaseURL is the provider with Anthropic's API at base, for accounts that do not say where it
// is: "" keeps Anthropic's own.
func (p *Provider) WithBaseURL(base string) *Provider {
	if base != "" {
		p.base = strings.TrimRight(base, "/")
	}
	return p
}

func (p *Provider) defaultBase() string {
	if p.base != "" {
		return p.base
	}
	return defaultBaseURL
}

var _ core.ModelProvider = (*Provider)(nil)

// New constructs an Anthropic provider. Pass nil httpClient to use a sensible default.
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
		Models: p.models,
	}
}

func (p *Provider) VerifyAPIKey(ctx context.Context, apiKey protocol.Secret, baseURL string) error {
	return httpcall.Check(ctx, p.httpClient, label, resolveBase(baseURL, p.defaultBase())+"/v1/models?limit=1", map[string]string{
		"x-api-key":         apiKey.Expose(),
		"anthropic-version": anthropicVersion,
	})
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
		return core.GenerateResult{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "a call has to name its model"}
	}
	payload, betas, err := buildBody(req, model, p.models)
	if err != nil {
		return core.GenerateResult{}, err
	}
	headers := map[string]string{
		"x-api-key":         req.Credential.Expose(),
		"anthropic-version": anthropicVersion,
	}
	if len(betas) > 0 {
		headers["anthropic-beta"] = strings.Join(betas, ",")
	}
	// Asked for as a stream and read whole: a long answer keeps the connection busy, and is
	// not cut off by a limit on how long a call that sends nothing meanwhile may take.
	answer, err := httpcall.Post(ctx, p.httpClient, httpcall.Request{
		Label:    label,
		URL:      resolveBase(req.BaseURL, p.defaultBase()) + "/v1/messages",
		Headers:  headers,
		Body:     payload,
		Streamed: true,
	})
	if err != nil {
		return core.GenerateResult{}, err
	}
	if !answer.OK() {
		return core.GenerateResult{}, httpFailure(answer.Status, answer.Header, answer.JSON(), answer.Text)
	}
	message, err := assemble(answer.Text)
	if err != nil {
		return core.GenerateResult{}, err
	}
	result, err := readAnswer(model, message)
	if err != nil {
		return core.GenerateResult{}, err
	}
	result.Usage.DurationMs = time.Since(start).Milliseconds()
	return result, nil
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
	// defaultMaxTokens is what a call may write when the request does not say and its model
	// is not known, thinking included: the most the models known here write. The call is
	// streamed, so a long answer is not lost.
	defaultMaxTokens = 128_000
	// webSearchTool is Anthropic's web search, in the version sent.
	webSearchTool = "web_search_20260318"
	// compactionBeta is the beta a summary is asked for under (compaction on demand), and that
	// every later request carrying the block it answered with names.
	compactionBeta = "compact-2026-09-04"
	// bindingBeta is the beta of the thinking's block_binding, which every call sends.
	bindingBeta = "thinking-binding-controls-2026-08-01"
	// effortBeta is the beta of an effort set by a system message, from that message on.
	effortBeta = "mid-conversation-output-config-2026-07-01"
)

// cacheMark marks what Anthropic is to keep of what it has read, to read again at a lower
// price, for the retention the call asks for: five minutes unless it asks for an hour.
func cacheMark(retention string) (map[string]any, error) {
	switch retention {
	case "", "5m":
		return map[string]any{"type": "ephemeral"}, nil
	case "1h":
		return map[string]any{"type": "ephemeral", "ttl": "1h"}, nil
	default:
		return nil, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "Anthropic keeps a cache for 5m or 1h, not " + retention}
	}
}

// buildBody is the Messages API request for a step, and the betas it has to name.
//
// Each stored answer is sent back exactly as it came, its thinking blocks included, whatever
// model wrote it: the API drops, unbilled, a block the model cannot read, and a model that can
// read it reasons on from it. Which answers lose their reasoning is the engine's to decide.
func buildBody(req core.GenerateRequest, model string, models []protocol.ProviderModel) (map[string]any, []string, error) {
	ephemeral, err := cacheMark(req.CacheRetention)
	if err != nil {
		return nil, nil, err
	}
	messages := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case "user":
			if len(m.Parts) > 0 {
				blocks, err := encodeAnthropicParts(m.Parts)
				if err != nil {
					return nil, nil, err
				}
				messages = append(messages, map[string]any{"role": "user", "content": blocks})
			} else {
				messages = append(messages, map[string]any{"role": "user", "content": m.Text})
			}
		case "tool":
			var content any = m.Text
			if len(m.Parts) > 0 {
				blocks, err := encodeAnthropicParts(m.Parts)
				if err != nil {
					return nil, nil, err
				}
				content = blocks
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
		case "native":
			// Anthropic's own, as it was written: a system message that sets the effort from
			// where it is on.
			messages = append(messages, m.Native)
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

	// As much as the model may write, unless the request says less.
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
		for _, known := range models {
			if known.ID == model && known.MaxOutputTokens > 0 {
				maxTokens = known.MaxOutputTokens
			}
		}
	}
	payload := map[string]any{
		"model":      model,
		"stream":     true,
		"max_tokens": maxTokens,
		"messages":   messages,
		// The model thinks as much as the step needs, and gives its thinking summed up in
		// words: by itself it would give nothing of it.
		//
		// Thinking tied to something that has since changed is dropped, not refused, and never
		// read as if nothing changed.
		"thinking": map[string]any{
			"type": "adaptive", "display": "summarized",
			"block_binding": map[string]any{"prefix_mismatch_behavior": "drop_block"},
		},
		// One mark on the last block that can be kept, moved along by each call.
		"cache_control": ephemeral,
	}
	if effort := rules.Model(model).Level(req.Reasoning); effort != "" {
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
	betas := []string{bindingBeta}
	if setsEffort(messages) {
		betas = append(betas, effortBeta)
	}
	if req.Compact || startsCompacted(req.Messages) {
		betas = append(betas, compactionBeta)
	}
	return payload, betas, nil
}

// setsEffort says whether a conversation holds a system message that sets the effort from
// where it is on: the request then names its beta.
func setsEffort(messages []map[string]any) bool {
	for _, m := range messages {
		if m["role"] == "system" && m["output_config"] != nil {
			return true
		}
	}
	return false
}

// ReasoningChange is the message that changes the effort from where it is in a conversation
// on ([HAR-033]): a system message that says nothing, and sets it. The request's own effort
// then stays what it was, and what Anthropic keeps of the conversation stays good. Every model
// known here takes it, with thinking on, as it always is.
func (p *Provider) ReasoningChange(model string, level protocol.Reasoning) map[string]any {
	return map[string]any{
		"role":          "system",
		"content":       []any{},
		"output_config": map[string]any{"effort": rules.Model(model).Level(level)},
	}
}

var _ core.ReasoningChanger = (*Provider)(nil)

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

func resolveBase(custom, fallback string) string {
	if custom != "" {
		return strings.TrimRight(custom, "/")
	}
	return fallback
}

// encodeAnthropicParts are parts of a message or a tool's result, as Anthropic's blocks. A file is
// a document, named by its filename; a document of plain text goes as text, the only way it is
// taken.
func encodeAnthropicParts(parts []protocol.ContentPart) ([]map[string]any, error) {
	blocks := make([]map[string]any, 0, len(parts))
	for i, p := range parts {
		switch p.Type {
		case "text":
			blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
		case "image":
			switch {
			case p.Data != "":
				blocks = append(blocks, map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "base64", "media_type": p.MediaType, "data": p.Data},
				})
			case p.URL != "":
				blocks = append(blocks, map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "url", "url": p.URL},
				})
			}
		case "file":
			var source map[string]any
			switch {
			case p.Data != "" && p.MediaType == "text/plain":
				raw, err := base64.StdEncoding.DecodeString(p.Data)
				if err != nil || !utf8.Valid(raw) {
					return nil, &core.ProviderError{Kind: protocol.FailureInvalidRequest,
						Message: fmt.Sprintf("part %d is said to be plain text, and is not UTF-8 text in base64", i)}
				}
				source = map[string]any{"type": "text", "media_type": "text/plain", "data": string(raw)}
			case p.Data != "":
				source = map[string]any{"type": "base64", "media_type": p.MediaType, "data": p.Data}
			case p.URL != "":
				source = map[string]any{"type": "url", "url": p.URL}
			default:
				continue
			}
			block := map[string]any{"type": "document", "source": source}
			if p.Filename != "" {
				block["title"] = p.Filename
			}
			blocks = append(blocks, block)
		}
	}
	return blocks, nil
}
