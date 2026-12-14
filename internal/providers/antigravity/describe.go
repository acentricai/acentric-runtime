package antigravity

import "github.com/acentricai/acentric-runtime/internal/protocol"

const (
	providerID = "antigravity"
	// apiFormat is the shape its answers are stored in: text and tool calls as Anthropic's
	// blocks. The CLI keeps what Gemini sent; the engine keeps only what it shows and runs.
	apiFormat = protocol.FormatAnthropicMessages

	neon     = "gemini-4-neon"
	hydrogen = "gemini-4-hydrogen"

	// window is the models' context window; read is what they are said to read, below the
	// 512,000 tokens past which the CLI compacts on its own, so that the engine compacts first.
	window    = 1_048_576
	read      = 500_000
	maxOutput = 65_535
)

// levels: each model has low, medium, high and xhigh; the engine's max is sent as xhigh.
var levels = protocol.LevelMap{
	protocol.ReasoningLow:    "low",
	protocol.ReasoningMedium: "medium",
	protocol.ReasoningHigh:   "high",
	protocol.ReasoningXHigh:  "xhigh",
	protocol.ReasoningMax:    "xhigh",
}

// Description is an Antigravity plan, called through Google's Antigravity CLI
// (specs/providers/antigravity.md). The CLI keeps the conversation, with Gemini's thought
// signatures, and the engine compacts it by a summary before the CLI would.
func Description() protocol.Provider {
	model := func(id, name string) protocol.ProviderModel {
		return protocol.ProviderModel{
			ID: id, Name: name,
			ContextWindow: window, MaxInput: read, MaxOutput: maxOutput,
			Input:  []protocol.InputKind{protocol.InputText, protocol.InputImage, protocol.InputFile, protocol.InputAudio},
			Levels: levels,
			// No thinking reaches the engine: the CLI keeps it, and sends it back itself.
			Reasoning: protocol.ModelReasoning{ReadableFrom: []string{neon, hydrogen}, LevelInPlace: false},
		}
	}
	return protocol.Provider{
		ID:                     providerID,
		Name:                   "Antigravity",
		Auth:                   protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn, Flow: protocol.SignInFlowCode},
		Plan:                   true,
		WebSearch:              true,
		Format:                 apiFormat,
		SignedOutOnAuthFailure: true,
		Compaction:             protocol.ProviderCompaction{Mode: protocol.CompactionSummary},
		Models: []protocol.ProviderModel{
			model(neon, "Gemini 4 Neon"),
			model(hydrogen, "Gemini 4 Hydrogen"),
		},
	}
}

// Describe is an Antigravity plan.
func (p *Provider) Describe() protocol.Provider { return description }

var description = Description()
