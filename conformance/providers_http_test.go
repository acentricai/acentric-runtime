package conformance_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// standIn is a provider's API that answers each call as the test says, and keeps what each call
// was sent.
type standIn struct {
	mu      sync.Mutex
	answer  func(w http.ResponseWriter, r *http.Request, body map[string]any)
	bodies  []map[string]any
	headers []http.Header
	server  *httptest.Server
}

func newStandIn(t *testing.T) *standIn {
	s := &standIn{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.bodies = append(s.bodies, body)
		s.headers = append(s.headers, r.Header.Clone())
		answer := s.answer
		s.mu.Unlock()
		answer(w, r, body)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *standIn) answers(f func(w http.ResponseWriter, r *http.Request, body map[string]any)) {
	s.mu.Lock()
	s.answer = f
	s.mu.Unlock()
}

func (s *standIn) last() (map[string]any, http.Header) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[len(s.bodies)-1], s.headers[len(s.headers)-1]
}

func writeStatus(w http.ResponseWriter, status int, headers map[string]string, body string) {
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func TestProviderCallLimitsAndRetryAfter(t *testing.T) {

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	harness.SetProviderStreamIdle(t, 300*time.Millisecond)
	api := newStandIn(t)
	hi := []harness.TurnMessage{{Role: "user", Text: "hi"}}
	call := func() (harness.GenerateTurnResult, *harness.ProviderError) {
		return rt.ProviderGenerate(t, harness.GenerateParams{
			Provider: "anthropic", APIKey: "k", BaseURL: api.server.URL, Model: "claude-sonnet-5-5", Messages: hi,
		})
	}

	// A stream that goes quiet is given up, as a network failure worth making again.
	api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"content\":[]}}\n\n"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	})
	began := time.Now()
	_, pe := call()
	if pe == nil || pe.Kind != protocol.FailureNetwork || !pe.Retryable || !strings.Contains(pe.Message, "sent nothing for") {
		t.Fatalf("expected a quiet stream to fail as network, retryable, got %+v", pe)
	}
	if time.Since(began) > 5*time.Second {
		t.Fatalf("a quiet stream was waited for %v", time.Since(began))
	}

	// A stream that keeps sending is not given up, however long it takes in all.
	api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.Header().Set("Content-Type", "text/event-stream")
		events := harness.AnthropicStream(t, `{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"slow but sure"}],"usage":{"input_tokens":5,"output_tokens":3}}`)
		for i := 0; i < 8; i++ {
			_, _ = w.Write([]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n"))
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
		_, _ = w.Write([]byte(events))
	})
	res, pe := call()
	if pe != nil || rt.ProviderRead(t, "anthropic", res.Message).Text != "slow but sure" {
		t.Fatalf("expected a slow stream that keeps sending to be read whole, got %+v %+v", res, pe)
	}

	// A call its caller cancels ends with the cancellation, not a failure of the provider's.
	api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err := rt.ProviderGenerateRaw(t, harness.GenerateParams{
		Provider: "anthropic", Model: "claude-sonnet-5-5", APIKey: "k", BaseURL: api.server.URL, Messages: hi, Context: ctx,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a cancelled call to end with the cancellation, got %v", err)
	}

	// An event that is not JSON fails the call, worth making again, whatever came around it.
	api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {not json\n\n" + harness.AnthropicStream(t, `{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"ok"}]}`)))
	})
	if _, pe := call(); pe == nil || pe.Kind != protocol.FailureOther || !pe.Retryable {
		t.Fatalf("expected an event that is not JSON to fail as other, retryable, got %+v", pe)
	}

	// How long to wait: retry-after-ms, then retry-after in seconds or as an HTTP date.
	for _, c := range []struct {
		headers  map[string]string
		min, max int64
	}{
		{map[string]string{"retry-after-ms": "1500", "retry-after": "9"}, 1500, 1500},
		{map[string]string{"retry-after": "2.5"}, 2500, 2500},
		{map[string]string{"retry-after": time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)}, 25_000, 31_000},
	} {
		api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			writeStatus(w, http.StatusTooManyRequests, c.headers, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
		})
		_, pe := call()
		if pe == nil || pe.Kind != protocol.FailureRateLimit || pe.RetryAfterMs < c.min || pe.RetryAfterMs > c.max {
			t.Fatalf("headers %v: expected RetryAfterMs in [%d, %d], got %+v", c.headers, c.min, c.max, pe)
		}
	}

	// A key is checked against the list of models: a failure there that is not a refusal of
	// the key is the provider's.
	models := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") == "refused" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer models.Close()
	modelsURL := models.URL
	for key, want := range map[string]int{"refused": http.StatusUnprocessableEntity, "down": http.StatusUnprocessableEntity} {
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
			Provider: "anthropic", Name: "check-" + key, APIKey: key, BaseURL: &modelsURL,
		}, "", nil)
		if resp.StatusCode != want {
			t.Fatalf("key %q: expected %d, got %d", key, want, resp.StatusCode)
		}
	}
	unreachable := "http://127.0.0.1:1"
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "openai", Name: "check-unreachable", APIKey: "k", BaseURL: &unreachable,
	}, "", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected an unreachable provider to be 503 unavailable, got %d", resp.StatusCode)
	}
}

