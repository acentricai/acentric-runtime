package claude

import (
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/anthropic"
)

// Description is a Claude plan, called through Claude Code (specs/providers/claude.md). Its
// models are Anthropic's, at Anthropic's prices, and their thinking is tied as on a key; but
// Claude Code keeps the conversation and compacts it itself, so nothing is changed in place,
// and its calls do not say drop_block.
func Description() protocol.Provider {
	return protocol.Provider{
		ID:        providerID,
		Name:      "Claude",
		Auth:      protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn, Flow: protocol.SignInFlowCode},
		Plan:      true,
		WebSearch: true,
		Format:    "anthropic-messages",
		CallIDs:   protocol.AnyCallID,
		// Its sessions are kept by one server.
		NeedsSQLite:            true,
		SignedOutOnAuthFailure: true,
		Compaction:             protocol.ProviderCompaction{Mode: protocol.CompactionInside},
		// Anthropic's, though Claude Code marks what it caches, and for how long, itself.
		Cache:  protocol.ProviderCache{Marked: true},
		Models: anthropic.Models(false, false),
	}
}

// Describe is a Claude plan.
func (p *Provider) Describe() protocol.Provider { return description }

var description = Description()
