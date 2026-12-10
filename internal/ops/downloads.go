package ops

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

// DirBinaryProvider serves bundled acentric-machine binaries from <dir>/<os>/<arch>/acentric-machine.
type DirBinaryProvider struct {
	Dir string
}

var _ kit.MachineBinaryProvider = (*DirBinaryProvider)(nil)

func (p *DirBinaryProvider) GetBinary(osName, arch string) ([]byte, string, error) {
	if !isSafePlatformPart(osName) || !isSafePlatformPart(arch) {
		return nil, "", fmt.Errorf("%w: invalid platform %s/%s", kit.ErrNotFound, osName, arch)
	}
	full := filepath.Join(p.Dir, osName, arch, "acentric-machine")
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, "", fmt.Errorf("%w: binary for %s/%s not bundled", kit.ErrNotFound, osName, arch)
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

type memoryBinary struct {
	data []byte
	sha  string
}

// MemoryBinaryProvider serves in-memory binaries indexed by "<os>/<arch>" (for conformance tests).
type MemoryBinaryProvider struct {
	mu   sync.RWMutex
	bins map[string]memoryBinary
}

var _ kit.MachineBinaryProvider = (*MemoryBinaryProvider)(nil)

func NewMemoryBinaryProvider() *MemoryBinaryProvider {
	return &MemoryBinaryProvider{bins: make(map[string]memoryBinary)}
}

func (p *MemoryBinaryProvider) Put(osName, arch string, data []byte) string {
	cp := append([]byte(nil), data...)
	sum := sha256.Sum256(cp)
	sha := hex.EncodeToString(sum[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bins[osName+"/"+arch] = memoryBinary{data: cp, sha: sha}
	return sha
}

func (p *MemoryBinaryProvider) GetBinary(osName, arch string) ([]byte, string, error) {
	if !isSafePlatformPart(osName) || !isSafePlatformPart(arch) {
		return nil, "", fmt.Errorf("%w: invalid platform %s/%s", kit.ErrNotFound, osName, arch)
	}
	p.mu.RLock()
	b, ok := p.bins[osName+"/"+arch]
	p.mu.RUnlock()
	if !ok {
		return nil, "", fmt.Errorf("%w: binary for %s/%s not found", kit.ErrNotFound, osName, arch)
	}
	return append([]byte(nil), b.data...), b.sha, nil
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