func responseJSON(extra string) string {
	return `{"id":"resp_9","object":"response","status":"completed","model":"gpt-6.2-sol-2026-10-01",` + extra + `}`
}

func TestAstraResponsesRequests(t *testing.T) {
	harness.Spec(t, "CGP-003")
	api := newStandIn(t)
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		ChatGPT: &harness.ChatGPTOptions{Issuer: api.server.URL, APIBaseURL: api.server.URL},
	})
	api.answers(func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		const reply = `{"object":"response","model":"gpt-6.3-astra","status":"completed","output":[` +
			`{"type":"web_search_call","id":"ws_1"},` +
			`{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{}"}],` +
			`"usage":{"input_tokens":1000,"output_tokens":100}}`
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + `{"type":"response.completed","response":` + reply + "}\n\n"))
			return
		}
		writeStatus(w, http.StatusOK, nil, reply)
	})
	for _, provider := range []string{"openai", "chatgpt"} {
		t.Run(provider, func(t *testing.T) {
			for _, effort := range []protocol.Reasoning{"low", "medium", "high", "xhigh", "max"} {
				result, pe := rt.ProviderGenerate(t, harness.GenerateParams{
					Provider: provider, APIKey: "k", BaseURL: api.server.URL, Model: "gpt-6.3-astra", Reasoning: effort,
					Messages: []harness.TurnMessage{{Role: "user", Text: "hello"}}, WebSearch: true,
					Tools: []harness.ToolDef{{Name: "lookup", Schema: map[string]any{"type": "object"}}},
				})
				if pe != nil || result.StopReason != "tool_use" || result.Message.Model != "gpt-6.3-astra" {
					t.Fatalf("%s: unexpected result %+v, error %+v", effort, result, pe)
				}
				const wantUSD = (1000*8+100*40)/1e6 + 0.01 // One web search.
				if cost := result.Usage.Cost; cost == nil || math.Abs(cost.USD-wantUSD) > 1e-12 {
					t.Fatalf("Astra with one search: expected $0.022, got %+v", cost)
				}
				body, _ := api.last()
				reasoning, _ := body["reasoning"].(map[string]any)
				if body["model"] != "gpt-6.3-astra" || body["store"] != false || (body["stream"] == true) != (provider == "chatgpt") || body["service_tier"] != nil {
					t.Fatalf("%s: unexpected request %+v", effort, body)
				}
				if reasoning["mode"] != nil || reasoning["effort"] != string(effort) || reasoning["context"] != "all_turns" || reasoning["summary"] != "auto" {
					t.Fatalf("%s: unexpected reasoning %+v", effort, reasoning)
				}
				tools, _ := body["tools"].([]any)
				if provider == "chatgpt" {
					input := body["input"].([]any)
					item := input[0].(map[string]any)
					if len(tools) != 1 || tools[0].(map[string]any)["type"] != "web_search" || item["type"] != "additional_tools" || item["role"] != "developer" || item["tools"].([]any)[0].(map[string]any)["name"] != "lookup" {
						t.Fatalf("unexpected plan tools: %+v", body)
					}
				} else if len(tools) != 2 || tools[0].(map[string]any)["name"] != "lookup" || tools[1].(map[string]any)["type"] != "web_search" {
					t.Fatalf("unexpected tools: %v", tools)
				}
			}
		})
	}
}

