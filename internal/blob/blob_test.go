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
			input := append([]byte(nil), payload...)
			digest, err := tc.store.Put(ctx, input)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			// Mutating the caller's slice after Put must not corrupt stored bytes.
			input[0] = 'X'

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
			// Mutating the returned slice must not corrupt subsequent reads.
			got[0] = 'Y'
			got2, err := tc.store.Get(ctx, digest)
			if err != nil || !bytes.Equal(got2, payload) {
				t.Fatalf("second Get = (%q, %v), want %q", got2, err, payload)
			}

			for _, bad := range []string{"not-a-valid-digest", "../../etc/passwd"} {
				if _, err := tc.store.Get(ctx, bad); !errors.Is(err, kit.ErrNotFound) {
					t.Fatalf("Get(%q) err = %v, want kit.ErrNotFound", bad, err)
				}
				if err := tc.store.Delete(ctx, bad); err != nil {
					t.Fatalf("Delete(%q) err = %v, want nil", bad, err)
				}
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
