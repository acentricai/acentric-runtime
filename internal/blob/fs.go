// Package blob provides content-addressed core.BlobStore implementations.
package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/acentricai/acentric-runtime/internal/core"
)

var hexDigestRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// FSStore implements core.BlobStore over a local directory using atomic temp-file writes.
type FSStore struct {
	root string
}

var _ core.BlobStore = (*FSStore)(nil)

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
	if !hexDigestRe.MatchString(digest) {
		return nil, core.ErrNotFound
	}
	data, err := os.ReadFile(s.pathFor(digest))
	if errors.Is(err, os.ErrNotExist) {
		return nil, core.ErrNotFound
	}
	return data, err
}

func (s *FSStore) Delete(_ context.Context, digest string) error {
	if !hexDigestRe.MatchString(digest) {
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
