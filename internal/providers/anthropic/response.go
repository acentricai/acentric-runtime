package anthropic

import (
	"fmt"
	"net/http"
	"regexp"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/httpcall"
	"github.com/acentricai/acentric-runtime/internal/providers/pricing"
)

// billedRefusals are the only kinds of refusal before any output that are charged for.
var billedRefusals = map[string]bool{"bio": true, "frontier_llm": true, "reasoning_extraction": true}

// readAnswer reads a message of Anthropic's into an answer. The answer is stored under the
// model the step asked for, whichever name Anthropic served it under.
func readAnswer(model string, body map[string]any) (providers.GenerateResult, error) {
	rawContent, ok := body["content"].([]any)
	if body["type"] != "message" || !ok {
		return providers.GenerateResult{}, httpcall.Fail(httpcall.InvalidResponse, "Anthropic did not answer with a message")
	}
	content := make([]map[string]any, 0, len(rawContent))
	for _, block := range rawContent {
		if b := httpcall.Object(block); b != nil {
			content = append(content, b)
		}
	}
	served := httpcall.String(body["model"])
	if served == "" {
		served = model
	}
	stop, known := stopReasons[httpcall.String(body["stop_reason"])]
	if !known {
		stop = providers.StopEnd
	}
	result := providers.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			ID:       httpcall.String(body["id"]),
			Provider: "anthropic",
			Format:   apiFormat,
			Model:    model,
			Content:  content,
		},
		StopReason: stop,
	}
	if raw := httpcall.Object(body["usage"]); raw != nil {
		result.Usage = readUsage(raw)
		if !freeRefusal(body) {
			result.Usage.Cost = estimate(raw, served, result.Usage.WebSearches)
		}
	}
	return result, nil
}

// counts are the tokens of one sampling. `input_tokens` is only what was not cached.
func counts(raw map[string]any) protocol.Usage {
	input := httpcall.Tokens(raw["input_tokens"])
	read := httpcall.Tokens(raw["cache_read_input_tokens"])
	written := httpcall.Tokens(raw["cache_creation_input_tokens"])
	return protocol.Usage{
		TotalInput: input + read + written,
		Input:      input,
		CacheRead:  read,
		CacheWrite: written,
		Output:     httpcall.Tokens(raw["output_tokens"]),
	}
}

// sampling is one sampling of a request that sampled more than once: together they are the
// whole bill.
type sampling struct {
	model string
	usage protocol.Usage
	// writes are what was written to the cache at each retention; known is false when the
	// writes are not told apart.
	writes map[string]int
	known  bool
}

// cacheWrite is how `cache_creation` names the tokens written at a retention.
var cacheWrite = regexp.MustCompile(`^ephemeral_(.+)_input_tokens$`)

// writes are the tokens written to the cache at each retention, from `cache_creation`.
func writes(raw map[string]any) (map[string]int, bool) {
	if httpcall.Tokens(raw["cache_creation_input_tokens"]) == 0 {
		return nil, true
	}
	split := httpcall.Object(raw["cache_creation"])
	if split == nil {
		return nil, false
	}
	at := map[string]int{}
	for k, v := range split {
		if m := cacheWrite.FindStringSubmatch(k); m != nil {
			at[m[1]] = httpcall.Tokens(v)
		}
	}
	return at, true
}

// samplings are a request's samplings, or nil when it sampled once.
func samplings(raw map[string]any) []sampling {
	iterations, _ := raw["iterations"].([]any)
	var each []sampling
	for _, it := range iterations {
		iteration := httpcall.Object(it)
		if iteration == nil {
			continue
		}
		at, known := writes(iteration)
		each = append(each, sampling{
			model:  httpcall.String(iteration["model"]),
			usage:  counts(iteration),
			writes: at,
			known:  known,
		})
	}
	return each
}

// readUsage is a call's usage: every sampling of it counted, its thinking and its searches.
// Usage is what a message's usage says, with its cost at the API's prices for the model that
// served it. Claude's plan reads its answers' usage with it.
func Usage(raw map[string]any, served string) protocol.Usage {
	usage := readUsage(raw)
	usage.Cost = estimate(raw, served, usage.WebSearches)
	return usage
}

func readUsage(raw map[string]any) protocol.Usage {
	usage := counts(raw)
	if each := samplings(raw); len(each) > 0 {
		usage = protocol.Usage{}
		for _, one := range each {
			usage.TotalInput += one.usage.TotalInput
			usage.Input += one.usage.Input
			usage.CacheRead += one.usage.CacheRead
			usage.CacheWrite += one.usage.CacheWrite
			usage.Output += one.usage.Output
		}
	}
	usage.Reasoning = httpcall.Tokens(httpcall.Object(raw["output_tokens_details"])["thinking_tokens"])
	usage.WebSearches = httpcall.Tokens(httpcall.Object(raw["server_tool_use"])["web_search_requests"])
	return usage
}

