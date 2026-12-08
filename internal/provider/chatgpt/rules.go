package chatgpt

import (
	"time"

	"github.com/acentricai/acentric-runtime/internal/provider"
	"github.com/acentricai/acentric-runtime/internal/provider/openai"
)

// ProviderRules is what a ChatGPT plan is declared to do. Its models are OpenAI's, but a plan's
// calls take no message that changes the level in place. A plan is not charged by the token; its
// sign-ins are kept by one server; its access tokens are renewed a minute before they end.
func ProviderRules() provider.Rules {
	return provider.Rules{
		Format:      apiFormat,
		CallIDs:     provider.AnyCallID,
		NeedsSQLite: true,
		RenewBefore: time.Minute,
		// OpenAI's, at no cost by the token. A plan's calls are not known to take
		// prompt_cache_options, so none asks for a retention.
		Cache:  provider.CacheRules{Retentions: openai.Cache.Retentions},
		Models: openai.ModelRules(false),
		Other:  openai.OtherModel(false),
	}
}

// Rules is what a ChatGPT plan is declared to do.
func (p *Provider) Rules() provider.Rules { return rules }

var rules = ProviderRules()
