package openai

import (
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

func TestPCMRequestLimit(t *testing.T) {
	media := responseMedia{takesAudio: true, pcmBytes: (64 << 20) - 2}
	parts := []protocol.ContentPart{{Type: "audio", MediaType: "audio/pcm", SampleRate: 16000, Data: "AAA="}}
	if _, err := media.encode(providers.ConversationMessage{Role: "user", Parts: parts}); err != nil {
		t.Fatal(err)
	}
	if _, err := media.encode(providers.ConversationMessage{Role: "tool", Parts: parts}); err == nil {
		t.Fatal("accepted audio beyond the request limit")
	}
}
