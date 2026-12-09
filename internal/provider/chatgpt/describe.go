package chatgpt

import (
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/openai"
)

// Description is a ChatGPT plan (specs/providers/chatgpt.md). Its models are OpenAI's, at
// OpenAI's prices, but a plan's calls take no item that changes the level or tools in place.
func Description() protocol.Provider {
	return protocol.Provider{
		ID:        "chatgpt",
		Name:      "ChatGPT",
		Auth:      protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn, Flow: protocol.SignInFlowCallbackURL},
		Plan:      true,
		WebSearch: true,
		Format:    apiFormat,
		CallIDs:   protocol.AnyCallID,
		// Its sign-ins are kept by one server.
		NeedsSQLite: true,
		RenewBefore: time.Minute.Milliseconds(),
		Compaction:  protocol.ProviderCompaction{Mode: protocol.CompactionAll},
		// OpenAI's. A plan's calls are not known to take prompt_cache_options, so none asks for
		// a retention.
		Cache:  protocol.ProviderCache{},
		Models: openai.Models(false),
	}
}

// Describe is a ChatGPT plan.
func (p *Provider) Describe() protocol.Provider { return description }

var description = Description()
