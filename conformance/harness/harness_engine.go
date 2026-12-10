package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/executors"
	fakeexec "github.com/acentricai/acentric-runtime/internal/executors/fake"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/fake"
	"github.com/acentricai/acentric-runtime/internal/search"
)

type fakeSearchClient struct {
	mu      sync.Mutex
	queries []string
}

// RejectedSearchKey is the API key the fake search providers refuse.
const RejectedSearchKey = "rejected-search-key"

func (f *fakeSearchClient) Search(_ context.Context, provider, apiKey, query string) ([]search.Result, error) {
	if apiKey == RejectedSearchKey {
		return nil, fmt.Errorf("%w: search HTTP 401", kit.ErrSearchKeyRejected)
	}
	f.mu.Lock()
	f.queries = append(f.queries, provider+":"+apiKey+":"+query)
	f.mu.Unlock()
	return []search.Result{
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
	recs := make([]engine.PendingToolCallRecord, len(calls))
	for i, c := range calls {
		recs[i] = engine.PendingToolCallRecord{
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
	for _, c := range calls {
		if len(c.Result) == 0 {
			continue
		}
		if err := r.store.SetPendingToolCallResult(context.Background(), actorID, c.CallID, c.Result); err != nil {
			t.Fatalf("SetPendingToolCallResult: %v", err)
		}
	}
	r.SetActorStatus(t, actorID, protocol.ActorWorking, nil)
}

// SeedModelCutOff leaves actorID as a restart would that cut off its model's call for the
// cutOffs-th time before: working, with no calls owed.
func (r *Runtime) SeedModelCutOff(t *testing.T, actorID string, cutOffs int) {
	t.Helper()
	turn, err := r.store.GetActorTurn(context.Background(), actorID)
	if errors.Is(err, kit.ErrNotFound) {
		turn = engine.ActorTurnRecord{ActorID: actorID, StartSeq: 1}
	} else if err != nil {
		t.Fatalf("GetActorTurn: %v", err)
	}
	turn.CutOffs = cutOffs
	if err := r.store.PutActorTurn(context.Background(), turn); err != nil {
		t.Fatalf("PutActorTurn: %v", err)
	}
	r.SetActorStatus(t, actorID, protocol.ActorWorking, nil)
}

// ActorTurn is what the engine keeps of actorID's turn: where it started, and its cut-offs.
func (r *Runtime) ActorTurn(t *testing.T, actorID string) engine.ActorTurnRecord {
	t.Helper()
	turn, err := r.store.GetActorTurn(context.Background(), actorID)
	if err != nil {
		t.Fatalf("GetActorTurn: %v", err)
	}
	return turn
}

// PendingToolCalls is what actorID owes of its tool calls, with the results of those that ended.
func (r *Runtime) PendingToolCalls(t *testing.T, actorID string) []engine.PendingToolCallRecord {
	t.Helper()
	calls, err := r.store.ListPendingToolCalls(context.Background(), actorID)
	if err != nil {
		t.Fatalf("ListPendingToolCalls: %v", err)
	}
	return calls
}

// PendingCrashCall describes one owed tool call seeded for crash-recovery fault injection.
type PendingCrashCall struct {
	CallID    string
	ToolName  string
	ArgsJSON  json.RawMessage
	RetrySafe bool
	// Result is the call's result, kept as it ended before the restart: none, it had not.
	Result json.RawMessage
}

// RecoverActor triggers crash-recovery resumption on actorID.
func (r *Runtime) RecoverActor(t *testing.T, actorID string) {
	t.Helper()
	if err := r.harnessSvc.RecoverActor(context.Background(), actorID); err != nil {
		t.Fatalf("RecoverActor(%s): %v", actorID, err)
	}
}

// InputHandler is a scripted bundle's handler of its inputs.
type InputHandler func(typ string, payload json.RawMessage) protocol.CallOutcome

// SetInputHandler gives the scripted bundle of code a handler of its inputs, in place of the one
// that takes every input as "handled:<type>:<payload>".
func (r *Runtime) SetInputHandler(code string, fn InputHandler) { r.inputHandlers.Store(code, fn) }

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
		Handle: func(ctx context.Context, op protocol.BundleOp, bctx protocol.BundleContext, host executors.BundleHost) (protocol.CallOutcome, error) {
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
				if fn, ok := r.inputHandlers.Load(code); ok {
					return fn.(InputHandler)(op.Type, op.Payload), nil
				}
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
	r.EnqueueFakeStop(providerID, "", text, toolCalls...)
}

// EnqueueFakeStop queues an answer that stopped as stop says ("refusal", "length", ...; empty is
// as the provider decides).
func (r *Runtime) EnqueueFakeStop(providerID, stop, text string, toolCalls ...protocol.ToolCall) {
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
		Usage:      protocol.Usage{TotalInput: 20, Input: 20, Output: 10, DurationMs: 1},
		StopReason: providers.StopReason(stop),
	})
}

// EnqueueFakeError queues a normalized ProviderError on the next Generate call.
func (r *Runtime) EnqueueFakeError(providerID string, kind protocol.FailureKind, retryable bool, message string) {
	p := r.fakeProvider(providerID)
	p.EnqueueError(&providers.ProviderError{Kind: kind, Retryable: retryable, Message: message, RetryAfterMs: 5})
}

// BlockNextFakeGenerate blocks the next Generate call until ctx is cancelled (for interrupt/abort tests).
func (r *Runtime) BlockNextFakeGenerate(providerID string, started chan struct{}) {
	p := r.fakeProvider(providerID)
	var once sync.Once
	p.SetGenerateHook(func(ctx context.Context, _ providers.GenerateRequest) (providers.GenerateResult, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		p.SetGenerateHook(nil)
		return providers.GenerateResult{}, ctx.Err()
	})
}

// RecordedRequestSummary exposes system prompt, tool names, and projected messages from recorded provider calls.
type RecordedRequestSummary struct {
	SystemPrompt string
	ToolNames    []string
	// Tools are the tools offered, with their descriptions and schemas.
	Tools    []RecordedTool
	Messages []RecordedMessageSummary
	// Compact: the call asked the provider to compact what it was sent.
	Compact bool
	// Reasoning is the level the call was sent with.
	Reasoning protocol.Reasoning
	// AllowedTools names the only tools the model could call, when not nil.
	AllowedTools []string
}

type RecordedMessageSummary struct {
	Role      string
	Text      string
	Parts     []protocol.ContentPart
	Assistant *protocol.AssistantMessage
	// Native is a message of the provider's own (role "native").
	Native map[string]any
}

// RecordedTool is a tool a model was offered.
type RecordedTool struct {
	Name        string
	Description string
	Schema      map[string]any
}

func recordedTools(tools []providers.ToolSpec) []RecordedTool {
	out := make([]RecordedTool, 0, len(tools))
	for _, t := range tools {
		out = append(out, RecordedTool{Name: t.Name, Description: t.Description, Schema: t.Schema})
	}
	return out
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
			msgs = append(msgs, RecordedMessageSummary{Role: m.Role, Text: m.Text, Parts: partsCopy, Assistant: m.Assistant, Native: m.Native})
		}
		out = append(out, RecordedRequestSummary{
			SystemPrompt: req.SystemPrompt,
			ToolNames:    names,
			Tools:        recordedTools(req.Tools),
			Messages:     msgs,
			Compact:      req.Compact,
			Reasoning:    req.Reasoning,
			AllowedTools: req.AllowedTools,
		})
	}
	return out
}