func TestResponsesFormatAnswersAndFailures(t *testing.T) {

	api := newStandIn(t)
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{
		ChatGPT: &harness.ChatGPTOptions{Issuer: api.server.URL, APIBaseURL: api.server.URL},
	})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	hi := []harness.TurnMessage{{Role: "user", Text: "hi"}}
	call := func(provider, model string) (harness.GenerateTurnResult, *harness.ProviderError) {
		return rt.ProviderGenerate(t, harness.GenerateParams{
			Provider: provider, APIKey: "k", BaseURL: api.server.URL, Model: model, Messages: hi, SessionID: "sess-1",
		})
	}
	answer := func(status int, body string) {
		api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			writeStatus(w, status, nil, body)
		})
	}

	// Stored under the model asked for, with the response's id, priced by that model, the
	// cache writes counted apart.
	answer(200, responseJSON(`"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}],
		"usage":{"input_tokens":1000,"output_tokens":100,"input_tokens_details":{"cached_tokens":200,"cache_write_tokens":300}}`))
	res, pe := call("openai", "gpt-6.2-sol")
	if pe != nil {
		t.Fatalf("openai call failed: %+v", pe)
	}
	if res.Message.Model != "gpt-6.2-sol" || res.Message.ID != "resp_9" || res.StopReason != "stop" {
		t.Fatalf("expected the answer stored under gpt-6.2-sol with id resp_9, got model=%s id=%s stop=%s", res.Message.Model, res.Message.ID, res.StopReason)
	}
	if res.Usage.TotalInput != 1000 || res.Usage.Input != 500 || res.Usage.CacheRead != 200 || res.Usage.CacheWrite != 300 || res.Usage.Cost == nil {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}

	t.Run("A call can ask for its cache to be kept 12 hours", func(t *testing.T) {
		// gpt-6.2-sol: input 2, read 0.1, output 10 a million; a write is 1.25x the input at 30m
		// and 2.5x at 12h.
		for _, c := range []struct {
			retention, ttl string
			cost           float64
		}{
			{"12h", "ttl_12h_tokens", (500*2 + 200*0.1 + 300*5 + 100*10.0) / 1e6},
			{"30m", "ttl_30m_tokens", (500*2 + 200*0.1 + 300*2.5 + 100*10.0) / 1e6},
		} {
			answer(200, responseJSON(`"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}],
				"usage":{"input_tokens":1000,"output_tokens":100,"input_tokens_details":{"cached_tokens":200,"cache_write_tokens":300,
					"cache_write_tokens_details":{"`+c.ttl+`":300}}}`))
			res, pe := rt.ProviderGenerate(t, harness.GenerateParams{
				Provider: "openai", APIKey: "k", BaseURL: api.server.URL, Model: "gpt-6.2-sol", Messages: hi, SessionID: "sess-1",
				CacheRetention: c.retention,
			})
			if pe != nil {
				t.Fatalf("%s: %+v", c.retention, pe)
			}
			sent, _ := api.last()
			if opts, _ := sent["prompt_cache_options"].(map[string]any); opts["ttl"] != c.retention {
				t.Fatalf("expected prompt_cache_options.ttl %s, got %v", c.retention, sent["prompt_cache_options"])
			}
			if res.Usage.Cost == nil || math.Abs(res.Usage.Cost.USD-c.cost) > 1e-12 {
				t.Fatalf("%s: expected cost %v, got %+v", c.retention, c.cost, res.Usage.Cost)
			}
		}
		if _, pe := call("openai", "gpt-6.2-sol"); pe != nil {
			t.Fatal(pe)
		}
		if sent, _ := api.last(); sent["prompt_cache_options"] != nil {
			t.Fatalf("expected no prompt_cache_options when none is asked for, got %v", sent["prompt_cache_options"])
		}
		_, pe := rt.ProviderGenerate(t, harness.GenerateParams{
			Provider: "openai", APIKey: "k", BaseURL: api.server.URL, Model: "gpt-6.2-sol", Messages: hi, CacheRetention: "1h",
		})
		if pe == nil || pe.Kind != protocol.FailureInvalidRequest {
			t.Fatalf("expected a retention OpenAI does not keep to be invalid_request, got %+v", pe)
		}
	})

	t.Run("A call has to name its model", func(t *testing.T) {
		sent := func() int { api.mu.Lock(); defer api.mu.Unlock(); return len(api.bodies) }
		before := sent()
		for _, provider := range []string{"anthropic", "openai", "chatgpt", "fireworks"} {
			_, pe := rt.ProviderGenerate(t, harness.GenerateParams{Provider: provider, APIKey: "k", BaseURL: api.server.URL, Messages: hi})
			if pe == nil || pe.Kind != protocol.FailureInvalidRequest {
				t.Fatalf("%s: expected a call with no model to be invalid_request, got %+v", provider, pe)
			}
		}
		if sent() != before {
			t.Fatalf("expected nothing sent, got %d calls", sent()-before)
		}
	})
	t.Run("A call cannot ask how long its cache is kept", func(t *testing.T) {
		sent := func() int { api.mu.Lock(); defer api.mu.Unlock(); return len(api.bodies) }
		before := sent()
		for _, p := range []struct{ provider, model string }{{"chatgpt", "gpt-6.2-sol"}, {"fireworks", "accounts/fireworks/models/kimi-k3p1-pro"}} {
			_, pe := rt.ProviderGenerate(t, harness.GenerateParams{
				Provider: p.provider, APIKey: "k", BaseURL: api.server.URL, Model: p.model, Messages: hi, CacheRetention: "12h",
			})
			if pe == nil || pe.Kind != protocol.FailureInvalidRequest {
				t.Fatalf("%s: expected a retention to be invalid_request, got %+v", p.provider, pe)
			}
		}
		if sent() != before {
			t.Fatalf("expected nothing sent, got %d calls", sent()-before)
		}
	})

	// Why it stopped.
	for _, c := range []struct{ body, want string }{
		{`"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]`, "content_filter"},
		{`"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]`, "length"},
		{`"output":[{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"}]`, "tool_use"},
		{`"output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"no"}]}]`, "refusal"},
		{`"output":[{"type":"web_search_call","id":"ws_1"}]`, "pause_turn"},
		{`"output":[{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"looking"}]}]`, "pause_turn"},
		{`"output":[]`, "stop"},
	} {
		answer(200, strings.Replace(responseJSON(c.body), `"status":"completed",`, "", strings.Count(c.body, `"status"`)))
		res, pe := call("openai", "gpt-6.2-sol")
		if pe != nil || res.StopReason != c.want {
			t.Fatalf("%s: expected stop %q, got %q (%+v)", c.body, c.want, res.StopReason, pe)
		}
	}

	// Failures that come with HTTP 200, and answers that are not finished responses.
	for _, c := range []struct {
		body      string
		kind      protocol.FailureKind
		retryable bool
	}{
		{`{"object":"response","status":"failed","error":{"code":"insufficient_quota","message":"no credit"}}`, protocol.FailureRateLimit, false},
		{`{"error":{"code":"server_error","message":"boom"}}`, protocol.FailureOther, true},
		{`{"object":"response","status":"failed","error":{"code":"weird","message":"odd"}}`, protocol.FailureInvalidRequest, false},
		{`{"object":"response","status":"failed","error":null}`, protocol.FailureOther, true},
		{`{"object":"response","status":"in_progress","output":[]}`, protocol.FailureOther, false},
		{`{"status":"completed","output":[]}`, protocol.FailureOther, false},
	} {
		answer(200, c.body)
		_, pe := call("openai", "gpt-6.2-sol")
		if pe == nil || pe.Kind != c.kind || pe.Retryable != c.retryable {
			t.Fatalf("%s: expected %s retryable=%v, got %+v", c.body, c.kind, c.retryable, pe)
		}
	}

	// Failures read from their codes, `{ detail }` bodies and statuses.
	for _, c := range []struct {
		status    int
		body      string
		kind      protocol.FailureKind
		retryable bool
		message   string
	}{
		{400, `{"error":{"code":"bio_policy","message":"refused"}}`, protocol.FailureInvalidRequest, false, "refused"},
		{429, `{"error":{"code":"api_key_spend_limit_exceeded","message":"monthly cap"}}`, protocol.FailureRateLimit, false, "monthly cap"},
		{429, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`, protocol.FailureRateLimit, true, "slow down"},
		{429, `{"error":{"type":"insufficient_quota","message":"quota"}}`, protocol.FailureRateLimit, false, "quota"},
		{400, `{"error":{"code":"context_length_exceeded","message":"long"}}`, protocol.FailureContextLength, false, "long"},
		{400, `{"error":{"message":"Your input exceeds the context window of this model."}}`, protocol.FailureContextLength, false, "exceeds the context window"},
		{404, `{"error":{"code":"model_not_found","message":"no model"}}`, protocol.FailureInvalidRequest, false, "no model"},
		{500, `{"error":{"code":"server_is_overloaded","message":"busy"}}`, protocol.FailureOverloaded, true, "busy"},
		{422, `{"detail":"bad thing"}`, protocol.FailureInvalidRequest, false, "bad thing"},
		{422, `{"detail":[{"loc":["body","input"],"msg":"field required"}]}`, protocol.FailureInvalidRequest, false, "input: field required"},
		{402, `{}`, protocol.FailureRateLimit, false, "HTTP 402"},
		{408, `upstream timeout`, protocol.FailureNetwork, true, "upstream timeout"},
		{502, ``, protocol.FailureOther, true, "the OpenAI call failed with HTTP 502"},
	} {
		answer(c.status, c.body)
		_, pe := call("openai", "gpt-6.2-sol")
		if pe == nil || pe.Kind != c.kind || pe.Retryable != c.retryable || !strings.Contains(pe.Message, c.message) {
			t.Fatalf("%d %s: expected %s retryable=%v saying %q, got %+v", c.status, c.body, c.kind, c.retryable, c.message, pe)
		}
	}

	// ChatGPT's stream: an error in place of a response, and a stream cut short.
	stream := func(events string) {
		api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			w.Header()["Content-Type"] = nil
			_, _ = w.Write([]byte(events))
		})
	}
	stream("data: {\"type\":\"response.created\",\"response\":{}}\n\ndata: {\"type\":\"error\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"too fast\"}}\n\n")
	if _, pe := call("chatgpt", "gpt-6.2-sol"); pe == nil || pe.Kind != protocol.FailureRateLimit || !pe.Retryable {
		t.Fatalf("expected an error event to fail as rate_limit, got %+v", pe)
	}
	stream("data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\"}}\n\n")
	if _, pe := call("chatgpt", "gpt-6.2-sol"); pe == nil || pe.Kind != protocol.FailureOther || !pe.Retryable {
		t.Fatalf("expected a stream cut short to fail as other, retryable, got %+v", pe)
	}
	stream("data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"two\"}]}}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"summary\":[]}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_s\",\"object\":\"response\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\ndata: [DONE]\n\n")
	res, pe = call("chatgpt", "gpt-6.2-sol")
	if pe != nil || res.Message.ID != "resp_s" || len(res.Message.Content) != 2 || res.Message.Content[0]["type"] != "reasoning" || res.StopReason != "stop" {
		t.Fatalf("expected the streamed items in output_index order, got %+v %+v", res, pe)
	}

	// Fireworks keeps a conversation's cache by its session, reads answers alike, and refuses a file.
	answer(200, `{"id":"fw_1","object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"model":"served-name",
		"output":[],"usage":{"input_tokens":1000,"output_tokens":10}}`)
	res, pe = call("fireworks", "accounts/fireworks/models/kimi-k3p1-pro")
	if pe != nil || res.StopReason != "length" || res.Message.Model != "accounts/fireworks/models/kimi-k3p1-pro" || res.Usage.Cost == nil {
		t.Fatalf("unexpected fireworks answer: %+v %+v", res, pe)
	}
	if sent, _ := api.last(); sent["prompt_cache_key"] != "sess-1" {
		t.Fatalf("expected fireworks to send the session as prompt_cache_key, got %v", sent["prompt_cache_key"])
	}
	t.Run("A call is not stored", func(t *testing.T) {
		if sent, _ := api.last(); sent["store"] != false {
			t.Fatalf("expected store: false, got %v", sent["store"])
		}
	})
	t.Run("Reasoning is plain text", func(t *testing.T) {
		answer(200, responseJSON(`"output":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"I think."}],"summary":[]},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":10,"output_tokens":5}`))
		res, pe := call("fireworks", "accounts/fireworks/models/kimi-k3p1-pro")
		if pe != nil {
			t.Fatal(pe)
		}
		if view := rt.ProviderRead(t, "fireworks", res.Message); view.Reasoning != "I think." || view.Text != "done" {
			t.Fatalf("expected the reasoning read from its content, got %+v", view)
		}
	})
	t.Run("A call too long for its model compacts once and is sent again", func(t *testing.T) {
		answer(400, `{"error":{"type":"invalid_request_error","code":400,"message":"This model's maximum context length is 1048576 tokens. However, your messages resulted in 1100013 tokens. Please reduce the length of the messages."}}`)
		if _, pe := call("fireworks", "accounts/fireworks/models/glm-5p3-flash"); pe == nil || pe.Kind != protocol.FailureContextLength {
			t.Fatalf("expected context_length, got %+v", pe)
		}
	})
	_, pe = rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "fireworks", Model: "accounts/fireworks/models/kimi-k3p1-pro", APIKey: "k", BaseURL: api.server.URL,
		Messages: []harness.TurnMessage{{Role: "user", Parts: []protocol.ContentPart{{Type: "file", MediaType: "application/pdf", Data: "JVBERg=="}}}},
	})
	if pe == nil || pe.Kind != protocol.FailureInvalidRequest {
		t.Fatalf("expected fireworks to refuse a file, got %+v", pe)
	}
}

