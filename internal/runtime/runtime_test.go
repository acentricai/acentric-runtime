package runtime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/blob"
	fakeexec "github.com/acentricai/acentric-runtime/internal/executors/fake"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/machines/sandbox"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/fake"
	"github.com/acentricai/acentric-runtime/internal/runtime"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
)

func TestRuntimeCompositionHealthRecoverAndShutdown(t *testing.T) {
	ctx := context.Background()
	sqStore, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer sqStore.Close()

	sealer, err := kit.NewAESGCMSealer(bytes.Repeat([]byte{0x22}, 32))
	if err != nil {
		t.Fatalf("new sealer: %v", err)
	}
	now := func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) }

	rt, err := runtime.New(ctx, runtime.Config{
		Store:            sqStore.Store,
		Blobs:            blob.NewMemory(),
		Sealer:           sealer,
		Executor:         fakeexec.New(),
		Providers:        []providers.ModelProvider{fake.NewAPIKeyProvider("fake", true, now)},
		SandboxProviders: []machines.SandboxProvider{sandbox.NewFakeProvider()},
		Now:              now,
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}

	if rt.SetupToken == "" {
		t.Fatal("expected non-empty one-time setup token on fresh store")
	}

	recovered, err := rt.Recover(ctx)
	if err != nil || recovered != 0 {
		t.Fatalf("Recover() = (%d, %v), want (0, nil)", recovered, err)
	}

	api := rt.NewServer(runtime.ServerOptions{})
	ts := httptest.NewServer(api)
	defer ts.Close()

	// Readiness probe checks store connectivity automatically.
	resp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health status = %d, want 200", resp.StatusCode)
	}
	var ready protocol.Readiness
	if err := json.NewDecoder(resp.Body).Decode(&ready); err != nil {
		t.Fatalf("decode readiness: %v", err)
	}
	if !ready.OK {
		t.Fatalf("expected readiness OK=true, got %+v", ready)
	}

	// Prometheus metrics handler responds cleanly.
	mrec := httptest.NewRecorder()
	rt.MetricsHandler().ServeHTTP(mrec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if mrec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", mrec.Code)
	}

	// Start background loops (twice to verify idempotency), then Close without cancelling loopCtx first
	// to prove Close itself cancels and waits for all background loop goroutines cleanly.
	rt.StartLoops(ctx, runtime.LoopOptions{})
	rt.StartLoops(ctx, runtime.LoopOptions{})

	if err := rt.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestRuntimeValidationAndExtraReady(t *testing.T) {
	ctx := context.Background()
	sqStore, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer sqStore.Close()

	// Backups configured without Store returns clean error instead of panicking.
	if _, err := runtime.New(ctx, runtime.Config{
		Store:    sqStore.Store,
		Blobs:    blob.NewMemory(),
		Executor: fakeexec.New(),
		Backups:  &runtime.BackupsConfig{},
	}); err == nil {
		t.Fatal("expected error when Backups.Store is nil")
	}

	rt, err := runtime.New(ctx, runtime.Config{
		Store:    sqStore.Store,
		Blobs:    blob.NewMemory(),
		Executor: fakeexec.New(),
	})
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	defer func() { _ = rt.Close(ctx) }()

	api := rt.NewServer(runtime.ServerOptions{
		ExtraReady: func(context.Context) []string { return []string{"it is stopping"} },
	})
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /health with ExtraReady problem = %d, want 503", rec.Code)
	}
}
