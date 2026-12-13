// Package responses reads answers in the Responses format, which OpenAI, ChatGPT and
// Fireworks share: a response read into an answer, a stream of events made into a
// response, and a failure, from an answer that is not 2xx or from a response that failed.
package responses

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/httpcall"
	"github.com/acentricai/acentric-runtime/internal/providers/pricing"
)

// Profile is what one provider changes about reading the format.
type Profile struct {
	// ID is the provider's, as its answers are stored with; Label names it in a failure.
	ID, Label string
	// Format is the shape its answers are stored in.
	Format protocol.Format
	// Pricing is each model's prices.
	Pricing map[string]*protocol.ModelPrice
	// Served is what a response says of how it was served, by the field that says it, and
	// when; nil for a provider whose prices are not multiplied by it.
	Served func(response map[string]any) (map[string]string, time.Time)
	// SearchPrice is what one search of the provider's own web search costs, in dollars, when
	// HasSearchPrice.
	SearchPrice    float64
	HasSearchPrice bool
	// Classify is the provider's own reading of a failure the format does not know, or nil.
	// It is given what the failure says, and the message the failure would have.
	Classify func(f Failure, message string) *providers.ProviderError
}

// Failure is what a profile is shown of a failure.
type Failure struct {
	// Status is 0 for a response that failed and came with HTTP 200.
	Status              int
	Code, Type, Message string
	// ResetsAt is when a plan's used-up limit resets, in Unix seconds, where the failure says.
	ResetsAt int64
}

// ReadUsage is usage as the format reports it: `input_tokens` is every prompt token, cached
// ones among them.
func ReadUsage(raw map[string]any) protocol.Usage {
	details := httpcall.Object(raw["input_tokens_details"])
	total := httpcall.Tokens(raw["input_tokens"])
	read := httpcall.Tokens(details["cached_tokens"])
	written := httpcall.Tokens(details["cache_write_tokens"])
	input := 0
	if read+written <= total {
		input = total - read - written
	}
	return protocol.Usage{
		TotalInput: total,
		Input:      input,
		CacheRead:  read,
		CacheWrite: written,
		Output:     httpcall.Tokens(raw["output_tokens"]),
		Reasoning:  httpcall.Tokens(httpcall.Object(raw["output_tokens_details"])["reasoning_tokens"]),
	}
}

// cacheWrite is how `cache_write_tokens_details` names the tokens written at a retention.
var cacheWrite = regexp.MustCompile(`^ttl_(.+)_tokens$`)

// Writes are the tokens written to the cache at each retention, from
// `input_tokens_details.cache_write_tokens_details`.
func Writes(raw map[string]any) map[string]int {
	details := httpcall.Object(httpcall.Object(raw["input_tokens_details"])["cache_write_tokens_details"])
	at := map[string]int{}
	for k, v := range details {
		if m := cacheWrite.FindStringSubmatch(k); m != nil {
			at[m[1]] = httpcall.Tokens(v)
		}
	}
	return at
}

// refused says the output holds a refusal.
func refused(items []map[string]any) bool {
	for _, item := range items {
		if item["type"] != "message" {
			continue
		}
		parts, _ := item["content"].([]any)
		for _, part := range parts {
			if httpcall.Object(part)["type"] == "refusal" {
				return true
			}
		}
	}
	return false
}

// StopReason is why a response stopped. The format has no reason for stopping: it has a status,
// and the output shows the rest.
func StopReason(status, incomplete string, items []map[string]any) providers.StopReason {
	if status == "incomplete" {
		if incomplete == string(providers.StopDeadline) {
			return providers.StopDeadline
		}
		if incomplete == "content_filter" {
			return providers.StopContentFilter
		}
		return providers.StopLength
	}
	for _, item := range items {
		if item["type"] == "function_call" {
			return providers.StopToolUse
		}
	}
	if refused(items) {
		return providers.StopRefusal
	}
	for _, item := range items {
		if item["type"] == "message" && item["phase"] != "commentary" {
			return providers.StopEnd
		}
	}
	// Work with no answer at its end (the provider's own calls, word of progress) goes on when
	// sent back.
	if len(items) == 0 {
		return providers.StopEnd
	}
	return providers.StopPauseTurn
}

