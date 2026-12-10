package harness

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/mcp"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// AcquireDataLock acquires the runtime's exclusive OS flock on <dir>/server.lock.
func AcquireDataLock(dir string) (func() error, error) {
	lock, err := ops.AcquireDataLock(dir)
	if err != nil {
		return nil, err
	}
	return lock.Release, nil
}

// RecoverAll runs boot-time recovery on the runtime's Harness and returns the count of recovered actors.
func (r *Runtime) RecoverAll(t *testing.T) int {
	t.Helper()
	if err := r.machineSvc.ResumeCommands(context.Background()); err != nil {
		t.Fatalf("ResumeCommands: %v", err)
	}
	n, err := r.harnessSvc.RecoverAll(context.Background())
	if err != nil {
		t.Fatalf("RecoverAll: %v", err)
	}
	return n
}

// CloseHarness performs graceful turn draining on the runtime's Harness.
func (r *Runtime) CloseHarness(ctx context.Context) error {
	return r.harnessSvc.Close(ctx)
}

// WakeActor triggers an asynchronous wake on actorID.
func (r *Runtime) WakeActor(actorID string) {
	r.harnessSvc.Wake(actorID)
}

// SeedStoppingActor records an unfinished cascading-abort marker (actor_stopping) in SQLite.
func (r *Runtime) SeedStoppingActor(t *testing.T, actorID string) {
	t.Helper()
	if err := r.store.MarkActorStopping(context.Background(), actorID, r.Now().UnixMilli()); err != nil {
		t.Fatalf("MarkActorStopping(%s): %v", actorID, err)
	}
}

// SeedOrphanedRunningTask inserts a running detached bash/code task row (simulating a pre-crash orphan).
func (r *Runtime) SeedOrphanedRunningTask(t *testing.T, actorID string, kind protocol.TaskKind, taskID, label string) {
	t.Helper()
	now := r.Now().UnixMilli()
	err := r.store.CreateTask(context.Background(), engine.TaskRecord{
		ID:        taskID,
		ActorID:   actorID,
		Kind:      kind,
		Label:     label,
		Status:    protocol.TaskRunning,
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateTask(%s/%s): %v", actorID, taskID, err)
	}
}

// EnqueueFakeReplyWithUsage queues a scripted reply with custom token Usage for compaction tests.
func (r *Runtime) EnqueueFakeReplyWithUsage(providerID, text string, usage protocol.Usage, toolCalls ...protocol.ToolCall) {
	p := r.fakeProvider(providerID)
	content := []map[string]any{
		{"type": "reasoning", "text": "internal thought from " + providerID},
	}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	for _, tc := range toolCalls {
		var args any = map[string]any{}
		if len(tc.Arguments) > 0 {
			_ = json.Unmarshal(tc.Arguments, &args)
		}
		content = append(content, map[string]any{
			"type":      "tool_call",
			"id":        tc.ID,
			"name":      tc.Name,
			"arguments": args,
		})
	}
	p.EnqueueResult(providers.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: providerID,
			Format:   "fake-v1",
			Model:    providerID + "-default",
			Content:  content,
		},
		Usage: usage,
	})
}

// SetConcurrencyProbe installs a GenerateHook on providerID that sleeps delay per call while measuring
// peak concurrent in-flight calls (verifying MaxConcurrentTurns semaphore enforcement).
func (r *Runtime) SetConcurrencyProbe(providerID string, delay time.Duration) (peak func() int) {
	p := r.fakeProvider(providerID)
	var inflight int64
	var maxSeen int64
	p.SetGenerateHook(func(ctx context.Context, req providers.GenerateRequest) (providers.GenerateResult, error) {
		cur := atomic.AddInt64(&inflight, 1)
		defer atomic.AddInt64(&inflight, -1)
		for {
			prev := atomic.LoadInt64(&maxSeen)
			if cur <= prev || atomic.CompareAndSwapInt64(&maxSeen, prev, cur) {
				break
			}
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return providers.GenerateResult{}, ctx.Err()
		}
		model := req.Model
		if model == "" {
			model = providerID + "-default"
		}
		return providers.GenerateResult{
			Message: protocol.AssistantMessage{
				Role:     "assistant",
				Provider: providerID,
				Format:   "fake-v1",
				Model:    model,
				Content: []map[string]any{
					{"type": "text", "text": "concurrency-ok"},
				},
			},
			Usage: protocol.Usage{TotalInput: 10, Input: 10, Output: 5, DurationMs: delay.Milliseconds()},
		}, nil
	})
	return func() int { return int(atomic.LoadInt64(&maxSeen)) }
}

// ClearGenerateHook removes any active GenerateHook on providerID.
func (r *Runtime) ClearGenerateHook(providerID string) {
	r.fakeProvider(providerID).SetGenerateHook(nil)
}

// ResetFakeRequests clears recorded requests on providerID.
func (r *Runtime) ResetFakeRequests(providerID string) {
	if providerID == "fake-alt" {
		r.fakeAlt.ResetRequests()
		return
	}
	r.fakeAPI.ResetRequests()
}

// CallMCPBlocked invokes an egress-hardened MCP client (BlockPrivateNetworks: true) against endpoint.
func CallMCPBlocked(endpoint string) error {
	c := mcp.NewClientWithOptions(mcp.Options{BlockPrivateNetworks: true})
	_, err := c.ListTools(context.Background(), endpoint, nil)
	return err
}
