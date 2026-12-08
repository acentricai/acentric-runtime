package claude

import (
	"github.com/acentricai/acentric-runtime/internal/provider"
	"github.com/acentricai/acentric-runtime/internal/provider/anthropic"
)

// ProviderRules is what a Claude plan is declared to do. Its models are Anthropic's, and their
// thinking is bound as on a key; but Claude Code keeps the conversation, so no message changes
// a level in place, and it compacts on its own. A plan is not charged by the token; its sessions
// are kept by one server; and a call refused as unauthorised means its sign-in has ended.
func ProviderRules() provider.Rules {
	return provider.Rules{
		Format:                 "anthropic-messages",
		CallIDs:                provider.AnyCallID,
		NeedsSQLite:            true,
		SignedOutOnAuthFailure: true,
		// Anthropic's, though Claude Code marks what it caches, and for how long, itself.
		Cache:  provider.CacheRules{Marked: true, Retentions: anthropic.Cache.Retentions},
		Models: anthropic.ModelRules(false, false),
		Other:  anthropic.OtherModel(false, false),
	}
}

// Rules is what a Claude plan is declared to do.
func (p *Provider) Rules() provider.Rules { return rules }

var rules = ProviderRules()
