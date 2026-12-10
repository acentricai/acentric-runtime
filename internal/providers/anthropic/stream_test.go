package anthropic

import (
	"errors"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

func TestAssembleStreamingBlocksUsageAndErrors(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":0}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 1. "}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 2."}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello "}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"world"}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{"url":"https://example.com"}}}`,
		`data: {"type":"content_block_stop","index":1}`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu_1","name":"echo","input":{}}}`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"x\":"}}`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"42}"}}`,
		`data: {"type":"content_block_stop","index":2}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":25}}`,
		`data: {"type":"message_stop"}`,
	}, "\n\n") + "\n\n"

	msg, err := assemble([]byte(stream))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	res, err := readAnswer("claude-sonnet-4-6", msg)
	if err != nil {
		t.Fatalf("readAnswer: %v", err)
	}
	if res.StopReason != providers.StopToolUse || res.Usage.Input != 10 || res.Usage.Output != 25 {
		t.Fatalf("unexpected result: stop=%s usage=%+v", res.StopReason, res.Usage)
	}
	view := (&Provider{}).Read(res.Message)
	if view.Reasoning != "step 1. step 2." || view.Text != "hello world" || len(view.ToolCalls) != 1 || string(view.ToolCalls[0].Arguments) != `{"x":42}` {
		t.Fatalf("unexpected AssistantView: %+v", view)
	}

	// Truncated stream (missing message_stop) returns retryable ProviderError.
	_, err = assemble([]byte(`data: {"type":"message_start","message":{"id":"m","type":"message"}}` + "\n\n"))
	var pErr *providers.ProviderError
	if !errors.As(err, &pErr) || !pErr.Retryable {
		t.Fatalf("truncated stream err = %v, want retryable ProviderError", err)
	}

	// In-stream error event maps to classified ProviderError.
	_, err = assemble([]byte(`data: {"type":"error","error":{"type":"overloaded_error","message":"busy"}}` + "\n\n"))
	if !errors.As(err, &pErr) || pErr.Kind != protocol.FailureOverloaded || !pErr.Retryable {
		t.Fatalf("stream error event = %v, want retryable FailureOverloaded", err)
	}
}