// ReadAnswer reads a response into an answer, stored under the model the step asked for.
func ReadAnswer(p Profile, model string, body any) (providers.GenerateResult, error) {
	response := httpcall.Object(body)
	if response == nil {
		return providers.GenerateResult{}, httpcall.Fail(httpcall.InvalidResponse, p.Label+" did not answer with a response")
	}
	// A failure can come with HTTP 200, as a response that failed or as an error alone.
	if errVal, has := response["error"]; response["status"] == "failed" || (has && errVal != nil) {
		return providers.GenerateResult{}, FailedResponse(p, errVal)
	}
	output, isList := response["output"].([]any)
	if response["object"] != "response" || !isList {
		return providers.GenerateResult{}, httpcall.Fail(httpcall.InvalidResponse, p.Label+" did not answer with a response")
	}
	status := httpcall.String(response["status"])
	if status != "completed" && status != "incomplete" {
		return providers.GenerateResult{}, httpcall.Fail(httpcall.InvalidResponse,
			fmt.Sprintf("%s answered with a response that is %v, not finished", p.Label, response["status"]))
	}
	items := make([]map[string]any, 0, len(output))
	searches := 0
	for _, raw := range output {
		if item := httpcall.Object(raw); item != nil {
			items = append(items, item)
			// Each search of the provider's own web search is charged for, and the usage does
			// not count them.
			if item["type"] == "web_search_call" {
				searches++
			}
		}
	}
	result := providers.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			ID:       httpcall.String(response["id"]),
			Provider: p.ID,
			Format:   p.Format,
			Model:    model,
			Content:  items,
		},
		StopReason: StopReason(status, httpcall.String(httpcall.Object(response["incomplete_details"])["reason"]), items),
	}
	if raw := httpcall.Object(response["usage"]); raw != nil {
		result.Usage = ReadUsage(raw)
		result.Usage.WebSearches = searches
		prices := p.Pricing[model]
		if prices == nil {
			prices = p.Pricing[httpcall.String(response["model"])]
		}
		opts := pricing.Options{Writes: Writes(raw), WebSearchUSD: p.SearchPrice, HasWebSearchFee: p.HasSearchPrice}
		if p.Served != nil {
			opts.Served, opts.ServedAt = p.Served(response)
		}
		result.Usage.Cost = pricing.Estimate(result.Usage, prices, opts)
	}
	return result, nil
}

// lastEvents end a response, with the status each means when the response does not say.
var lastEvents = map[string]string{
	"response.completed": "completed",
	// An older name for the same, as some servers still send it.
	"response.done":       "completed",
	"response.incomplete": "incomplete",
	"response.failed":     "failed",
}

// Assemble makes the events of a stream into the one response a call gives, as if it had come
// as JSON. The last event carries the response but not always its output: each finished item
// comes in its own `response.output_item.done`, so the output is those, in the order of their
// `output_index`.
func Assemble(p Profile, text []byte) (map[string]any, error) {
	events, err := httpcall.Events(text, p.Label)
	if err != nil {
		return nil, err
	}
	type done struct {
		index int
		item  any
	}
	var items []done
	for _, event := range events {
		typ := httpcall.String(event["type"])
		if item, ok := event["item"]; typ == "response.output_item.done" && ok {
			index := len(items)
			if at, isNumber := event["output_index"].(float64); isNumber {
				index = int(at)
			}
			items = append(items, done{index, item})
			continue
		}
		if typ == "error" {
			// An error in place of a response: what is left of the stream says nothing more.
			errVal := event["error"]
			if httpcall.Object(errVal) == nil {
				rest := map[string]any{}
				for k, v := range event {
					if k != "type" && k != "sequence_number" {
						rest[k] = v
					}
				}
				errVal = rest
			}
			return map[string]any{"object": "response", "status": "failed", "error": errVal}, nil
		}
		status, last := lastEvents[typ]
		if !last {
			continue
		}
		response := map[string]any{}
		for k, v := range httpcall.Object(event["response"]) {
			response[k] = v
		}
		given, isList := response["output"].([]any)
		if len(items) > 0 || !isList {
			sort.SliceStable(items, func(i, j int) bool { return items[i].index < items[j].index })
			given = make([]any, len(items))
			for i, it := range items {
				given[i] = it.item
			}
		}
		response["object"] = "response"
		response["output"] = given
		if _, said := response["status"].(string); !said {
			response["status"] = status
		}
		return response, nil
	}
	// Most likely the connection was lost on the way: the call is worth making again.
	failure := httpcall.Fail(httpcall.InvalidResponse, p.Label+"'s stream ended before its response did")
	failure.Retryable = true
	return nil, failure
}

var policyCodes = map[string]bool{
	"bio_policy":                     true,
	"cyber_policy":                   true,
	"misalignment_policy_violation":  true,
	"image_content_policy_violation": true,
}

