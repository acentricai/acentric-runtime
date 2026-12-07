// Package bus provides core.EventBus implementations for live runtime event fan-out.
package bus

import (
	"context"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/core"
)

// MemoryBus is a thread-safe in-memory core.EventBus (default single-node implementation).
type MemoryBus struct {
	mu     sync.RWMutex
	nextID uint64
	subs   map[string]map[uint64]chan []byte
}

var _ core.EventBus = (*MemoryBus)(nil)

// NewMemory constructs an empty MemoryBus.
func NewMemory() *MemoryBus {
	return &MemoryBus{subs: make(map[string]map[uint64]chan []byte)}
}

func (b *MemoryBus) Publish(_ context.Context, topic string, payload []byte) error {
	b.mu.RLock()
	topicSubs := b.subs[topic]
	chans := make([]chan []byte, 0, len(topicSubs))
	for _, ch := range topicSubs {
		chans = append(chans, ch)
	}
	b.mu.RUnlock()

	for _, ch := range chans {
		cp := append([]byte(nil), payload...)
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
			b.mu.Unlock()
			close(ch)
		})
	}
	return ch, unsub, nil
}