func TestAnthropicStreamedAnswersUsageAndFailures(t *testing.T) {

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	api := newStandIn(t)
	hi := []harness.TurnMessage{{Role: "user", Text: "hi"}}
	call := func(model string) (harness.GenerateTurnResult, *harness.ProviderError) {
		return rt.ProviderGenerate(t, harness.GenerateParams{
			Provider: "anthropic", APIKey: "k", BaseURL: api.server.URL, Model: model, Messages: hi,
		})
	}
	message := func(msg string) {
		api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			harness.WriteAnthropicStream(t, w, msg)
		})
	}
	raw := func(events string) {
		api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(events))
		})
	}

	// Streamed, as much as the model may write, put together from its pieces, and stored under
	// the model asked for with the message's id.
	message(`{"id":"msg_42","model":"claude-sonnet-5-5-20261001","stop_reason":"tool_use",
		"content":[{"type":"thinking","thinking":"Think it through.","signature":"sig"},{"type":"text","text":"Looking it up."},
			{"type":"tool_use","id":"tu_1","name":"get_order","input":{"id":42,"lines":["a","b"]}}],
		"usage":{"input_tokens":100,"output_tokens":50,"output_tokens_details":{"thinking_tokens":30}}}`)
	res, pe := call("claude-sonnet-5-5")
	if pe != nil {
		t.Fatalf("anthropic call failed: %+v", pe)
	}
	sent, _ := api.last()
	if sent["stream"] != true || sent["max_tokens"] != float64(128000) {
		t.Fatalf("expected stream: true and max_tokens 128000, got stream=%v max_tokens=%v", sent["stream"], sent["max_tokens"])
	}
	if res.Message.Model != "claude-sonnet-5-5" || res.Message.ID != "msg_42" || res.StopReason != "tool_use" || res.Usage.Reasoning != 30 {
		t.Fatalf("unexpected answer: model=%s id=%s stop=%s usage=%+v", res.Message.Model, res.Message.ID, res.StopReason, res.Usage)
	}
	view := rt.ProviderRead(t, "anthropic", res.Message)
	if view.Text != "Looking it up." || view.Reasoning != "Think it through." || len(view.ToolCalls) != 1 || string(view.ToolCalls[0].Arguments) != `{"id":42,"lines":["a","b"]}` {
		t.Fatalf("unexpected assembled answer: %+v (%v)", view, view.ToolCalls)
	}
	if sig := res.Message.Content[0]["signature"]; sig != "sig" {
		t.Fatalf("expected the thinking's signature kept, got %v", sig)
	}
	if _, pe := call("claude-future-9"); pe == nil || pe.Kind != protocol.FailureInvalidRequest {
		t.Fatalf("expected a model Anthropic does not list to be invalid_request, got %+v", pe)
	}

	// Citations are added as they come.
	raw(`data: {"type":"message_start","message":{"id":"msg_c","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"","citations":[]}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"url":"https://a.example"}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Cited."}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"url":"https://b.example"}}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}

data: {"type":"message_stop"}

`)
	res, pe = call("claude-sonnet-5-5")
	if pe != nil || res.Usage.Output != 9 || res.Usage.Input != 1 {
		t.Fatalf("unexpected cited answer: %+v %+v", res, pe)
	}
	if citations, _ := res.Message.Content[0]["citations"].([]any); len(citations) != 2 || res.Message.Content[0]["text"] != "Cited." {
		t.Fatalf("expected two citations and the text, got %v", res.Message.Content[0])
	}

	// An error in place of the rest of the message, and a stream cut short.
	raw("data: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"content\":[]}}\n\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
	if _, pe := call("claude-sonnet-5-5"); pe == nil || pe.Kind != protocol.FailureOverloaded || !pe.Retryable || pe.Message != "Overloaded" {
		t.Fatalf("expected an error event to fail as overloaded, got %+v", pe)
	}
	raw("data: {\"type\":\"message_start\",\"message\":{\"type\":\"message\",\"content\":[]}}\n\n")
	if _, pe := call("claude-sonnet-5-5"); pe == nil || pe.Kind != protocol.FailureOther || !pe.Retryable {
		t.Fatalf("expected a stream cut short to fail as other, retryable, got %+v", pe)
	}

	// Every sampling is counted, each at its own model's prices.
	message(`{"model":"claude-opus-5-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":2000,"output_tokens":200,
		"iterations":[{"model":"claude-opus-5-5","input_tokens":1000,"output_tokens":100},{"model":"claude-haiku-5-5","input_tokens":2000,"output_tokens":200}]}}`)
	res, pe = call("claude-opus-5-5")
	want := (1000*4.0+100*20.0)/1e6 + (2000*0.1+200*0.5)/1e6
	if pe != nil || res.Usage.Input != 3000 || res.Usage.Output != 300 || res.Usage.Cost == nil || math.Abs(res.Usage.Cost.USD-want) > 1e-12 {
		t.Fatalf("expected samplings priced apart ($%v), got %+v %+v", want, res.Usage, pe)
	}

	// How a call was served sets its price; a refusal before any output is free unless of a
	// kind that is charged for.
	for _, c := range []struct {
		usage, extra string
		cost         float64 // -1 is none
	}{
		{`"service_tier":"batch"`, ``, 0.5 * (1000*2.0 + 100*10.0) / 1e6},
		{`"service_tier":"priority"`, ``, -1},
		{`"inference_geo":"us","speed":"fast"`, ``, 2.2 * (1000*2.0 + 100*10.0) / 1e6},
		{`"cache_creation_input_tokens":10`, ``, -1},
		{``, `"stop_reason":"refusal","content":[],`, -1},
		{``, `"stop_reason":"refusal","stop_details":{"category":"cyber"},"content":[],`, -1},
		{``, `"stop_reason":"refusal","stop_details":{"category":"bio"},"content":[],`, (1000*2.0 + 100*10.0) / 1e6},
	} {
		body := `{"model":"claude-sonnet-5-5",` + c.extra + `"usage":{"input_tokens":1000,"output_tokens":100`
		if c.usage != "" {
			body += "," + c.usage
		}
		body += `}`
		if c.extra == "" {
			body += `,"content":[{"type":"text","text":"ok"}]`
		}
		message(body + `}`)
		res, pe := call("claude-sonnet-5-5")
		if pe != nil {
			t.Fatalf("%s: %+v", body, pe)
		}
		if c.cost < 0 && res.Usage.Cost != nil || c.cost >= 0 && (res.Usage.Cost == nil || math.Abs(res.Usage.Cost.USD-c.cost) > 1e-12) {
			t.Fatalf("%s: expected cost %v, got %+v", body, c.cost, res.Usage.Cost)
		}
	}

	t.Run("A call can ask for its cache to be kept an hour", func(t *testing.T) {
		// claude-sonnet-5-5: input 2, output 10 a million; a write is 1.25x the input at 5m and 2x at 1h.
		for _, c := range []struct {
			retention, field string
			ttl              any
			cost             float64
		}{
			{"1h", "ephemeral_1h_input_tokens", "1h", (1000*2 + 300*4 + 100*10.0) / 1e6},
			{"5m", "ephemeral_5m_input_tokens", nil, (1000*2 + 300*2.5 + 100*10.0) / 1e6},
			{"", "ephemeral_5m_input_tokens", nil, (1000*2 + 300*2.5 + 100*10.0) / 1e6},
		} {
			message(`{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1000,"output_tokens":100,
				"cache_creation_input_tokens":300,"cache_creation":{"` + c.field + `":300}}}`)
			res, pe := rt.ProviderGenerate(t, harness.GenerateParams{
				Provider: "anthropic", APIKey: "k", BaseURL: api.server.URL, Model: "claude-sonnet-5-5", Messages: hi,
				SystemPrompt: "Be brief.", CacheRetention: c.retention,
			})
			if pe != nil {
				t.Fatalf("%q: %+v", c.retention, pe)
			}
			sent, _ := api.last()
			marks := cacheMarks(sent)
			if len(marks) == 0 {
				t.Fatalf("%q: expected the call to mark its cache, sent %v", c.retention, sent)
			}
			for _, m := range marks {
				if m["type"] != "ephemeral" || m["ttl"] != c.ttl {
					t.Fatalf("%q: expected every mark ephemeral with ttl %v, got %v", c.retention, c.ttl, m)
				}
			}
			if res.Usage.Cost == nil || math.Abs(res.Usage.Cost.USD-c.cost) > 1e-12 {
				t.Fatalf("%q: expected cost %v, got %+v", c.retention, c.cost, res.Usage.Cost)
			}
		}
		_, pe := rt.ProviderGenerate(t, harness.GenerateParams{
			Provider: "anthropic", APIKey: "k", BaseURL: api.server.URL, Model: "claude-sonnet-5-5", Messages: hi, CacheRetention: "12h",
		})
		if pe == nil || pe.Kind != protocol.FailureInvalidRequest {
			t.Fatalf("expected a retention Anthropic does not keep to be invalid_request, got %+v", pe)
		}
	})

	// Failures.
	for _, c := range []struct {
		status    int
		headers   map[string]string
		body      string
		kind      protocol.FailureKind
		retryable bool
	}{
		{400, nil, `{"type":"error","error":{"type":"billing_error","message":"pay"}}`, protocol.FailureRateLimit, false},
		{429, nil, `{"type":"error","error":{"type":"rate_limit_error","message":"limit","details":{"error_code":"enforced_spend_limit_reached"}}}`, protocol.FailureRateLimit, false},
		{400, nil, `{"type":"error","error":{"type":"invalid_request_error","message":"Your credit balance is too low to access the Anthropic API."}}`, protocol.FailureRateLimit, false},
		{400, nil, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 1200000 tokens > 1000000 maximum"}}`, protocol.FailureContextLength, false},
		{404, nil, `{"type":"error","error":{"type":"not_found_error","message":"model: nope"}}`, protocol.FailureInvalidRequest, false},
		{504, nil, `{"type":"error","error":{"type":"timeout_error","message":"slow"}}`, protocol.FailureNetwork, true},
		{500, nil, `{"type":"error","error":{"type":"api_error","message":"internal"}}`, protocol.FailureOther, true},
		{529, map[string]string{"x-should-retry": "false"}, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`, protocol.FailureOverloaded, false},
		{400, map[string]string{"x-should-retry": "true"}, `{"type":"error","error":{"type":"invalid_request_error","message":"odd"}}`, protocol.FailureInvalidRequest, true},
		{413, nil, `request entity too large`, protocol.FailureContextLength, false},
	} {
		api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			writeStatus(w, c.status, c.headers, c.body)
		})
		_, pe := call("claude-sonnet-5-5")
		if pe == nil || pe.Kind != c.kind || pe.Retryable != c.retryable {
			t.Fatalf("%d %s: expected %s retryable=%v, got %+v", c.status, c.body, c.kind, c.retryable, pe)
		}
	}

	// Files: plain text as text, a file at a URL by its URL, each titled by its filename.
	message(`{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"read"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	plain := base64.StdEncoding.EncodeToString([]byte("héllo notes"))
	_, pe = rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "anthropic", Model: "claude-sonnet-5-5", APIKey: "k", BaseURL: api.server.URL,
		Messages: []harness.TurnMessage{{Role: "user", Parts: []protocol.ContentPart{
			{Type: "file", MediaType: "text/plain", Filename: "notes.txt", Data: plain},
			{Type: "file", MediaType: "application/pdf", URL: "https://files.example/report.pdf"},
		}}},
	})
	if pe != nil {
		t.Fatalf("anthropic files call failed: %+v", pe)
	}
	sent, _ = api.last()
	messages, _ := sent["messages"].([]any)
	blocks, _ := messages[0].(map[string]any)["content"].([]any)
	got, _ := json.Marshal(blocks)
	if len(blocks) != 2 ||
		!strings.Contains(string(got), `{"source":{"data":"héllo notes","media_type":"text/plain","type":"text"},"title":"notes.txt","type":"document"}`) ||
		!strings.Contains(string(got), `{"source":{"type":"url","url":"https://files.example/report.pdf"},"type":"document"}`) {
		t.Fatalf("unexpected document blocks: %s", got)
	}
	_, pe = rt.ProviderGenerate(t, harness.GenerateParams{
		Provider: "anthropic", Model: "claude-sonnet-5-5", APIKey: "k", BaseURL: api.server.URL,
		Messages: []harness.TurnMessage{{Role: "user", Parts: []protocol.ContentPart{
			{Type: "file", MediaType: "text/plain", Data: base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe})},
		}}},
	})
	if pe == nil || pe.Kind != protocol.FailureInvalidRequest {
		t.Fatalf("expected plain text that is not UTF-8 to be refused, got %+v", pe)
	}
}

// cacheMarks is every cache_control in a request body.
func cacheMarks(v any) []map[string]any {
	var marks []map[string]any
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if m, ok := x.(map[string]any); ok && k == "cache_control" {
				marks = append(marks, m)
				continue
			}
			marks = append(marks, cacheMarks(x)...)
		}
	case []any:
		for _, x := range v {
			marks = append(marks, cacheMarks(x)...)
		}
	}
	return marks
}
