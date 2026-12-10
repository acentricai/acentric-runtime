// Package bus provides kit.EventBus implementations for live runtime event fan-out.
package bus

import (
	"context"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

// MemoryBus is a thread-safe in-memory kit.EventBus (default single-node implementation).
type MemoryBus struct {
	mu     sync.RWMutex
	nextID uint64
	subs   map[string]map[uint64]chan []byte
}

var _ kit.EventBus = (*MemoryBus)(nil)

// NewMemory constructs an empty MemoryBus.
func NewMemory() *MemoryBus {
	return &MemoryBus{subs: make(map[string]map[uint64]chan []byte)}
}

func (b *MemoryBus) Publish(_ context.Context, topic string, payload []byte) error {
	b.mu.RLock()
	defer b.mu.RUnlock()

	topicSubs := b.subs[topic]
	if len(topicSubs) == 0 {
		return nil
	}
	// Copy once so caller mutations after Publish cannot race with readers
	// (subscribers treat delivered payloads as read-only).
	cp := append([]byte(nil), payload...)
	for _, ch := range topicSubs {
		select {
		case ch <- cp:
		default:
			// Slow consumer drops live push; SSE client can resume from Last-Event-ID.
		}
	}
	return nil
}

func (b *MemoryBus) Subscribe(_ context.Context, topic string) (<-chan []byte, func(), error) {
	ch := make(chan []byte, 64)
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	if b.subs[topic] == nil {
		b.subs[topic] = make(map[uint64]chan []byte)
	}
	b.subs[topic][id] = ch
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			if m := b.subs[topic]; m != nil {
				delete(m, id)
				if len(m) == 0 {
					delete(b.subs, topic)
				}
			}
			close(ch)
			b.mu.Unlock()
		})
	}
	return ch, unsub, nil
}
