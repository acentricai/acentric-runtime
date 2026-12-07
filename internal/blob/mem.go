package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/core"
)

// MemoryStore is an in-memory content-addressed core.BlobStore for isolated tests.
type MemoryStore struct {
	mu    sync.RWMutex
	blobs map[string][]byte
}

var _ core.BlobStore = (*MemoryStore)(nil)

// NewMemory creates an empty MemoryStore.
func NewMemory() *MemoryStore {
	return &MemoryStore{blobs: make(map[string][]byte)}
}

func (m *MemoryStore) Put(_ context.Context, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	m.mu.Lock()
	if _, exists := m.blobs[digest]; !exists {
		m.blobs[digest] = append([]byte(nil), data...)
	}
	m.mu.Unlock()
	return digest, nil
}

func (m *MemoryStore) Get(_ context.Context, digest string) ([]byte, error) {
	m.mu.RLock()
	data, ok := m.blobs[digest]
	m.mu.RUnlock()
	if !ok {
		return nil, core.ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (m *MemoryStore) Delete(_ context.Context, digest string) error {
	m.mu.Lock()
	delete(m.blobs, digest)
	m.mu.Unlock()
	return nil
}
