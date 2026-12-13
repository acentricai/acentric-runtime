package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

func TestVideoToolProjection(t *testing.T) {
	astra, _ := description.Model("gpt-6.3-astra")
	sol, _ := description.Model("gpt-6.2-sol")
	clip := protocol.ContentPart{Type: "video", MediaType: "video/mp4", Blob: strings.Repeat("b", 64)}
	req := providers.GenerateRequest{Compact: true, Messages: []providers.ConversationMessage{
		{Role: "tool", ToolCallID: "one", Parts: []protocol.ContentPart{clip}}, {Role: "tool", ToolCallID: "two", Text: "two"},
	}}
	input, err := BuildInput(req, astra, false)
	if err != nil || len(input) != 4 || input[0]["call_id"] != "one" || input[1]["call_id"] != "two" || input[2]["role"] != "user" || input[3]["type"] != "compaction_trigger" {
		t.Fatalf("unexpected tool order: %v %v", input, err)
	}
	raw, _ := json.Marshal(input[2])
	if !strings.Contains(string(raw), `"execution":"client"`) || !strings.Contains(string(raw), "input_video_reference") {
		t.Fatal(string(raw))
	}
	if _, err := BuildInput(req, sol, false); err == nil {
		t.Fatal("unsupported request accepted")
	}
	choice, _ := json.Marshal(allowedTools(nil, false, true, false))
	if !strings.Contains(string(choice), "video_read") {
		t.Fatal("video read disabled by allowed tools")
	}
	m := responseMedia{takesVideo: true, pcmBytes: 64 << 20}
	if _, err := m.videoOutput(providers.ConversationMessage{ToolName: protocol.VideoReadCall, Video: &protocol.VideoResult{Audio: &protocol.VideoSample{Data: make([]byte, 644)}}}); err == nil {
		t.Fatal("soundtrack exceeded the decoded audio budget")
	}
}

func TestRejectUnexpectedVideoCalls(t *testing.T) {
	for _, execution := range []string{"client", "server"} {
		for _, status := range []string{"completed", "in_progress", "incomplete"} {
			msg := protocol.AssistantMessage{Content: []map[string]any{{"id": "vr1", "video_id": "clip", "type": "video_read_call", "execution": execution, "status": status, "call_id": "one"}}}
			if validateVideoCalls(msg, false) == nil {
				t.Fatal("accepted unoffered video call")
			}
			if (validateVideoCalls(msg, true) == nil) != (execution == "client" && status == "completed") {
				t.Fatalf("execution %s status %s", execution, status)
			}
		}
	}
}
