package blob

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

func TestBlobStoresContract(t *testing.T) {
	ctx := context.Background()

	fsStore, err := OpenFS(t.TempDir())
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}

	stores := []struct {
		name  string
		store kit.BlobStore
	}{
		{"memory", NewMemory()},
		{"fs", fsStore},
	}

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte("hello-acentric-blob")
			digest, err := tc.store.Put(ctx, payload)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			// Idempotent Put returns the exact same content-addressed digest.
			digest2, err := tc.store.Put(ctx, payload)
			if err != nil || digest2 != digest {
				t.Fatalf("second Put = (%q, %v), want %q", digest2, err, digest)
			}

			got, err := tc.store.Get(ctx, digest)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("Get = %q, want %q", got, payload)
			}

			if _, err := tc.store.Get(ctx, "not-a-valid-digest"); !errors.Is(err, kit.ErrNotFound) {
				t.Fatalf("Get(invalid) err = %v, want kit.ErrNotFound", err)
			}

			if err := tc.store.Delete(ctx, digest); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if _, err := tc.store.Get(ctx, digest); !errors.Is(err, kit.ErrNotFound) {
				t.Fatalf("Get after Delete err = %v, want kit.ErrNotFound", err)
			}
			// Deleting a missing blob is idempotent.
			if err := tc.store.Delete(ctx, digest); err != nil {
				t.Fatalf("second Delete: %v", err)
			}
		})
	}
}
