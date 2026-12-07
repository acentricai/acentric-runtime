package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	fakeexec "github.com/acentricai/acentric-runtime/internal/executor/fake"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/fake"
)

type fakeSearchClient struct {
	mu      sync.Mutex
	queries []string
}

func (f *fakeSearchClient) Search(_ context.Context, provider, apiKey, query string) ([]core.SearchResult, error) {
	f.mu.Lock()
	f.queries = append(f.queries, provider+":"+apiKey+":"+query)
	f.mu.Unlock()
	return []core.SearchResult{
		{Title: "Result for " + query, URL: "https://example.com/search", Snippet: "Provider=" + provider},
	}, nil
}

// RecordedSearchQueries returns queries received by the deterministic fallback search client.
func (r *Runtime) RecordedSearchQueries() []string {
	r.searchClient.mu.Lock()
	defer r.searchClient.mu.Unlock()
	out := make([]string, len(r.searchClient.queries))
	copy(out, r.searchClient.queries)
	return out
}

// SetEnv overrides an environment variable read by SettingsService (e.g. ACENTRIC_SEARCH_PROVIDER).
func (r *Runtime) SetEnv(k, v string) {
	r.envMu.Lock()
	defer r.envMu.Unlock()
	if v == "" {
		delete(r.envMap, k)
	} else {
		r.envMap[k] = v
	}
}

// PauseAutoWake disables automatic harness wake on SendInput (useful when testing mailbox persistence in isolation).
func (r *Runtime) PauseAutoWake() {
	r.actorSvc.SetWakeHook(nil)
}

// ResumeAutoWake re-enables automatic harness wake on SendInput.
func (r *Runtime) ResumeAutoWake() {
	r.actorSvc.SetWakeHook(r.harnessSvc.Wake)
}

// WaitActorIdle waits until any active turn goroutine on actorID finishes.
func (r *Runtime) WaitActorIdle(t *testing.T, actorID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.harnessSvc.WaitIdle(ctx, actorID); err != nil {
		t.Fatalf("WaitActorIdle(%s): %v", actorID, err)
	}
}

// TickSchedules triggers one due-schedule sweep at the runtime's deterministic clock time.
func (r *Runtime) TickSchedules(t *testing.T) {
	t.Helper()
	if err := r.harnessSvc.TickSchedules(context.Background()); err != nil {
		t.Fatalf("TickSchedules: %v", err)
	}
}

// SeedPendingCrash simulates an engine crash right after persisting owed tool calls (before execution).
func (r *Runtime) SeedPendingCrash(t *testing.T, actorID string, calls []PendingCrashCall) {
	t.Helper()
	recs := make([]core.PendingToolCallRecord, len(calls))
	for i, c := range calls {
		recs[i] = core.PendingToolCallRecord{
			ActorID:   actorID,
			CallID:    c.CallID,
			ToolName:  c.ToolName,
			ArgsJSON:  c.ArgsJSON,
			RetrySafe: c.RetrySafe,
			Ordinal:   i,
		}
	}
	if err := r.store.SavePendingToolCalls(context.Background(), actorID, recs); err != nil {
		t.Fatalf("SavePendingToolCalls: %v", err)
	}
	r.SetActorStatus(t, actorID, protocol.ActorWorking, nil)
}

// PendingCrashCall describes one owed tool call seeded for crash-recovery fault injection.
type PendingCrashCall struct {
	CallID    string
	ToolName  string
	ArgsJSON  json.RawMessage
	RetrySafe bool
}

// RecoverActor triggers crash-recovery resumption on actorID.
func (r *Runtime) RecoverActor(t *testing.T, actorID string) {
	t.Helper()
	if err := r.harnessSvc.RecoverActor(context.Background(), actorID); err != nil {
		t.Fatalf("RecoverActor(%s): %v", actorID, err)
	}
}

// RegisterScriptedBundle registers a fake bundle with custom tool/input/subagent/config handlers.
func (r *Runtime) RegisterScriptedBundle(
	code string,
	def protocol.AgentDefinition,
	onTool func(name string, args json.RawMessage, secretFn func(string) (string, bool, error)) protocol.CallOutcome,
	onSubagent func(alias string, params json.RawMessage) protocol.CallOutcome,
	validateConfig func(raw json.RawMessage) protocol.CallOutcome,
) {
	sum := sha256.Sum256([]byte(code))
	hash := hex.EncodeToString(sum[:])
	bundle := fakeexec.Bundle{
		Definition: def,
		Handle: func(ctx context.Context, op protocol.BundleOp, bctx protocol.BundleContext, host core.BundleHost) (protocol.CallOutcome, error) {
			switch op.Op {
			case protocol.BundleOpConfigValidate:
				if validateConfig != nil {
					return validateConfig(op.Value), nil
				}
				if len(op.Value) == 0 || string(op.Value) == "null" {
					return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{}`)}, nil
				}
				return protocol.CallOutcome{OK: true, Value: op.Value}, nil
			case protocol.BundleOpInstructionsMake:
				b, _ := json.Marshal("instructions for " + bctx.Agent.Name)
				return protocol.CallOutcome{OK: true, Value: b}, nil
			case protocol.BundleOpInputHandle:
				b, _ := json.Marshal("handled:" + op.Type + ":" + string(op.Payload))
				return protocol.CallOutcome{OK: true, Value: b}, nil
			case protocol.BundleOpToolExecute:
				if onTool != nil {
					return onTool(op.Name, op.Args, func(n string) (string, bool, error) {
						return host.Secret(ctx, n)
					}), nil
				}
				return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}, nil
			case protocol.BundleOpSubagentCreate:
				if onSubagent != nil {
					return onSubagent(op.Alias, op.Params), nil
				}
				return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{}`)}, nil
			default:
				return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}, nil
			}
		},
	}
	r.fakeExec.Register(hash, bundle)
	r.fakeExec.Register(code, bundle)
}

