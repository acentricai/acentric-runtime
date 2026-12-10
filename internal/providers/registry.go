package providers

import (
	"sort"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Registry stores enabled ModelProviders indexed by provider ID.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]ModelProvider
}

// NewRegistry constructs a Registry pre-populated with providers.
func NewRegistry(providers ...ModelProvider) *Registry {
	r := &Registry{providers: make(map[string]ModelProvider, len(providers))}
	for _, p := range providers {
		r.Register(p)
	}
	return r
}

// Register adds or replaces a provider in the registry.
func (r *Registry) Register(p ModelProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[p.Describe().ID] = p
}

// Close stops what each provider holds of its own (see ProviderCloser).
func (r *Registry) Close() {
	r.mu.RLock()
	list := make([]ModelProvider, 0, len(r.providers))
	for _, p := range r.providers {
		list = append(list, p)
	}
	r.mu.RUnlock()
	for _, p := range list {
		if c, ok := p.(ProviderCloser); ok {
			_ = c.Close()
		}
	}
}

// Get returns a provider by ID.
func (r *Registry) Get(id string) (ModelProvider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	return p, ok
}

// SummaryOf is the text of what a provider's compaction left in one of its answers, where
// that provider says it can be read.
func (r *Registry) SummaryOf(msg protocol.AssistantMessage) (string, bool) {
	p, ok := r.Get(msg.Provider)
	if !ok {
		return "", false
	}
	return SummaryOf(p, msg)
}

// SummaryOf is the text of what a provider's compaction left in one of its answers, where it
// can be read.
func SummaryOf(p ModelProvider, msg protocol.AssistantMessage) (string, bool) {
	reader, ok := p.(SummaryReader)
	if !ok || !p.Describe().Compaction.Readable {
		return "", false
	}
	return reader.Summary(msg)
}

// ListSpecs returns sorted read-only metadata for all enabled providers.
func (r *Registry) ListSpecs() []protocol.Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]protocol.Provider, 0, len(r.providers))
	for _, p := range r.providers {
		out = append(out, p.Describe())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
