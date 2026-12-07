package ops

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/core"
)

// DirBinaryProvider serves bundled acentric-machine binaries from <dir>/<os>/<arch>/acentric-machine.
type DirBinaryProvider struct {
	Dir string
}

var _ core.MachineBinaryProvider = (*DirBinaryProvider)(nil)

func (p *DirBinaryProvider) GetBinary(osName, arch string) ([]byte, string, error) {
	if !isSafePlatformPart(osName) || !isSafePlatformPart(arch) {
		return nil, "", fmt.Errorf("%w: invalid platform %s/%s", core.ErrNotFound, osName, arch)
	}
	full := filepath.Join(p.Dir, osName, arch, "acentric-machine")
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, "", fmt.Errorf("%w: binary for %s/%s not bundled", core.ErrNotFound, osName, arch)
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

// MemoryBinaryProvider serves in-memory binaries indexed by "<os>/<arch>" (for conformance tests).
type MemoryBinaryProvider struct {
	mu   sync.RWMutex
	bins map[string][]byte
}

var _ core.MachineBinaryProvider = (*MemoryBinaryProvider)(nil)

func NewMemoryBinaryProvider() *MemoryBinaryProvider {
	return &MemoryBinaryProvider{bins: make(map[string][]byte)}
}

func (p *MemoryBinaryProvider) Put(osName, arch string, data []byte) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := append([]byte(nil), data...)
	p.bins[osName+"/"+arch] = cp
	sum := sha256.Sum256(cp)
	return hex.EncodeToString(sum[:])
}

func (p *MemoryBinaryProvider) GetBinary(osName, arch string) ([]byte, string, error) {
	if !isSafePlatformPart(osName) || !isSafePlatformPart(arch) {
		return nil, "", fmt.Errorf("%w: invalid platform %s/%s", core.ErrNotFound, osName, arch)
	}
	p.mu.RLock()
	data, ok := p.bins[osName+"/"+arch]
	p.mu.RUnlock()
	if !ok {
		return nil, "", fmt.Errorf("%w: binary for %s/%s not found", core.ErrNotFound, osName, arch)
	}
	sum := sha256.Sum256(data)
	return append([]byte(nil), data...), hex.EncodeToString(sum[:]), nil
}

func isSafePlatformPart(s string) bool {
	if s == "" || len(s) > 32 || strings.Contains(s, "..") || strings.ContainsAny(s, "/\\") {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