// ScriptedProvider exposes deterministic turn scripting for a fake provider in conformance tests.
func (r *Runtime) EnqueueFakeReply(providerID, text string, toolCalls ...protocol.ToolCall) {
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
	p.EnqueueResult(core.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: providerID,
			API:      "fake-v1",
			Model:    providerID + "-default",
			Content:  content,
		},
		Usage: protocol.Usage{TotalInput: 20, Input: 20, Output: 10, DurationMs: 1},
	})
}

// EnqueueFakeError queues a normalized ProviderError on the next Generate call.
func (r *Runtime) EnqueueFakeError(providerID string, kind protocol.FailureKind, retryable bool, message string) {
	p := r.fakeProvider(providerID)
	p.EnqueueError(&core.ProviderError{Kind: kind, Retryable: retryable, Message: message, RetryAfterMs: 5})
}

// BlockNextFakeGenerate blocks the next Generate call until ctx is cancelled (for interrupt/abort tests).
func (r *Runtime) BlockNextFakeGenerate(providerID string, started chan struct{}) {
	p := r.fakeProvider(providerID)
	var once sync.Once
	p.SetGenerateHook(func(ctx context.Context, _ core.GenerateRequest) (core.GenerateResult, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		p.SetGenerateHook(nil)
		return core.GenerateResult{}, ctx.Err()
	})
}

// RecordedRequestSummary exposes system prompt, tool names, and projected messages from recorded provider calls.
type RecordedRequestSummary struct {
	SystemPrompt string
	ToolNames    []string
	Messages     []RecordedMessageSummary
	// Compact: the call asked the provider to compact what it was sent.
	Compact bool
}

type RecordedMessageSummary struct {
	Role      string
	Text      string
	Parts     []protocol.ContentPart
	Assistant *protocol.AssistantMessage
}

// FakeProviderRequests returns all requests captured by providerID ("fake" or "fake-alt").
func (r *Runtime) FakeProviderRequests(providerID string) []RecordedRequestSummary {
	p := r.fakeProvider(providerID)
	reqs := p.Requests()
	out := make([]RecordedRequestSummary, 0, len(reqs))
	for _, req := range reqs {
		names := make([]string, 0, len(req.Tools))
		for _, t := range req.Tools {
			names = append(names, t.Name)
		}
		msgs := make([]RecordedMessageSummary, 0, len(req.Messages))
		for _, m := range req.Messages {
			var partsCopy []protocol.ContentPart
			if len(m.Parts) > 0 {
				partsCopy = make([]protocol.ContentPart, len(m.Parts))
				copy(partsCopy, m.Parts)
			}
			msgs = append(msgs, RecordedMessageSummary{Role: m.Role, Text: m.Text, Parts: partsCopy, Assistant: m.Assistant})
		}
		out = append(out, RecordedRequestSummary{
			SystemPrompt: req.SystemPrompt,
			ToolNames:    names,
			Messages:     msgs,
			Compact:      req.Compact,
		})
	}
	return out
}

func (r *Runtime) fakeProvider(id string) interface {
	EnqueueResult(core.GenerateResult)
	EnqueueError(error)
	SetGenerateHook(func(context.Context, core.GenerateRequest) (core.GenerateResult, error))
	Requests() []core.GenerateRequest
} {
	if id == "fake-alt" {
		return r.fakeAlt
	}
	return r.fakeAPI
}

func (r *Runtime) fakeByID(id string) *fake.Provider {
	if id == "fake-alt" {
		return r.fakeAlt
	}
	return r.fakeAPI
}

// SetFakeCompaction sets how a fake provider compacts a conversation.
func (r *Runtime) SetFakeCompaction(providerID string, mode protocol.CompactionMode) {
	r.fakeByID(providerID).SetCompaction(mode)
}

// SetFakeBindsReasoning sets whether a fake provider's reasoning is bound to what came before it.
func (r *Runtime) SetFakeBindsReasoning(providerID string, binds bool) {
	r.fakeByID(providerID).SetBindsReasoning(binds)
}

// EnqueueFakeContent queues an answer made of the given content blocks, with the given usage.
func (r *Runtime) EnqueueFakeContent(providerID string, content []map[string]any, usage protocol.Usage) {
	r.fakeByID(providerID).EnqueueResult(core.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: providerID,
			API:      "fake-v1",
			Model:    providerID + "-default",
			Content:  content,
		},
		Usage: usage,
	})
}