var quotaCodes = map[string]bool{
	"insufficient_quota":                true,
	"credit_balance_exhausted":          true,
	"organization_spend_limit_exceeded": true,
	"api_key_spend_limit_exceeded":      true,
	"project_spend_limit_exceeded":      true,
	"organization_usage_limit_exceeded": true,
}

var kindByCode = map[string]httpcall.Kind{
	"context_length_exceeded":     httpcall.ContextOverflow,
	"model_not_found":             httpcall.NotFound,
	"previous_response_not_found": httpcall.NotFound,
	"rate_limit_exceeded":         httpcall.RateLimited,
	"slow_down":                   httpcall.RateLimited,
	"server_is_overloaded":        httpcall.Overloaded,
	"server_error":                httpcall.ProviderError,
	"invalid_api_key":             httpcall.Auth,
}

func kindForCode(f Failure) (httpcall.Kind, bool) {
	if policyCodes[f.Code] {
		return httpcall.Policy, true
	}
	if quotaCodes[f.Code] || f.Type == "insufficient_quota" {
		return httpcall.Quota, true
	}
	kind, ok := kindByCode[f.Code]
	return kind, ok
}

func fieldsOf(detail any) Failure {
	obj := httpcall.Object(detail)
	f := Failure{Message: httpcall.String(obj["message"]), Type: httpcall.String(obj["type"])}
	if at, ok := obj["resets_at"].(float64); ok && at > 0 {
		f.ResetsAt = int64(at)
	}
	switch code := obj["code"].(type) {
	case string:
		f.Code = code
	case float64:
		f.Code = strconv.FormatFloat(code, 'f', -1, 64)
	}
	return f
}

// validationErrors is a list of what is wrong with a request, as some servers write it:
// `[{ loc, msg }]`.
func validationErrors(list []any) Failure {
	var said []string
	for _, raw := range list {
		entry := httpcall.Object(raw)
		if entry == nil {
			continue
		}
		var where []string
		loc, _ := entry["loc"].([]any)
		for _, part := range loc {
			if part != "body" {
				where = append(where, fmt.Sprint(part))
			}
		}
		msg := httpcall.String(entry["msg"])
		text := msg
		if len(where) > 0 {
			text = strings.Join(where, ".") + ": " + msg
		}
		if text != "" {
			said = append(said, text)
		}
	}
	return Failure{Message: strings.Join(said, "; ")}
}

// readError is the error in an answer. Besides the format's `{ error: {...} }`, some servers
// answer `{ detail }`: a message, an error, or a list of what is wrong with the request.
func readError(body any) Failure {
	obj := httpcall.Object(body)
	if _, hasError := obj["error"]; !hasError {
		if detail, ok := obj["detail"]; ok {
			switch d := detail.(type) {
			case string:
				return Failure{Message: d}
			case []any:
				return validationErrors(d)
			default:
				return fieldsOf(d)
			}
		}
	}
	if errVal, ok := obj["error"]; ok {
		return fieldsOf(errVal)
	}
	return fieldsOf(body)
}

// HTTPFailure reads an answer that is not 2xx.
func HTTPFailure(p Profile, answer httpcall.Answer) error {
	body := answer.JSON()
	f := readError(body)
	f.Status = answer.Status
	message := f.Message
	if message == "" && body == nil && len(answer.Text) > 0 {
		message = httpcall.Shown(answer.Text)
	}
	if message == "" {
		message = fmt.Sprintf("the %s call failed with HTTP %d", p.Label, answer.Status)
	}
	failure := p.classify(f, message)
	if failure == nil {
		kind, ok := kindForCode(f)
		if !ok {
			kind = httpcall.KindForStatus(answer.Status)
		}
		failure = httpcall.Fail(kind, message)
	}
	failure.RetryAfterMs = httpcall.RetryAfter(answer.Header)
	return failure
}

// FailedResponse reads a response whose status is `failed`, or an error that came with HTTP 200.
func FailedResponse(p Profile, errVal any) error {
	f := readError(map[string]any{"error": errVal})
	message := f.Message
	if message == "" {
		message = fmt.Sprintf("the %s response failed", p.Label)
	}
	if failure := p.classify(f, message); failure != nil {
		return failure
	}
	kind, ok := kindForCode(f)
	if !ok {
		kind = httpcall.ProviderError
		if f.Code != "" {
			kind = httpcall.InvalidRequest
		}
	}
	return httpcall.Fail(kind, message)
}

func (p Profile) classify(f Failure, message string) *providers.ProviderError {
	if p.Classify == nil {
		return nil
	}
	return p.Classify(f, message)
}
