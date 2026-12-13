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

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/httpcall"
	"github.com/acentricai/acentric-runtime/internal/providers/pricing"
	"github.com/acentricai/acentric-runtime/internal/providers/responses"
)

const (
	defaultBaseURL = "https://api.openai.com"
	apiFormat      = protocol.FormatOpenAIResponses
	webSearchPrice = 0.01
	label          = "OpenAI"
)

// modelPricing is each model's price.
var modelPricing = pricing.ByModel(description.Models)

// Provider implements providers.ModelProvider for the OpenAI Responses API.
type Provider struct {
	httpClient *http.Client
}

var _ providers.ModelProvider = (*Provider)(nil)

// New constructs an OpenAI provider. Pass nil httpClient to use a sensible default.
func New(httpClient *http.Client) *Provider {
	if httpClient == nil {
		httpClient = httpcall.Client()
	}
	return &Provider{httpClient: httpClient}
}

func (p *Provider) VerifyAPIKey(ctx context.Context, apiKey protocol.Secret, baseURL string) error {
	return httpcall.Check(ctx, p.httpClient, label, resolveBase(baseURL, defaultBaseURL)+"/v1/models",
		map[string]string{"Authorization": "Bearer " + apiKey.Expose()})
}

func (p *Provider) StartSignIn(_ context.Context) (providers.PendingSignInData, error) {
	return providers.PendingSignInData{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "openai uses api_key auth"}
}

func (p *Provider) CompleteSignIn(_ context.Context, _ string, _ protocol.CompleteSignInRequest) (providers.SignInCredential, error) {
	return providers.SignInCredential{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "openai uses api_key auth"}
}

func (p *Provider) AbandonSignIn(_ context.Context, _ string) error { return nil }
func (p *Provider) EndAccount(_ context.Context, _ []byte) error    { return nil }

func (p *Provider) Generate(ctx context.Context, req providers.GenerateRequest) (providers.GenerateResult, error) {
	start := time.Now()
	m, ok := description.Model(req.Model)
	if !ok {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: fmt.Sprintf("%q is not one of OpenAI's models", req.Model)}
	}
	model := m.ID
	persistent := req.ReasoningMode == protocol.ReasoningPersistent
	if req.ReasoningMode != "" && (!persistent || !m.Reasoning.Persistent || req.Reasoning != "") {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "Persistent reasoning requires a supported model and no fixed effort"}
	}

	input, err := BuildInput(req, m, false)
	if err != nil {
		return providers.GenerateResult{}, err
	}
	payload := map[string]any{
		"model": model,
		"input": input,
	}
	for k, v := range ReasoningOptions(req, m) {
		payload[k] = v
	}
	if req.MaxTokens > 0 {
		payload["max_output_tokens"] = req.MaxTokens
	}

	tools := functionTools(req.Tools)
	if persistent {
		tools = append(tools, map[string]any{"type": "clock"})
	}
	if req.WebSearch {
		// It reaches the web as it is now, not only what was kept of it.
		tools = append(tools, map[string]any{"type": "web_search", "external_web_access": true})
	}
	video := providers.HasVideo(req.Messages)
	if video {
		tools = append(tools, map[string]any{"type": "video_read", "execution": "client"})
	}
	if len(tools) > 0 {
		payload["tools"] = tools
	}
	if req.CacheRetention != "" {
		if _, ok := m.Retention(req.CacheRetention); !ok {
			return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: fmt.Sprintf("%s has no cache retention %s", model, req.CacheRetention)}
		}
		payload["prompt_cache_options"] = map[string]any{"ttl": req.CacheRetention}
	}
	if req.AllowedTools != nil {
		payload["tool_choice"] = allowedTools(req.AllowedTools, req.WebSearch, video, persistent)
	}

	answer, err := httpcall.Post(ctx, p.httpClient, httpcall.Request{
		Label:      label,
		URL:        resolveBase(req.BaseURL, defaultBaseURL) + "/v1/responses",
		Headers:    map[string]string{"Authorization": "Bearer " + req.Credential.Expose()},
		Body:       payload,
		Persistent: persistent,
	})
	if err != nil {
		return providers.GenerateResult{}, err
	}
	if !answer.OK() {
		return providers.GenerateResult{}, responses.HTTPFailure(Profile, answer)
	}
	result, err := responses.ReadAnswer(Profile, model, answer.JSON())
	if err != nil {
		return providers.GenerateResult{}, err
	}
	if err := validateVideoCalls(result.Message, video); err != nil {
		return providers.GenerateResult{}, err
	}
	if persistent {
		for _, item := range result.Message.Content {
			if item["type"] != "reasoning_deadline" {
				continue
			}
			cutoff, err := time.Parse(time.RFC3339, httpcall.String(item["deadline"]))
			if err != nil || cutoff.UnixMilli() <= 0 {
				return providers.GenerateResult{}, httpcall.Fail(httpcall.InvalidResponse, "Invalid reasoning deadline")
			}
			if result.DeadlineMs == 0 || cutoff.UnixMilli() < result.DeadlineMs {
				result.DeadlineMs = cutoff.UnixMilli()
			}
		}
	}
	result.Usage.DurationMs = time.Since(start).Milliseconds()
	return result, nil
}