func (r *Runtime) fakeProvider(id string) interface {
	EnqueueResult(providers.GenerateResult)
	EnqueueError(error)
	SetGenerateHook(func(context.Context, providers.GenerateRequest) (providers.GenerateResult, error))
	Requests() []providers.GenerateRequest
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

// SetFakeCompaction sets how a fake provider compacts a conversation: by its own compaction of
// the whole conversation or of its older part, or by a summary the engine writes.
func (r *Runtime) SetFakeCompaction(providerID string, kind protocol.CompactionMode) {
	r.fakeByID(providerID).SetCompaction(protocol.CompactionMode(kind))
}

// SetFakeBindsReasoning sets whether a fake provider's reasoning is bound to what came before it.
func (r *Runtime) SetFakeBindsReasoning(providerID string, binds bool) {
	r.fakeByID(providerID).SetBindsReasoning(binds)
}

// SetFakeToolsInPlace sets whether a fake provider's models are given tools in their
// conversation.
func (r *Runtime) SetFakeToolsInPlace(providerID string, inPlace bool) {
	r.fakeByID(providerID).SetToolsInPlace(inPlace)
}

// SetFakeMaxInput sets the most tokens a fake provider's models read; zero is their whole window.
func (r *Runtime) SetFakeMaxInput(providerID string, tokens int) {
	r.fakeByID(providerID).SetMaxInput(tokens)
}

// SetFakeModelInput sets what one of a fake provider's models takes.
func (r *Runtime) SetFakeModelInput(providerID, model string, input []protocol.InputKind) {
	r.fakeByID(providerID).SetModelInput(model, input)
}

// EnqueueFakeContent queues an answer made of the given content blocks, with the given usage.
func (r *Runtime) EnqueueFakeContent(providerID string, content []map[string]any, usage protocol.Usage) {
	r.fakeByID(providerID).EnqueueResult(providers.GenerateResult{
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
