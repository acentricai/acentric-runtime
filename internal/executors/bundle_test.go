package executors

import (
	"context"
	"errors"
	"testing"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type stubHost struct {
	secrets map[string]string
}

func (s stubHost) Secret(_ context.Context, name string) (string, bool, error) {
	v, ok := s.secrets[name]
	return v, ok, nil
}

func (s stubHost) File(_ context.Context, req protocol.MachineFileRequest) (*protocol.MachineFilePart, error) {
	return &protocol.MachineFilePart{Data: "ok:" + req.Path}, nil
}

func TestGuardedHostEnforcesSecretsAndMachineBounds(t *testing.T) {
	ctx := context.Background()
	inner := stubHost{secrets: map[string]string{"API_KEY": "secret-val", "HIDDEN": "nope"}}

	// Declared secret succeeds; undeclared secret is denied with kit.ErrForbidden.
	g := NewGuardedHost(inner, []string{"API_KEY"}, true)
	val, ok, err := g.Secret(ctx, "API_KEY")
	if err != nil || !ok || val != "secret-val" {
		t.Fatalf("Secret(API_KEY) = (%q, %v, %v), want (secret-val, true, nil)", val, ok, err)
	}
	if _, _, err := g.Secret(ctx, "HIDDEN"); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("Secret(HIDDEN) err = %v, want kit.ErrForbidden", err)
	}

	// Machine file access succeeds when hasMachine == true.
	part, err := g.File(ctx, protocol.MachineFileRequest{Path: "/tmp/a"})
	if err != nil || part.Data != "ok:/tmp/a" {
		t.Fatalf("File = (%+v, %v), want ok:/tmp/a", part, err)
	}

	// Without machine attached, File is forbidden.
	noMachine := NewGuardedHost(inner, []string{"API_KEY"}, false)
	if _, err := noMachine.File(ctx, protocol.MachineFileRequest{Path: "/tmp/a"}); !errors.Is(err, kit.ErrForbidden) {
		t.Fatalf("File(noMachine) err = %v, want kit.ErrForbidden", err)
	}

	// With machine attached but nil inner host, File returns ErrUnavailable.
	nilHost := NewGuardedHost(nil, []string{"API_KEY"}, true)
	if _, err := nilHost.File(ctx, protocol.MachineFileRequest{Path: "/tmp/a"}); !errors.Is(err, kit.ErrUnavailable) {
		t.Fatalf("File(nilHost) err = %v, want kit.ErrUnavailable", err)
	}
}