// Profile is how OpenAI's responses are read.
var Profile = responses.Profile{
	ID:      "openai",
	Label:   label,
	Format:  apiFormat,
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

var expiredDeadline = regexp.MustCompile(`(?i)reasoning[_ ]deadline.{0,48}(?:exceed|expir|pass|elaps|reach)`)

// TooLong reads OpenAI request limits that can be reported only in words.
func TooLong(f responses.Failure, message string) *providers.ProviderError {
	if f.Code == string(protocol.FailureReasoningDeadline) || (f.Status == http.StatusBadRequest && expiredDeadline.MatchString(message)) {
		return &providers.ProviderError{Kind: protocol.FailureReasoningDeadline, Message: message}
	}
	if f.Code == "audio_too_large" {
		return httpcall.Fail(httpcall.InvalidRequest, "Audio exceeds the decoded request limit. Use shorter recordings or start a new conversation.")
	}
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
func BuildInput(req providers.GenerateRequest, model protocol.ProviderModel, threshold bool) ([]map[string]any, error) {
	media := responseMedia{takesAudio: model.Takes(protocol.InputAudio), takesVideo: model.Takes(protocol.InputVideo)}
	input := make([]map[string]any, 0, len(req.Messages)+2)
	if req.SystemPrompt != "" {
		input = append(input, map[string]any{
			"type": "message", "role": "developer",
			"content": []map[string]any{{"type": "input_text", "text": req.SystemPrompt}},
		})
	}
	for _, m := range req.Messages {
		if m.Role != "tool" {
			input = media.flush(input)
		}
		switch m.Role {
		case "user":
			if len(m.Parts) > 0 {
				blocks, err := media.encode(m)
				if err != nil {
					return nil, err
				}
				input = append(input, map[string]any{"role": "user", "content": blocks})
			} else {
				input = append(input, map[string]any{"role": "user", "content": m.Text})
			}
		case "tool":
			if m.Video != nil {
				item, err := media.videoOutput(m)
				if err != nil {
					return nil, err
				}
				input = append(input, item)
				continue
			}
			var out any = m.Text
			if len(m.Parts) > 0 {
				blocks, err := media.encode(m)
				if err != nil {
					return nil, err
				}
				out = blocks
			}
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  out,
			})
		case "native":
			// The provider's own item, as it was written, such as a configuration_update.
			if m.Native["type"] == "configuration_update" {
				// A fixed effort and a persistent turn boundary must never cross modes.
				reasoning := httpcall.Object(m.Native["reasoning"])
				persistent := httpcall.Object(reasoning["experimental"])["persistent"] != nil
				if persistent != (req.ReasoningMode == protocol.ReasoningPersistent) {
					continue
				}
			}
			input = append(input, m.Native)
		case "assistant":
			if m.Assistant != nil {
				for _, item := range m.Assistant.Content {
					// Drop only the incompatible reasoning. Visible output, phase, tool
					// calls and sealed compactions are still part of the conversation.
					if item["type"] == "reasoning" && !model.Reads(m.Assistant.Model) {
						continue
					}
					if isTimingItem(item) && req.ReasoningMode != protocol.ReasoningPersistent {
						continue
					}
					if isVideoItem(item) && !media.takesVideo {
						continue
					}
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
	input = media.flush(input)
	if media.inlineBytes >= 512<<20 {
		return nil, httpcall.Fail(httpcall.InvalidRequest, "Inline images and audio must total less than 512 MiB. Start a new conversation with fewer clips.")
	}
	if req.Compact && !threshold {
		input = append(input, compactionTrigger)
	}
	return input, nil
}

func persistentReasoning() map[string]any {
	return map[string]any{"experimental": map[string]any{"persistent": map[string]any{"deadline": "24h"}}}
}

// PersistentTurnUpdate starts a fresh window after a completed turn was compacted.
func (p *Provider) PersistentTurnUpdate() map[string]any {
	return map[string]any{"type": "configuration_update", "reasoning": persistentReasoning()}
}

// ReasoningChange is the item that changes the reasoning level from where it is in the input on
// ([HAR-033]). The request's own level then stays what it was, and what OpenAI keeps of the
// conversation stays good. A plan's calls refuse it, so ChatGPT has none.
func (p *Provider) ReasoningChange(model string, level protocol.Reasoning) map[string]any {
	m, _ := description.Model(model)
	return map[string]any{
		"type":      "configuration_update",
		"reasoning": map[string]any{"effort": m.Level(level)},
	}
}

var _ providers.ReasoningChanger = (*Provider)(nil)

// ToolsChange is the item that gives the model tools from where it is in a conversation on:
// the tools the call was sent with stay as they were, and so does the reasoning bound to them.
func (p *Provider) ToolsChange(_ string, tools []providers.ToolSpec) map[string]any {
	return AdditionalTools(tools)
}

// AdditionalTools declares client functions in the conversation input.
func AdditionalTools(tools []providers.ToolSpec) map[string]any {
	return map[string]any{"type": "additional_tools", "role": "developer", "tools": functionTools(tools)}
}

var _ providers.ToolsChanger = (*Provider)(nil)

// functionTools are tools as the Responses API takes them.
func functionTools(specs []providers.ToolSpec) []map[string]any {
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
// search, video and the clock where enabled. The tools it was sent with stay as they were.
func allowedTools(names []string, webSearch, video, clock bool) any {
	allowed := make([]map[string]any, 0, len(names)+1)
	for _, name := range names {
		allowed = append(allowed, map[string]any{"type": "function", "name": name})
	}
	if webSearch {
		allowed = append(allowed, map[string]any{"type": "web_search"})
	}
	if video {
		allowed = append(allowed, map[string]any{"type": "video_read"})
	}
	if clock {
		allowed = append(allowed, map[string]any{"type": "clock"})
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
func ReasoningOptions(req providers.GenerateRequest, m protocol.ProviderModel) map[string]any {
	opts := map[string]any{
		"store":               false,
		"include":             []string{"reasoning.encrypted_content"},
		"parallel_tool_calls": true,
	}
	if req.ReasoningMode == protocol.ReasoningPersistent {
		opts["reasoning"] = persistentReasoning()
	} else if effort := m.Level(req.Reasoning); effort != "" {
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

func isTimingItem(item map[string]any) bool {
	switch item["type"] {
	case "reasoning_deadline", "current_time_reminder", "clock_call", "clock_call_output":
		return true
	}
	return false
}

// CompactedItems keeps the sealed replacement and its timing state in response order.
// On a plan the server compacts before answering. Only the first compaction applies.
func CompactedItems(msg protocol.AssistantMessage, first bool) (protocol.AssistantMessage, bool) {
	var items []map[string]any
	found := false
	for _, item := range msg.Content {
		if item["type"] == "compaction" {
			if found {
				return protocol.AssistantMessage{}, false
			}
			found = true
			items = append(items, item)
			if first {
				break
			}
		} else if !first && isTimingItem(item) {
			items = append(items, item)
		}
	}
	if !found {
		return protocol.AssistantMessage{}, false
	}
	msg.Content = items
	return msg, true
}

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
		case "video_metadata_call", "video_read_call":
			model, _ := description.Model(msg.Model)
			if msg.Provider != "openai" || !model.Takes(protocol.InputVideo) || item["execution"] != "client" || (typ == "video_read_call" && item["status"] != "completed") {
				continue
			}
			id, _ := item["call_id"].(string)
			args, _ := json.Marshal(item)
			calls = append(calls, protocol.ToolCall{ID: id, Name: "@" + typ, Arguments: args, NativeVideo: true})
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
		Format:   apiFormat,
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

func resolveBase(custom, fallback string) string {
	if custom != "" {
		return strings.TrimRight(custom, "/")
	}
	return fallback
}

// Responses allows audio and video only in user content. Keep parallel tool outputs together
// and follow them with one labeled user message, including during stateless replay.
type responseMedia struct {
	takesAudio  bool
	takesVideo  bool
	inlineBytes int64
	pcmBytes    int
	toolMedia   []map[string]any
}

func (a *responseMedia) flush(input []map[string]any) []map[string]any {
	if len(a.toolMedia) > 0 {
		input = append(input, map[string]any{"role": "user", "content": a.toolMedia})
		a.toolMedia = nil
	}
	return input
}

func (a *responseMedia) encode(m providers.ConversationMessage) ([]map[string]any, error) {
	blocks := make([]map[string]any, 0, len(m.Parts))
	for _, p := range m.Parts {
		switch p.Type {
		case "text":
			blocks = append(blocks, map[string]any{"type": "input_text", "text": p.Text})
		case "video":
			if !a.takesVideo || (p.MediaType != "video/mp4" && p.MediaType != "video/webm") || p.Data != "" || p.URL != "" || len(p.Blob) == 0 || len(p.Blob) > 64 {
				return nil, httpcall.Fail(httpcall.InvalidRequest, "Expected a supported client video reference")
			}
			block := map[string]any{"type": "input_video_reference", "video_id": p.Blob, "execution": "client"}
			blocks = a.attach(m, blocks, block)
		case "audio":
			if !a.takesAudio || p.URL != "" {
				return nil, httpcall.Fail(httpcall.InvalidRequest, "This request does not support the supplied audio source")
			}
			raw, err := kit.DecodeAudio(p.MediaType, p.SampleRate, p.Data)
			if err != nil {
				return nil, httpcall.Fail(httpcall.InvalidRequest, err.Error())
			}
			block := map[string]any{"type": "input_audio", "audio_url": "data:" + p.MediaType + ";base64," + p.Data}
			if p.MediaType == "audio/pcm" {
				a.pcmBytes += len(raw)
				if a.pcmBytes > 64<<20 {
					return nil, httpcall.Fail(httpcall.InvalidRequest, "Audio exceeds 64 MiB across the conversation")
				}
				block["format"] = map[string]any{"type": "audio/pcm", "sample_rate": p.SampleRate}
			}
			a.inlineBytes += int64(len(block["audio_url"].(string)))
			blocks = a.attach(m, blocks, block)
		case "image":
			if p.Data != "" {
				mt := p.MediaType
				if mt == "" {
					mt = "image/png"
				}
				a.inlineBytes += int64(len("data:;base64,") + len(mt) + len(p.Data))
				blocks = append(blocks, map[string]any{
					"type":      "input_image",
					"image_url": "data:" + mt + ";base64," + p.Data,
				})
			} else if p.URL != "" {
				if strings.HasPrefix(p.URL, "data:") {
					a.inlineBytes += int64(len(p.URL))
				}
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
	return blocks, nil
}
