package harness

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/providers/httpcall"
)

// SetProviderStreamIdle sets how long a provider's stream may send nothing before it is given
// up (5 minutes), for the rest of the test.
func SetProviderStreamIdle(t *testing.T, d time.Duration) {
	before := httpcall.SetStreamIdle(d)
	t.Cleanup(func() { httpcall.SetStreamIdle(before) })
}

// WriteAnthropicStream answers a stand-in of Anthropic's Messages API as Anthropic does: the
// message given, whole, as JSON, sent as the stream of events a streamed call gets. Its text,
// thinking and tool input come in two pieces each, so that what puts them together is tested.
// A message with no `type`, `id` or `stop_reason` has Anthropic's.
func WriteAnthropicStream(t *testing.T, w http.ResponseWriter, message string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte(AnthropicStream(t, message)))
}

// AnthropicStream is the stream of events a message comes as.
func AnthropicStream(t *testing.T, message string) string {
	t.Helper()
	var msg map[string]any
	if err := json.Unmarshal([]byte(message), &msg); err != nil {
		t.Fatalf("stand-in message is not JSON: %v", err)
	}
	if _, ok := msg["type"]; !ok {
		msg["type"] = "message"
	}
	if _, ok := msg["id"]; !ok {
		msg["id"] = "msg_standin"
	}
	if _, ok := msg["role"]; !ok {
		msg["role"] = "assistant"
	}
	stop, ok := msg["stop_reason"]
	if !ok {
		stop = "end_turn"
	}
	content, _ := msg["content"].([]any)
	usage := msg["usage"]
	start := map[string]any{}
	for k, v := range msg {
		if k != "content" && k != "stop_reason" && k != "stop_details" && k != "usage" {
			start[k] = v
		}
	}
	start["content"] = []any{}
	start["stop_reason"] = nil
	start["usage"] = map[string]any{"input_tokens": 0, "output_tokens": 1}

	var b strings.Builder
	event := func(typ string, data map[string]any) {
		data["type"] = typ
		raw, _ := json.Marshal(data)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", typ, raw)
	}
	event("message_start", map[string]any{"message": start})
	event("ping", map[string]any{})
	for i, raw := range content {
		block, _ := raw.(map[string]any)
		switch block["type"] {
		case "text":
			text, _ := block["text"].(string)
			event("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "text", "text": ""}})
			for _, piece := range halves(text) {
				event("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "text_delta", "text": piece}})
			}
		case "thinking":
			text, _ := block["thinking"].(string)
			event("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""}})
			for _, piece := range halves(text) {
				event("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "thinking_delta", "thinking": piece}})
			}
			if sig, ok := block["signature"].(string); ok {
				event("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "signature_delta", "signature": sig}})
			}
		case "tool_use":
			input, _ := json.Marshal(block["input"])
			event("content_block_start", map[string]any{"index": i, "content_block": map[string]any{
				"type": "tool_use", "id": block["id"], "name": block["name"], "input": map[string]any{},
			}})
			for _, piece := range halves(string(input)) {
				event("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": piece}})
			}
		default:
			// Blocks of other kinds come whole.
			event("content_block_start", map[string]any{"index": i, "content_block": block})
		}
		event("content_block_stop", map[string]any{"index": i})
	}
	delta := map[string]any{"stop_reason": stop, "stop_sequence": nil}
	if details, ok := msg["stop_details"]; ok {
		delta["stop_details"] = details
	}
	final := map[string]any{"delta": delta}
	if usage != nil {
		final["usage"] = usage
	}
	event("message_delta", final)
	event("message_stop", map[string]any{})
	return b.String()
}

// halves is text in two pieces, or one when it is too short to cut.
func halves(text string) []string {
	runes := []rune(text)
	if len(runes) < 2 {
		return []string{text}
	}
	return []string{string(runes[:len(runes)/2]), string(runes[len(runes)/2:])}
}