// servedFields are the fields of usage that say how a call was served, which a model's price
// can be multiplied by.
var servedFields = []string{"service_tier", "inference_geo", "speed"}

// estimate is the cost, each sampling at its own model's prices, with each search of
// Anthropic's web search. It is nil when a part has no price.
func estimate(raw map[string]any, served string, searches int) *protocol.Cost {
	how := map[string]string{}
	for _, f := range servedFields {
		how[f] = httpcall.String(raw[f])
	}
	each := samplings(raw)
	if len(each) == 0 {
		at, known := writes(raw)
		each = []sampling{{usage: counts(raw), writes: at, known: known}}
	}
	total := 0.0
	for _, one := range each {
		model := one.model
		if model == "" {
			model = served
		}
		if !one.known {
			return nil
		}
		cost := pricing.Estimate(one.usage, modelPricing[model], pricing.Options{Served: how, Writes: one.writes})
		if cost == nil {
			return nil
		}
		total += cost.USD
	}
	total += float64(searches) * webSearchPrice
	return &protocol.Cost{USD: total, Source: protocol.CostEstimated}
}

// freeRefusal is a refusal before any output, of a kind Anthropic does not charge for.
func freeRefusal(body map[string]any) bool {
	content, _ := body["content"].([]any)
	if body["stop_reason"] != "refusal" || len(content) > 0 {
		return false
	}
	category, ok := httpcall.Object(body["stop_details"])["category"].(string)
	return !ok || !billedRefusals[category]
}

var kindByType = map[string]httpcall.Kind{
	"authentication_error": httpcall.Auth,
	"permission_error":     httpcall.Auth,
	"billing_error":        httpcall.Quota,
	"not_found_error":      httpcall.NotFound,
	"rate_limit_error":     httpcall.RateLimited,
	// Larger than a request may be, in bytes: what makes it smaller is what makes one too long shorter.
	"request_too_large": httpcall.ContextOverflow,
	"overloaded_error":  httpcall.Overloaded,
	"timeout_error":     httpcall.Timeout,
	"api_error":         httpcall.ProviderError,
}

var (
	tooLong      = regexp.MustCompile(`(?i)^prompt is too long`)
	boundElse    = regexp.MustCompile(`(?i)bound to a different conversation`)
	usedUp       = regexp.MustCompile(`(?i)reached your specified (workspace )?API usage limits|credit balance is too low`)
	spendLimited = "enforced_spend_limit_reached"
)

func classify(status int, typ, message, code string) httpcall.Kind {
	// A spending limit for the month: a rate limit that lasts until the next.
	if code == spendLimited {
		return httpcall.Quota
	}
	if message != "" && typ == "invalid_request_error" {
		switch {
		case tooLong.MatchString(message):
			return httpcall.ContextOverflow
		// What a model whose thinking is tied to what came before it says when that has changed.
		case boundElse.MatchString(message):
			return httpcall.StaleReasoning
		case usedUp.MatchString(message):
			return httpcall.Quota
		}
	}
	if kind, ok := kindByType[typ]; ok {
		return kind
	}
	// From before the API read the request: it is too large.
	if status == http.StatusRequestEntityTooLarge {
		return httpcall.ContextOverflow
	}
	return httpcall.KindForStatus(status)
}

// httpFailure reads a failure of Anthropic's: `{ type: "error", error: { type, message,
// details? } }`, or, from before its API read the request, other shapes or text.
func httpFailure(status int, headers http.Header, body any, text []byte) error {
	errObj := httpcall.Object(httpcall.Object(body)["error"])
	typ := httpcall.String(errObj["type"])
	message := httpcall.String(errObj["message"])
	code := httpcall.String(httpcall.Object(errObj["details"])["error_code"])
	shown := message
	if shown == "" && body == nil && len(text) > 0 {
		shown = httpcall.Shown(text)
	}
	if shown == "" {
		shown = fmt.Sprintf("the Anthropic call failed with HTTP %d", status)
	}
	failure := httpcall.Fail(classify(status, typ, message, code), shown)
	failure.RetryAfterMs = httpcall.RetryAfter(headers)
	// Anthropic says itself, at times, whether the call is worth making again.
	switch headers.Get("x-should-retry") {
	case "true":
		failure.Retryable = true
	case "false":
		failure.Retryable = false
	}
	return failure
}
