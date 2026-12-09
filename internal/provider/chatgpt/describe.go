package chatgpt

import (
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider"
	"github.com/acentricai/acentric-runtime/internal/provider/openai"
)

// Description is a ChatGPT plan (specs/providers/chatgpt.md). Its models are OpenAI's, at
// OpenAI's prices, but a plan's calls take no item that changes the level or tools in place.
func Description() provider.Provider {
	return provider.Provider{
		ID:        "chatgpt",
		Name:      "ChatGPT",
		Auth:      protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn, Flow: protocol.SignInFlowCallbackURL},
		Plan:      true,
		WebSearch: true,
		Format:    apiFormat,
		// Its sign-ins are kept by one server.
		NeedsSQLite: true,
		RenewBefore: time.Minute,
		Compaction:  provider.Compaction{Mode: provider.CompactsAll},
		// OpenAI's. A plan's calls are not known to take prompt_cache_options, so none asks for
		// a retention.
		Cache:  provider.Cache{},
		Models: openai.Models(false),
	}
}

// Describe is a ChatGPT plan.
func (p *Provider) Describe() provider.Provider { return description }

var description = Description()
