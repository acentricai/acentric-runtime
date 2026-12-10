// Package blob provides content-addressed kit.BlobStore implementations.
package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

func isHexDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// FSStore implements kit.BlobStore over a local directory using atomic temp-file writes.
type FSStore struct {
	root string
}

var _ kit.BlobStore = (*FSStore)(nil)

// OpenFS creates (if needed) and returns a local filesystem BlobStore rooted at dir.
func OpenFS(dir string) (*FSStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create blob dir: %w", err)
	}
	return &FSStore{root: dir}, nil
}

func (s *FSStore) Put(_ context.Context, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	target := s.pathFor(digest)
	if _, err := os.Stat(target); err == nil {
		return digest, nil
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return digest, nil
}

func (s *FSStore) Get(_ context.Context, digest string) ([]byte, error) {
	if !isHexDigest(digest) {
		return nil, kit.ErrNotFound
	}
	data, err := os.ReadFile(s.pathFor(digest))
	if errors.Is(err, os.ErrNotExist) {
		return nil, kit.ErrNotFound
	}
	return data, err
}

func (s *FSStore) Delete(_ context.Context, digest string) error {
	if !isHexDigest(digest) {
		return nil
	}
	err := os.Remove(s.pathFor(digest))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *FSStore) pathFor(digest string) string {
	return filepath.Join(s.root, digest[:2], digest[2:4], digest)
}
