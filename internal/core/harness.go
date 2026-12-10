package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	actorStoreMaxBytes = 10 << 20 // 10 MiB per-actor durable code KV store cap
	defaultMaxRetries  = 4
	// maxCutOffs is how many times a restart may cut off a turn's call of the model before the
	// turn fails instead of making it again ([HAR-030]).
	maxCutOffs = 5
)

// HarnessOptions tunes retry timing, turn concurrency, and detached task wait behavior.
type HarnessOptions struct {
	MaxRetries         int
	InitialBackoff     time.Duration
	MaxBackoff         time.Duration
	MaxConcurrentTurns int
	DefaultTaskWait    time.Duration
	// TaskFloor is how long a task a call waits for runs before a person's message moves it to
	// the background ([HAR-020]).
	TaskFloor time.Duration
}

// Harness drives durable actor turns, crash recovery, built-in tools, schedules, subagents,
// MCP dispatch, fallback search, and non-destructive compaction.
type Harness struct {
	store    Store
	blobs    BlobStore
	bus      EventBus
	sealer   Sealer
	executor Executor
	registry *ProviderRegistry
	actors   *ActorService
	settings *SettingsService
	machines *MachineService
	usage    UsageRecorder
	audit    AuditRecorder
	code     CodeRunner
	mcp      MCPClient
	search   SearchClient
	now      func() time.Time
	opts     HarnessOptions

	sem chan struct{}

	mu      sync.Mutex
	closing bool
	running map[string]*activeTurn

	bgMu    sync.Mutex
	bgTasks map[string]*bgTaskHandle

	mailMu   sync.Mutex
	mailSubs map[string]map[chan struct{}]struct{}
}

var _ ToolProxyHandler = (*Harness)(nil)

// SetMachines attaches the MachineService used by machine:true actors for bash, scheduled bash, and isolate file bridging.
func (h *Harness) SetMachines(m *MachineService) {
	h.machines = m
}

// SetOps attaches usage and audit recorders for immutable model-call metering and control-plane auditing.
func (h *Harness) SetOps(usage UsageRecorder, audit AuditRecorder) {
	h.usage = usage
	h.audit = audit
}

type activeTurn struct {
	cancel      context.CancelFunc
	interrupted bool
	done        chan struct{}
}

// NewHarness constructs a Harness and registers its wake hook onto actors.
func NewHarness(
	store Store,
	blobs BlobStore,
	bus EventBus,
	sealer Sealer,
	executor Executor,
	registry *ProviderRegistry,
	actors *ActorService,
	settings *SettingsService,
	code CodeRunner,
	mcp MCPClient,
	search SearchClient,
	now func() time.Time,
	opts HarnessOptions,
) *Harness {
	if now == nil {
		now = time.Now
	}
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = defaultMaxRetries
	}
	if opts.InitialBackoff <= 0 {
		opts.InitialBackoff = time.Second
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 30 * time.Second
	}
	if opts.MaxConcurrentTurns <= 0 {
		opts.MaxConcurrentTurns = defaultMaxConcurrentTurns
	}
	if opts.DefaultTaskWait <= 0 {
		opts.DefaultTaskWait = defaultTaskWait
	}
	if opts.TaskFloor <= 0 {
		opts.TaskFloor = defaultTaskFloor
	}
	h := &Harness{
		store:    store,
		blobs:    blobs,
		bus:      bus,
		sealer:   sealer,
		executor: executor,
		registry: registry,
		actors:   actors,
		settings: settings,
		code:     code,
		mcp:      mcp,
		search:   search,
		now:      now,
		opts:     opts,
		sem:      make(chan struct{}, opts.MaxConcurrentTurns),
		running:  make(map[string]*activeTurn),
		bgTasks:  make(map[string]*bgTaskHandle),
		mailSubs: make(map[string]map[chan struct{}]struct{}),
	}
	if actors != nil {
		actors.SetWakeHook(h.Wake)
		actors.SetInputHandler(h.handleInput)
		if settings != nil {
			actors.SetSettings(settings)
		}
	}
	if settings != nil && search != nil {
		settings.SetSearchValidator(func(ctx context.Context, prov, key string) error {
			_, err := search.Search(ctx, prov, key, "acentric")
			return err
		})
	}
	return h
}

// Wake schedules a background single-flight turn runner for actorID if not already active.
func (h *Harness) Wake(actorID string) {
	h.mailArrived(actorID)
	h.wakeInternal(actorID, false)
}

// WaitIdle blocks until any active turn goroutine for actorID finishes (useful in tests & shutdown).
func (h *Harness) WaitIdle(ctx context.Context, actorID string) error {
	for {
		h.mu.Lock()
		at := h.running[actorID]
		h.mu.Unlock()
		if at == nil {
			return nil
		}
		select {
		case <-at.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// RecoverActor resumes an actor after an engine crash/restart:
// unfinished retrySafe:true calls re-execute, retrySafe:false calls receive a cut-off error,
// and the turn resumes cleanly.
func (h *Harness) RecoverActor(ctx context.Context, actorID string) error {
	actor, err := h.store.GetActor(ctx, actorID)
	if err != nil {
		return err
	}
	if actor.Status == protocol.ActorArchived {
		return nil
	}
	pendingCalls, err := h.store.ListPendingToolCalls(ctx, actorID)
	if err != nil {
		return err
	}
	if len(pendingCalls) == 0 && actor.Status != protocol.ActorWorking {
		return nil
	}

	h.mu.Lock()
	if _, active := h.running[actorID]; active {
		h.mu.Unlock()
		return nil
	}
	turnCtx, cancel := context.WithCancel(ctx)
	at := &activeTurn{cancel: cancel, done: make(chan struct{})}
	h.running[actorID] = at
	h.mu.Unlock()

	defer func() {
		cancel()
		h.mu.Lock()
		delete(h.running, actorID)
		close(at.done)
		h.mu.Unlock()
	}()

	h.runLoop(turnCtx, actorID, at, true)
	return nil
}

// Interrupt ends an active turn cleanly while keeping pending mailbox & running tasks intact.
func (h *Harness) Interrupt(ctx context.Context, p protocol.Principal, actorID string) (protocol.Actor, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsStop, agent.ID, agent.Name, actor.ID) {
		return protocol.Actor{}, fmt.Errorf("%w: requires actors:stop permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.Actor{}, fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}
	h.cancelActive(actor.ID)
	_ = h.WaitIdle(ctx, actor.ID)
	return h.actors.GetActor(ctx, p, actor.ID)
}

// Abort hard-stops an actor: interrupts active turn, stops all running tasks & direct subagents,
// and marks waiting mailbox inputs quiet.
func (h *Harness) Abort(ctx context.Context, p protocol.Principal, actorID string) (protocol.AbortResponse, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.AbortResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsStop, agent.ID, agent.Name, actor.ID) {
		return protocol.AbortResponse{}, fmt.Errorf("%w: requires actors:stop permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.AbortResponse{}, fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}

	_ = h.store.MarkActorStopping(ctx, actor.ID, h.now().UnixMilli())
	defer func() { _ = h.store.ClearActorStopping(context.Background(), actor.ID) }()

	interrupted := h.cancelActive(actor.ID)
	_ = h.WaitIdle(ctx, actor.ID)

	// If the actor was left in status="working" in durable storage (e.g. crash before abort finished),
	// clear any owed tool calls and transition it cleanly to idle/interrupted.
	if fresh, err := h.store.GetActor(ctx, actor.ID); err == nil && fresh.Status == protocol.ActorWorking {
		_ = h.store.ClearPendingToolCalls(ctx, actor.ID)
		_, _ = h.actors.TransitionStatus(ctx, actor.ID, fresh.Epoch, protocol.ActorIdle, &protocol.TurnEnd{
			End: "interrupted",
			At:  h.now().UnixMilli(),
		})
		interrupted = true
	}

	// Stop all running tasks (including detached background bash/code tasks)
	runningTasks, err := h.store.ListTasks(ctx, actor.ID, true)
	if err != nil {
		return protocol.AbortResponse{}, err
	}
	nowMs := h.now().UnixMilli()
	for _, t := range runningTasks {
		h.stopDetachedTask(actor.ID, t.ID)
		if t.Kind == protocol.TaskBash && h.machines != nil && actor.MachineID != nil && *actor.MachineID != "" {
			h.machines.StopCommandInternal(ctx, *actor.MachineID, actor.ID, t.ID)
		}
		t.Status = protocol.TaskStopped
		t.NextRunAt = nil
		t.UpdatedAt = nowMs
		_ = h.store.UpdateTask(ctx, t)
	}

	// Abort direct subagents
	children, _, err := h.store.ListActors(ctx, ActorListFilter{ParentID: actor.ID}, 200, "")
	if err != nil {
		return protocol.AbortResponse{}, err
	}
	stoppedAgents := 0
	for _, child := range children {
		if child.Status == protocol.ActorArchived {
			continue
		}
		if _, err := h.Abort(ctx, p, child.ID); err == nil {
			stoppedAgents++
		}
	}

	// Mark waiting mailbox inputs quiet
	_, _ = h.store.MarkPendingInputsQuiet(ctx, actor.ID)
	if h.audit != nil {
		h.audit.RecordAudit(ctx, p, "actor.abort", "actor", actor.ID, derefStr(actor.Name), map[string]any{
			"interrupted": interrupted,
			"tasks":       len(runningTasks),
			"agents":      stoppedAgents,
		})
	}

	dto, err := h.actors.GetActor(ctx, p, actor.ID)
	if err != nil {
		return protocol.AbortResponse{}, err
	}
	return protocol.AbortResponse{
		Actor:       dto,
		Interrupted: interrupted,
		Tasks:       len(runningTasks),
		Agents:      stoppedAgents,
	}, nil
}

// Retry re-runs a failed turn (lastTurn.end == "failed").
func (h *Harness) Retry(ctx context.Context, p protocol.Principal, actorID string) (protocol.Actor, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsSend, agent.ID, agent.Name, actor.ID) {
		return protocol.Actor{}, fmt.Errorf("%w: requires actors:send permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.Actor{}, fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}
	if actor.Status == protocol.ActorWorking {
		return protocol.Actor{}, fmt.Errorf("%w: actor is already working", ErrActorBusy)
	}
	if actor.LastTurn == nil || actor.LastTurn.End != "failed" {
		return protocol.Actor{}, fmt.Errorf("%w: actor's last turn did not fail", ErrConflict)
	}

	h.mu.Lock()
	if _, active := h.running[actor.ID]; active {
		h.mu.Unlock()
		return protocol.Actor{}, fmt.Errorf("%w: actor is already working", ErrActorBusy)
	}
	turnCtx, cancel := context.WithCancel(context.Background())
	at := &activeTurn{cancel: cancel, done: make(chan struct{})}
	h.running[actor.ID] = at
	h.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			h.mu.Lock()
			delete(h.running, actor.ID)
			close(at.done)
			h.mu.Unlock()
		}()
		h.runLoop(turnCtx, actor.ID, at, true)
	}()

	return h.actors.GetActor(ctx, p, actor.ID)
}

// Compact performs non-destructive conversation compaction between turns and appends a post-compaction <notice>.
func (h *Harness) Compact(ctx context.Context, p protocol.Principal, actorID string) (protocol.CompactResponse, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.CompactResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsWrite, agent.ID, agent.Name, actor.ID) {
		return protocol.CompactResponse{}, fmt.Errorf("%w: requires actors:write permission", ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.CompactResponse{}, fmt.Errorf("%w: actor is archived", ErrActorArchived)
	}
	if actor.Status == protocol.ActorWorking {
		return protocol.CompactResponse{}, fmt.Errorf("%w: cannot compact while actor is working", ErrActorBusy)
	}

	prov, ok := h.registry.Get(actor.Model.Provider)
	if !ok {
		return protocol.CompactResponse{}, fmt.Errorf("%w: provider %q not registered", ErrUnavailable, actor.Model.Provider)
	}
	dep, err := h.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return protocol.CompactResponse{}, err
	}
	st, err := h.prepareStep(ctx, actor, dep, prov)
	if err != nil {
		return protocol.CompactResponse{}, err
	}
	if len(st.view.entries) == 0 {
		return protocol.CompactResponse{Compacted: false}, nil
	}
	// The recent turns are kept as they are, as in any compaction ([HAR-013]).
	rec, err := h.compactNow(ctx, actor, dep, prov, st)
	if err != nil {
		if ctx.Err() != nil {
			return protocol.CompactResponse{}, err
		}
		return protocol.CompactResponse{}, fmt.Errorf("%w: the conversation could not be compacted: %v", ErrProviderFailed, err)
	}
	if rec == nil {
		return protocol.CompactResponse{Compacted: false}, nil
	}
	dto := toCompactionDTO(*rec)
	return protocol.CompactResponse{Compacted: true, Compaction: &dto}, nil
}

// ListCompactions returns past compaction records, newest first.
func (h *Harness) ListCompactions(ctx context.Context, p protocol.Principal, actorID string) (protocol.CompactionListResponse, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.CompactionListResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.CompactionListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}
	recs, err := h.store.ListCompactions(ctx, actor.ID)
	if err != nil {
		return protocol.CompactionListResponse{}, err
	}
	items := make([]protocol.Compaction, 0, len(recs))
	for _, r := range recs {
		items = append(items, toCompactionDTO(r))
	}
	return protocol.CompactionListResponse{Items: items}, nil
}

// ListTasks lists tasks (code/bash/schedule) for an actor.
func (h *Harness) ListTasks(ctx context.Context, p protocol.Principal, actorID string, runningOnly bool) (protocol.TaskListResponse, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.TaskListResponse{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.TaskListResponse{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}
	recs, err := h.store.ListTasks(ctx, actor.ID, runningOnly)
	if err != nil {
		return protocol.TaskListResponse{}, err
	}
	items := make([]protocol.Task, 0, len(recs))
	for _, r := range recs {
		items = append(items, toTaskDTO(r))
	}
	return protocol.TaskListResponse{Items: items}, nil
}

// GetTask returns full task detail including spec, result, and logs.
func (h *Harness) GetTask(ctx context.Context, p protocol.Principal, actorID, taskID string) (protocol.TaskDetail, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.TaskDetail{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsRead, agent.ID, agent.Name, actor.ID) {
		return protocol.TaskDetail{}, fmt.Errorf("%w: requires actors:read permission", ErrForbidden)
	}
	rec, err := h.store.GetTask(ctx, actor.ID, taskID)
	if err != nil {
		return protocol.TaskDetail{}, err
	}
	return protocol.TaskDetail{
		Task:   toTaskDTO(*rec),
		Spec:   rec.SpecJSON,
		Result: rec.ResultJSON,
		Logs:   rec.Logs,
	}, nil
}

// StopTask stops a running task or schedule.
func (h *Harness) StopTask(ctx context.Context, p protocol.Principal, actorID, taskID string) (protocol.Task, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, actorID)
	if err != nil {
		return protocol.Task{}, err
	}
	if !canActorByAgent(p, protocol.PermActorsStop, agent.ID, agent.Name, actor.ID) {
		return protocol.Task{}, fmt.Errorf("%w: requires actors:stop permission", ErrForbidden)
	}
	rec, err := h.store.GetTask(ctx, actor.ID, taskID)
	if err != nil {
		return protocol.Task{}, err
	}
	if rec.Status == protocol.TaskRunning {
		h.stopDetachedTask(actor.ID, rec.ID)
		if rec.Kind == protocol.TaskBash && h.machines != nil && actor.MachineID != nil && *actor.MachineID != "" {
			h.machines.StopCommandInternal(ctx, *actor.MachineID, actor.ID, rec.ID)
		}
		rec.Status = protocol.TaskStopped
		rec.NextRunAt = nil
		rec.UpdatedAt = h.now().UnixMilli()
		if err := h.store.UpdateTask(ctx, *rec); err != nil {
			return protocol.Task{}, err
		}
	}
	return toTaskDTO(*rec), nil
}

// TickSchedules evaluates all due schedules (next_run_at <= now). Safe to call on a ticker or in tests.
func (h *Harness) TickSchedules(ctx context.Context) error {
	now := h.now()
	due, err := h.store.ListDueSchedules(ctx, now.UnixMilli())
	if err != nil {
		return err
	}
	for _, task := range due {
		h.fireSchedule(ctx, task, now)
	}
	return nil
}

// --- Turn State Machine ---

func (h *Harness) cancelActive(actorID string) bool {
	h.mu.Lock()
	at := h.running[actorID]
	if at != nil {
		at.interrupted = true
		at.cancel()
	}
	h.mu.Unlock()
	return at != nil
}

func (h *Harness) runLoop(ctx context.Context, actorID string, at *activeTurn, forceStart bool) {
	first := forceStart
	started := false
	for {
		if ctx.Err() != nil {
			return
		}
		actor, agent, err := h.actors.loadActorAndAgent(ctx, actorID)
		if err != nil || actor.Status == protocol.ActorArchived {
			return
		}

		pendingInputs, err := h.store.CountPendingInputs(ctx, actorID)
		if err != nil {
			return
		}
		pendingCalls, err := h.store.ListPendingToolCalls(ctx, actorID)
		if err != nil {
			return
		}
		if !first && pendingInputs == 0 && len(pendingCalls) == 0 {
			return
		}
		first = false

		recovering := forceStart && !started
		started = true
		h.executeSingleTurn(ctx, actor, agent, at, pendingCalls, recovering)
	}
}

// executeSingleTurn runs a turn, or, recovering, goes on with the one a restart cut off.
func (h *Harness) executeSingleTurn(ctx context.Context, actor *ActorRecord, agent *AgentRecord, at *activeTurn, recoveringCalls []PendingToolCallRecord, recovering bool) {
	if !h.acquireTurnSlot(ctx) {
		return
	}
	defer h.releaseTurnSlot()

	// 1. Auto-upgrade unpinned actor to latest activeDeployment before draining mailbox.
	if !actor.Pinned && actor.DeploymentID != agent.ActiveDeployID {
		h.tryAutoUpgrade(ctx, actor, agent)
		if reloaded, err := h.store.GetActor(ctx, actor.ID); err == nil {
			actor = reloaded
		}
	}

	dep, err := h.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return
	}
	code, err := h.actors.loadDeploymentCode(ctx, dep)
	if err != nil {
		return
	}

	// 2. Transition to working. A turn that goes on after a restart keeps where it started; a new
	// one starts at the conversation's next place ([HAR-029]).
	goesOn := recovering && actor.Status == protocol.ActorWorking
	turn, err := h.store.GetActorTurn(ctx, actor.ID)
	if !goesOn || errors.Is(err, ErrNotFound) {
		next, nErr := h.nextSeqOf(ctx, actor.ID)
		if nErr != nil {
			return
		}
		turn = ActorTurnRecord{ActorID: actor.ID, StartSeq: next}
	} else if err != nil {
		return
	}
	if actor.Status != protocol.ActorWorking {
		saved, err := h.actors.TransitionStatus(ctx, actor.ID, actor.Epoch, protocol.ActorWorking, nil)
		if err != nil {
			return
		}
		actor = &saved
	}

	endTurn := func(end, reason string) {
		nowMs := h.now().UnixMilli()
		lt := &protocol.TurnEnd{End: end, Reason: reason, At: nowMs}
		if latest, err := h.store.GetActor(context.Background(), actor.ID); err == nil {
			_, _ = h.actors.TransitionStatus(context.Background(), actor.ID, latest.Epoch, protocol.ActorIdle, lt)
		}
	}

	// 3. A restart cut off the turn. Owed tool calls are settled BEFORE the model is called again;
	// with none owed, it was the model's call that was cut off, and a call cut off too often is not
	// made again ([HAR-030]).
	if goesOn && len(recoveringCalls) == 0 {
		if turn.CutOffs >= maxCutOffs {
			endTurn("failed", fmt.Sprintf("The call of the model was cut off by a restart %d times", turn.CutOffs+1))
			return
		}
		turn.CutOffs++
	}
	if err := h.store.PutActorTurn(ctx, turn); err != nil {
		endTurn("failed", err.Error())
		return
	}
	if len(recoveringCalls) > 0 {
		h.recoverPendingCalls(ctx, actor, agent, dep, code, recoveringCalls)
	}

	// 4. Drain any pending inputs (and quiet notices) into conversation messages.
	if err := h.drainMailboxToMessages(ctx, actor, agent, dep, code); err != nil {
		endTurn("failed", err.Error())
		return
	}

	prov, ok := h.registry.Get(actor.Model.Provider)
	if !ok {
		endTurn("failed", fmt.Sprintf("provider %q not registered", actor.Model.Provider))
		return
	}

	// 5. Model -> Tools -> Model loop, for as long as the model calls tools: a turn has no cap on
	// its steps ([HAR-031]).
	justCompacted := false
	for {
		if ctx.Err() != nil {
			if h.isClosing() && !at.interrupted {
				// Graceful shutdown timeout: preserve working state in SQLite for next boot RecoverAll.
				return
			}
			endTurn("interrupted", "turn interrupted")
			return
		}

		st, err := h.prepareStep(ctx, actor, dep, prov)
		if err != nil {
			endTurn("failed", err.Error())
			return
		}

		// Proactive context-window compaction ([HAR-021]); a failed one fails the turn.
		if err := h.compactWhenDue(ctx, actor, dep, prov, st); err != nil {
			if ctx.Err() != nil {
				if h.isClosing() && !at.interrupted {
					return
				}
				endTurn("interrupted", "turn interrupted")
				return
			}
			endTurn("failed", err.Error())
			return
		}
		threshold, _, _ := compactionNumbers(dep, prov, actor.Model.ID)

		var genRes GenerateResult
		staleRetried := false
		for {
			callStart := h.now()
			genRes, err = h.generateWithRetry(ctx, prov, GenerateRequest{
				Credential:   st.rc.Secret,
				BaseURL:      st.rc.BaseURL,
				Model:        actor.Model.ID,
				SessionID:    actor.ID,
				SystemPrompt: st.systemPrompt,
				Messages:     messagesOf(st.view.entries),
				Tools:        st.sendTools,
				AllowedTools: st.allowed,
				Reasoning:    st.level(actor),
				WebSearch:    st.webSearch,
				CompactAt:    compactAtFor(prov, threshold),
				Logs:         ActorSessionLog(h.store, actor.ID),
			})
			h.recordModelUsage(context.Background(), actor, st.rc, "turn", genRes, err, h.now().Sub(callStart).Milliseconds())
			if err == nil {
				break
			}
			h.markSignedOut(context.Background(), prov, st.rc, err)
			var pErr *ProviderError
			if !errors.As(err, &pErr) || ctx.Err() != nil {
				break
			}
			// Reasoning the provider would not take: the same call once more, without it ([HAR-023]).
			if pErr.Kind == protocol.FailureStaleReasoning && !staleRetried && st.reasoning.ReasoningFrom < st.view.nextSeq {
				staleRetried = true
				st.reasoning.ReasoningFrom = st.view.nextSeq
				if rErr := h.reproject(ctx, actor, prov, st); rErr != nil {
					err = rErr
					break
				}
				continue
			}
			// Too large for the model: the conversation is compacted, and the call made again ([HAR-021]).
			if pErr.Kind == protocol.FailureContextLength {
				if justCompacted {
					err = fmt.Errorf("%w It had just been compacted.", err)
					break
				}
				rec, cErr := h.compactNow(ctx, actor, dep, prov, st)
				if cErr != nil {
					err = fmt.Errorf("%w Compacting it failed: %v", err, cErr)
					break
				}
				if rec == nil {
					err = fmt.Errorf("%w There was nothing in it to compact.", err)
					break
				}
				justCompacted = true
				if rErr := h.afterCompaction(ctx, actor, prov, st); rErr != nil {
					err = rErr
					break
				}
				continue
			}
			break
		}
		if err != nil {
			if h.isClosing() && !at.interrupted {
				return
			}
			if ctx.Err() != nil || at.interrupted {
				endTurn("interrupted", "turn interrupted")
				return
			}
			endTurn("failed", err.Error())
			return
		}
		justCompacted = false

		// Persist the provider-native AssistantMessage verbatim, with the prompt fingerprint it
		// was answered under and the size of the call ([HAR-023], [HAR-021]), and then what the
		// call was sent, for deciding which reasoning the next call may be sent back.
		genRes.Message.PromptFingerprint = st.reasoning.Fingerprint
		genRes.Message.Tokens = genRes.Usage.TotalInput + genRes.Usage.Output
		if genRes.Usage.TotalInput == 0 {
			genRes.Message.Tokens = genRes.Usage.Input + genRes.Usage.Output
		}
		msgBytes, _ := json.Marshal(genRes.Message)
		if _, err := h.actors.AppendMessage(ctx, actor.ID, "assistant", msgBytes); err != nil {
			endTurn("failed", err.Error())
			return
		}
		if err := h.store.PutActorReasoning(ctx, st.reasoning); err != nil {
			endTurn("failed", err.Error())
			return
		}

		// The call was answered: what cut it off before no longer counts.
		if turn.CutOffs != 0 {
			turn.CutOffs = 0
			_ = h.store.PutActorTurn(context.Background(), turn)
		}

		// The model declined: its answer is kept, and the turn, from the mail it began with, is
		// left out of what the model is sent from now on ([HAR-029]).
		if genRes.StopReason == StopRefusal {
			if err := h.store.LeaveOutMessages(context.Background(), actor.ID, turn.StartSeq); err != nil {
				endTurn("failed", err.Error())
				return
			}
			endTurn("refused", "The model declined")
			return
		}

		view := prov.Read(genRes.Message)
		if len(view.ToolCalls) == 0 {
			// The provider paused in the middle of its own work (a search it runs itself):
			// sent its answer back, it goes on.
			if genRes.StopReason == StopPauseTurn {
				_ = h.drainMailboxToMessages(ctx, actor, agent, dep, code)
				continue
			}
			endTurn("ok", "")
			return
		}

		// Persist ALL owed tool calls BEFORE executing any of them (crash-recovery invariant [HAR-004]).
		owed := make([]PendingToolCallRecord, len(view.ToolCalls))
		for i, tc := range view.ToolCalls {
			owed[i] = PendingToolCallRecord{
				ActorID:   actor.ID,
				CallID:    tc.ID,
				ToolName:  tc.Name,
				ArgsJSON:  tc.Arguments,
				RetrySafe: isToolRetrySafe(dep.Definition, tc.Name),
				Ordinal:   i,
			}
		}
		if err := h.store.SavePendingToolCalls(ctx, actor.ID, owed); err != nil {
			endTurn("failed", err.Error())
			return
		}

		// Each result is kept as its call finishes, so that a restart before the others finish
		// does not run it again, or lose it ([HAR-004]).
		results := h.executeToolCalls(ctx, actor, agent, dep, code, view.ToolCalls, func(i int, res toolExecResult) {
			if ctx.Err() != nil && h.isClosing() && !at.interrupted {
				return
			}
			tc := view.ToolCalls[i]
			_ = h.store.SetPendingToolCallResult(context.Background(), actor.ID, tc.ID, toolResultPayload(tc.ID, tc.Name, res))
		})
		if h.isClosing() && !at.interrupted && ctx.Err() != nil {
			// Shutdown timed out while tools were executing: leave owed calls in SQLite for RecoverAll.
			return
		}
		for i, tc := range view.ToolCalls {
			_, _ = h.actors.AppendMessage(context.Background(), actor.ID, "tool", toolResultPayload(tc.ID, tc.Name, results[i]))
			_ = h.store.DeletePendingToolCall(context.Background(), actor.ID, tc.ID)
		}

		if ctx.Err() != nil || at.interrupted {
			if h.isClosing() && !at.interrupted {
				return
			}
			endTurn("interrupted", "turn interrupted")
			return
		}

		// Drain any new inputs that arrived while tools ran.
		_ = h.drainMailboxToMessages(ctx, actor, agent, dep, code)
	}
}

// toolResultPayload is a tool call's result, as the conversation keeps it.
func toolResultPayload(callID, name string, res toolExecResult) []byte {
	payload := map[string]any{
		"toolCallId": callID,
		"toolName":   name,
		"text":       res.text,
		"isError":    res.isError,
	}
	if len(res.parts) > 0 {
		payload["parts"] = res.parts
	}
	b, _ := json.Marshal(payload)
	return b
}

func (h *Harness) recoverPendingCalls(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, code string, pending []PendingToolCallRecord) {
	for _, pc := range pending {
		// A call that had finished: its result is what it was.
		if len(pc.ResultJSON) > 0 {
			_, _ = h.actors.AppendMessage(context.Background(), actor.ID, "tool", pc.ResultJSON)
			_ = h.store.DeletePendingToolCall(context.Background(), actor.ID, pc.CallID)
			continue
		}
		var res toolExecResult
		if pc.ToolName == "code" && hasCodeMode(dep.Definition) {
			res = h.recoverCodeCall(ctx, actor, agent, dep, code, pc)
		} else if pc.RetrySafe || remadeAfterRestart(pc.ToolName) {
			res = h.executeSingleTool(ctx, actor, agent, dep, code, protocol.ToolCall{
				ID:        pc.CallID,
				Name:      pc.ToolName,
				Arguments: pc.ArgsJSON,
			})
		} else {
			res = toolExecResult{
				text:    fmt.Sprintf("Tool call %q (%s) was cut off by an engine restart and was not re-executed because retrySafe is false; it may or may not have completed.", pc.ToolName, pc.CallID),
				isError: true,
			}
		}
		_, _ = h.actors.AppendMessage(context.Background(), actor.ID, "tool", toolResultPayload(pc.CallID, pc.ToolName, res))
		_ = h.store.DeletePendingToolCall(context.Background(), actor.ID, pc.CallID)
	}
}

// remadeAfterRestart is whether a tool of the engine's own is made again when a restart cut its
// call off: each finds what the call did before ([HAR-004]).
func remadeAfterRestart(name string) bool {
	switch name {
	case "spawn_agent", "message_agent", "stop":
		return true
	}
	return false
}

type toolExecResult struct {
	text    string
	isError bool
	parts   []protocol.ContentPart
}

// executeToolCalls runs a step's calls, and tells done of each as it finishes.
func (h *Harness) executeToolCalls(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, code string, calls []protocol.ToolCall, done func(int, toolExecResult)) []toolExecResult {
	results := make([]toolExecResult, len(calls))

	// Phase 1: run spawn_agent calls first (first: true) so parallel message_agent can target newly spawned children.
	for i, tc := range calls {
		if tc.Name == "spawn_agent" {
			results[i] = h.executeSingleTool(ctx, actor, agent, dep, code, tc)
			done(i, results[i])
		}
	}

	// Phase 2: run all remaining tool calls concurrently.
	var wg sync.WaitGroup
	for i, tc := range calls {
		if tc.Name == "spawn_agent" {
			continue
		}
		wg.Add(1)
		go func(idx int, call protocol.ToolCall) {
			defer wg.Done()
			results[idx] = h.executeSingleTool(ctx, actor, agent, dep, code, call)
			done(idx, results[idx])
		}(i, tc)
	}
	wg.Wait()
	return results
}

func (h *Harness) executeSingleTool(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, code string, call protocol.ToolCall) toolExecResult {
	if ctx.Err() != nil {
		return toolExecResult{text: "Tool call interrupted.", isError: true}
	}
	began := h.now()
	res := h.runTool(ctx, actor, agent, dep, code, call)
	// A call given up as the turn was ended is not told of ([SRV-038]).
	if ctx.Err() == nil {
		tell(h.actors.observing.get().ToolFinished, ToolFinished{
			Actor:    actor.ID,
			Agent:    actor.AgentID,
			Name:     call.Name,
			Kind:     toolKind(call.Name),
			IsError:  res.isError,
			Duration: h.now().Sub(began),
		})
	}
	return res
}

func (h *Harness) runTool(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, code string, call protocol.ToolCall) toolExecResult {
	switch call.Name {
	case "spawn_agent":
		return h.toolSpawnAgent(ctx, actor, agent, dep, code, call.ID, call.Arguments)
	case "message_agent":
		return h.toolMessageAgent(ctx, actor, call.ID, call.Arguments)
	case "schedule":
		return h.toolSchedule(ctx, actor, dep, call.Arguments)
	case "stop":
		return h.toolStop(ctx, actor, call.Arguments)
	case "code":
		return h.toolCode(ctx, actor, agent, dep, code, call.ID, call.Arguments)
	case "bash":
		return h.toolBash(ctx, actor, dep, call.Arguments)
	case "web_search":
		return h.toolWebSearch(ctx, call.Arguments)
	default:
		return h.executeAgentBundleTool(ctx, actor, agent, dep, code, call.Name, call.Arguments)
	}
}

// callBundleTool runs the agent's tool name in its bundle and returns the bundle's outcome as is.
func (h *Harness) callBundleTool(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, code, name string, args json.RawMessage) (protocol.CallOutcome, error) {
	return h.executor.Call(ctx, BundleCallParams{
		Key:            dep.Hash,
		Code:           code,
		AllowedSecrets: dep.Definition.Secrets,
		Op:             protocol.BundleOp{Op: protocol.BundleOpToolExecute, Name: name, Args: args},
		Context:        buildBundleContext(agent, actor),
		Host:           h.bundleHostFor(actor),
	})
}

func (h *Harness) executeAgentBundleTool(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, code, name string, args json.RawMessage) toolExecResult {
	outcome, err := h.callBundleTool(ctx, actor, agent, dep, code, name, args)
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	if !outcome.OK {
		if outcome.Error != nil {
			return toolExecResult{text: outcome.Error.Name + ": " + outcome.Error.Message, isError: true}
		}
		if len(outcome.Issues) > 0 {
			return toolExecResult{text: "invalid arguments: " + outcome.Issues[0].Message, isError: true}
		}
		return toolExecResult{text: "tool failed", isError: true}
	}
	text, parts := h.parseContentParts(ctx, actor.ID, outcome.Value)
	return toolExecResult{text: text, parts: parts}
}

// spawnNameRe is what a subagent may be called by its parent.
var spawnNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// toolSpawnAgent creates a subagent of one of the agent's declared kinds ([HAR-007]). Made again
// after a restart cut it off, the call finds the child it made.
func (h *Harness) toolSpawnAgent(ctx context.Context, parent *ActorRecord, parentAgent *AgentRecord, dep *DeploymentRecord, code, callID string, rawArgs json.RawMessage) toolExecResult {
	failed := func(format string, a ...any) toolExecResult {
		return toolExecResult{text: fmt.Sprintf(format, a...), isError: true}
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawArgs, &raw); err != nil || raw == nil {
		return failed("The arguments of spawn_agent are an object")
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if k != "agent" && k != "name" && k != "params" {
			return failed("%s is not known", k)
		}
	}
	var asked, name string
	_ = json.Unmarshal(raw["agent"], &asked)
	var subDef *protocol.AgentSubagentDef
	aliases := make([]string, 0, len(dep.Definition.Subagents))
	for i := range dep.Definition.Subagents {
		aliases = append(aliases, dep.Definition.Subagents[i].Alias)
		if dep.Definition.Subagents[i].Alias == asked {
			subDef = &dep.Definition.Subagents[i]
		}
	}
	if subDef == nil {
		verb := "are"
		if len(aliases) == 1 {
			verb = "is"
		}
		return failed("There is no agent %s for you to create one of. There %s: %s", asked, verb, strings.Join(aliases, ", "))
	}
	kind := subDef.Alias
	if err := json.Unmarshal(raw["name"], &name); err != nil || !spawnNameRe.MatchString(name) {
		return failed("name is 1 to 64 letters, digits, _ or -, starting with a letter or a digit")
	}
	if name == "parent" {
		return failed("parent is what a subagent calls you: it cannot be one's name")
	}
	params, hasParams := raw["params"]
	if hasParams && (len(bytes.TrimSpace(params)) == 0 || bytes.TrimSpace(params)[0] != '{') {
		return failed("params is an object")
	}
	created := func(id string) toolExecResult {
		return toolExecResult{text: fmt.Sprintf("Created %s, one of %s (%s). It is idle until it is sent a message.", name, kind, id)}
	}
	existing := func() (toolExecResult, bool) {
		child, err := h.childNamed(ctx, parent.ID, name)
		if err != nil || child == nil {
			return toolExecResult{}, false
		}
		// The same call, made again after it was cut off.
		if child.ParentCall != nil && *child.ParentCall == callID {
			return created(child.ID), true
		}
		return failed("You have a subagent %s already. Send it a message with message_agent.", name), true
	}
	if res, ok := existing(); ok {
		return res
	}

	// What it is created with is the spawning agent's to say.
	var spawned struct {
		Model         *protocol.ActorModel                 `json:"model"`
		Configuration map[string]any                       `json:"configuration"`
		Secrets       map[string]string                    `json:"secrets"`
		MCPs          map[string]protocol.UpsertMCPRequest `json:"mcps"`
		InheritMCPs   json.RawMessage                      `json:"inheritMcps"`
		Machine       json.RawMessage                      `json:"machine"`
	}
	if subDef.Creates || hasParams {
		if !hasParams {
			params = json.RawMessage("{}")
		}
		outcome, err := h.executor.Call(ctx, BundleCallParams{
			Key:            dep.Hash,
			Code:           code,
			AllowedSecrets: dep.Definition.Secrets,
			Op:             protocol.BundleOp{Op: protocol.BundleOpSubagentCreate, Alias: subDef.Alias, Params: params},
			Context:        buildBundleContext(parentAgent, parent),
			Host:           h.bundleHostFor(parent),
		})
		if err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
		if !outcome.OK {
			if len(outcome.Issues) > 0 {
				lines := make([]string, len(outcome.Issues))
				for i, is := range outcome.Issues {
					lines[i] = is.Message
				}
				return failed("The params of %s are not valid:\n%s", kind, strings.Join(lines, "\n"))
			}
			why := "it failed"
			if outcome.Error != nil {
				why = outcome.Error.Message
			}
			return failed("%s could not be created: %s", kind, why)
		}
		if err := json.Unmarshal(outcome.Value, &spawned); err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
	}

	notDeployed := failed("The agent %s is not deployed, so none can be created", subDef.Agent)
	childAgent, err := h.store.GetAgent(ctx, subDef.Agent)
	if err != nil || childAgent.ActiveDeployID == "" {
		return notDeployed
	}
	childDep, err := h.store.GetDeployment(ctx, childAgent.ID, childAgent.ActiveDeployID)
	if err != nil {
		return notDeployed
	}
	def := childDep.Definition
	if len(def.Providers) == 0 {
		return failed("%s could not be created: its agent declares no provider", kind)
	}

	// Its model is the spawning agent's to say, as it is for an actor created through the API.
	if spawned.Model == nil || strings.TrimSpace(spawned.Model.Provider) == "" || strings.TrimSpace(spawned.Model.ID) == "" {
		return failed("%s could not be created: subagent.create has to give it a model, with provider and id", kind)
	}
	model := *spawned.Model
	if model.Reasoning == "" {
		model.Reasoning = protocol.ReasoningMedium
	}
	if err := h.actors.validateActorModel(def, model); err != nil {
		return failed("%s could not be created: %v", kind, err)
	}
	if err := h.actors.checkWebSearch(ctx, def, model.Provider); err != nil {
		return failed("%s could not be created: %v", kind, err)
	}

	// Left out, it works where its parent does, with its parent's environment, unless its agent
	// says its actors have no machine. Null is none.
	nowMs := h.now().UnixMilli()
	var (
		machineID, machineCwd *string
		childEnv              []SealedSecretRecord
	)
	switch m := bytes.TrimSpace(spawned.Machine); {
	case len(m) == 0:
		if def.Machine && parent.MachineID != nil {
			// Whoever creates it: the machine says for which agents it is.
			if _, err := h.actors.resolveMachine(ctx, *parent.MachineID, childAgent.ID); err != nil {
				return failed("%s could not be created: %v", kind, err)
			}
			machineID, machineCwd = cloneStrPtr(parent.MachineID), cloneStrPtr(parent.MachineCwd)
			if childEnv, err = h.store.ListActorEnv(ctx, parent.ID); err != nil {
				return failed("%s could not be created: %v", kind, err)
			}
		}
	case string(m) == "null":
	default:
		var given protocol.CreateActorMachine
		if err := json.Unmarshal(m, &given); err != nil {
			return failed("%s could not be created: its machine is not valid: %v", kind, err)
		}
		if !def.Machine {
			return failed("%s could not be created: its agent does not declare machine: true", kind)
		}
		mid, cwd := strings.TrimSpace(given.ID), strings.TrimSpace(given.Cwd)
		if mid == "" || (!strings.HasPrefix(cwd, "/") && !strings.HasPrefix(cwd, "~")) {
			return failed("%s could not be created: machine.id and absolute/home machine.cwd are required", kind)
		}
		if mid, err = h.actors.resolveMachine(ctx, mid, childAgent.ID); err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
		machineID, machineCwd = &mid, &cwd
		for k, v := range given.Env {
			if !secretNameRe.MatchString(k) {
				return failed("%s could not be created: invalid env variable name %q", kind, k)
			}
			sealed, err := h.sealer.Seal([]byte(v))
			if err != nil {
				return failed("%s could not be created: %v", kind, err)
			}
			childEnv = append(childEnv, SealedSecretRecord{Name: k, SealedValue: sealed, UpdatedAt: nowMs})
		}
	}
	if def.Machine && machineID == nil {
		return failed("%s could not be created: its agent works on a machine, and you have none to give it", kind)
	}

	// Copy inherited sealed MCP records directly on the engine side (headers never enter isolate JS!).
	var childMCPs []ActorMCPRecord
	if def.MCP && len(spawned.InheritMCPs) > 0 {
		parentMCPs, _ := h.store.ListActorMCPs(ctx, parent.ID)
		var inheritAll bool
		var inheritNames []string
		if err := json.Unmarshal(spawned.InheritMCPs, &inheritAll); err == nil && inheritAll {
			childMCPs = append(childMCPs, parentMCPs...)
		} else if err := json.Unmarshal(spawned.InheritMCPs, &inheritNames); err == nil {
			for _, pm := range parentMCPs {
				if slices.Contains(inheritNames, pm.Name) {
					childMCPs = append(childMCPs, pm)
				}
			}
		}
	}
	for mcpName, cfg := range spawned.MCPs {
		rec, err := h.actors.buildMCPRecord(mcpName, cfg, nowMs)
		if err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
		childMCPs = append(childMCPs, rec)
	}

	var childSecrets []SealedSecretRecord
	for k, v := range spawned.Secrets {
		if !slices.Contains(def.Secrets, k) {
			return failed("%s could not be created: secret %q not declared on child agent", kind, k)
		}
		sealed, err := h.sealer.Seal([]byte(v))
		if err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
		childSecrets = append(childSecrets, SealedSecretRecord{Name: k, SealedValue: sealed, UpdatedAt: nowMs})
	}

	childCode, err := h.actors.loadDeploymentCode(ctx, childDep)
	if err != nil {
		return failed("%s could not be created: %v", kind, err)
	}
	config, err := h.actors.validateConfiguration(ctx, childDep, childCode, spawned.Configuration)
	if err != nil {
		return failed("%s could not be created: its configuration is not valid: %v", kind, err)
	}

	idHex, _ := randomHex(13)
	childName := name
	parentID := parent.ID
	call := callID
	childRec := ActorRecord{
		ID:                "act_" + idHex,
		AgentID:           childAgent.ID,
		DeploymentID:      childDep.ID,
		DeploymentVersion: childDep.Version,
		Model:             model,
		Accounts:          cloneStringMap(parent.Accounts), // Always inherit parent accounts
		Configuration:     config,
		MachineID:         machineID,
		MachineCwd:        machineCwd,
		ParentID:          &parentID,
		ParentName:        &childName,
		ParentCall:        &call,
		Status:            protocol.ActorIdle,
		Epoch:             1,
		CreatedAt:         nowMs,
	}
	instr, err := h.actors.evalInstructions(ctx, childAgent, childDep, childCode, childRec)
	if err != nil {
		return failed("%s could not be created: %v", kind, err)
	}
	childRec.CachedInstructions = instr

	if _, err := h.store.CreateActor(ctx, childRec, childSecrets, childMCPs, childEnv); err != nil {
		// Two calls with the same name: one of them was first.
		if res, ok := existing(); ok {
			return res
		}
		return failed("%s could not be created: %v", kind, err)
	}
	return created(childRec.ID)
}

// childNamed is the parent's subagent it calls name, or nil.
func (h *Harness) childNamed(ctx context.Context, parentID, name string) (*ActorRecord, error) {
	cursor := ""
	for {
		children, next, err := h.store.ListActors(ctx, ActorListFilter{ParentID: parentID}, 200, cursor)
		if err != nil {
			return nil, err
		}
		for i := range children {
			if c := children[i]; c.ParentName != nil && *c.ParentName == name {
				return &c, nil
			}
		}
		if next == nil || *next == "" {
			return nil, nil
		}
		cursor = *next
	}
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// toolMessageAgent sends a message to the actor's parent or one of its subagents. The message is
// named by the call, so that the call made again after a restart does not say it twice.
func (h *Harness) toolMessageAgent(ctx context.Context, sender *ActorRecord, callID string, rawArgs json.RawMessage) toolExecResult {
	key := "agent:" + sender.ID + ":" + callID
	var args struct {
		To      string `json:"to"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.To == "" || args.Message == "" {
		return toolExecResult{text: "message_agent requires to and message", isError: true}
	}

	// Child -> Parent reporting
	if args.To == "parent" {
		if sender.ParentID == nil {
			return toolExecResult{text: "this actor has no parent", isError: true}
		}
		childLabel := sender.ID
		if sender.ParentName != nil && *sender.ParentName != "" {
			childLabel = *sender.ParentName
		} else if sender.Name != nil && *sender.Name != "" {
			childLabel = *sender.Name
		}
		if err := h.enqueueMail(ctx, *sender.ParentID, "notice", key, childLabel, args.Message); err != nil {
			return toolExecResult{text: err.Error(), isError: true}
		}
		h.Wake(*sender.ParentID)
		return toolExecResult{text: "Delivered report to parent."}
	}

	// Parent -> direct child messaging (strict tree: no sibling messaging!)
	children, _, err := h.store.ListActors(ctx, ActorListFilter{ParentID: sender.ID}, 200, "")
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	var target *ActorRecord
	for i := range children {
		c := children[i]
		if (c.Name != nil && *c.Name == args.To) || (c.ParentName != nil && *c.ParentName == args.To) || c.ID == args.To {
			target = &c
			break
		}
	}
	if target == nil {
		return toolExecResult{text: fmt.Sprintf("no direct subagent named %q (strict parent<->child tree only)", args.To), isError: true}
	}
	if err := h.enqueueMail(ctx, target.ID, "agent", key, "parent", args.Message); err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	h.Wake(target.ID)
	return toolExecResult{text: fmt.Sprintf("Sent message to subagent %q.", args.To)}
}

type scheduleSpec struct {
	Note string `json:"note,omitempty"`
	Code string `json:"code,omitempty"`
	Bash string `json:"bash,omitempty"`
	In   *int   `json:"in,omitempty"`
	At   string `json:"at,omitempty"`
	Cron *struct {
		Expression string `json:"expression"`
		TZ         string `json:"tz,omitempty"`
		MaxRuns    int    `json:"maxRuns,omitempty"`
	} `json:"cron,omitempty"`
	Label string `json:"label,omitempty"`
}

func (h *Harness) toolSchedule(ctx context.Context, actor *ActorRecord, dep *DeploymentRecord, rawArgs json.RawMessage) toolExecResult {
	var spec scheduleSpec
	if err := json.Unmarshal(rawArgs, &spec); err != nil {
		return toolExecResult{text: "invalid schedule arguments: " + err.Error(), isError: true}
	}
	actions := 0
	if spec.Note != "" {
		actions++
	}
	if spec.Code != "" {
		actions++
	}
	if spec.Bash != "" {
		actions++
	}
	if actions != 1 {
		return toolExecResult{text: "schedule requires exactly one of note, code, or bash", isError: true}
	}
	if spec.Code != "" && !hasCodeMode(dep.Definition) {
		return toolExecResult{text: "scheduled code requires machine: false with code mode enabled", isError: true}
	}
	if spec.Bash != "" && !dep.Definition.Machine {
		return toolExecResult{text: "scheduled bash requires machine: true", isError: true}
	}

	now := h.now()
	var nextRun time.Time
	maxRuns := 1
	triggers := 0
	if spec.In != nil {
		triggers++
		if *spec.In < 0 {
			return toolExecResult{text: "schedule.in must be non-negative", isError: true}
		}
		nextRun = now.Add(time.Duration(*spec.In) * time.Second)
	}
	if spec.At != "" {
		triggers++
		parsed, err := time.Parse(time.RFC3339, spec.At)
		if err != nil {
			return toolExecResult{text: "invalid schedule.at ISO timestamp: " + err.Error(), isError: true}
		}
		nextRun = parsed.UTC()
	}
	if spec.Cron != nil {
		triggers++
		var err error
		nextRun, err = NextCronRun(spec.Cron.Expression, spec.Cron.TZ, now)
		if err != nil {
			return toolExecResult{text: "invalid cron: " + err.Error(), isError: true}
		}
		maxRuns = spec.Cron.MaxRuns // 0 means unlimited until stop()
	}
	if triggers != 1 {
		return toolExecResult{text: "schedule requires exactly one trigger: in, at, or cron", isError: true}
	}

	taskID, err := h.store.NextTaskID(ctx, actor.ID, "t")
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	label := strings.TrimSpace(spec.Label)
	if label == "" {
		src := spec.Note
		if src == "" {
			src = spec.Code
		}
		if src == "" {
			src = spec.Bash
		}
		if firstLine, _, _ := strings.Cut(strings.TrimSpace(src), "\n"); firstLine != "" {
			label = firstLine
		}
	}

	nextMs := nextRun.UnixMilli()
	nowMs := now.UnixMilli()
	specBytes, _ := json.Marshal(spec)
	if err := h.store.CreateTask(ctx, TaskRecord{
		ID:        taskID,
		ActorID:   actor.ID,
		Kind:      protocol.TaskSchedule,
		Label:     label,
		Status:    protocol.TaskRunning,
		SpecJSON:  specBytes,
		MaxRuns:   maxRuns,
		NextRunAt: &nextMs,
		CreatedAt: nowMs,
		UpdatedAt: nowMs,
	}); err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	return toolExecResult{text: fmt.Sprintf("Scheduled task %s (next run at %s).", taskID, nextRun.UTC().Format(time.RFC3339))}
}

func (h *Harness) toolStop(ctx context.Context, actor *ActorRecord, rawArgs json.RawMessage) toolExecResult {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.ID == "" {
		return toolExecResult{text: "stop requires id", isError: true}
	}
	if rec, err := h.store.GetTask(ctx, actor.ID, args.ID); err == nil {
		h.stopDetachedTask(actor.ID, rec.ID)
		if rec.Kind == protocol.TaskBash && h.machines != nil && actor.MachineID != nil && *actor.MachineID != "" {
			h.machines.StopCommandInternal(ctx, *actor.MachineID, actor.ID, rec.ID)
		}
		rec.Status = protocol.TaskStopped
		rec.NextRunAt = nil
		rec.UpdatedAt = h.now().UnixMilli()
		_ = h.store.UpdateTask(ctx, *rec)
		return toolExecResult{text: fmt.Sprintf("Stopped task %s.", rec.ID)}
	}
	// Otherwise try stopping a direct subagent by name or ID.
	children, _, _ := h.store.ListActors(ctx, ActorListFilter{ParentID: actor.ID}, 200, "")
	for _, c := range children {
		if (c.Name != nil && *c.Name == args.ID) || c.ID == args.ID {
			ownerP := protocol.Principal{Kind: protocol.PrincipalOwner}
			_, _ = h.Abort(ctx, ownerP, c.ID)
			return toolExecResult{text: fmt.Sprintf("Stopped subagent %q.", args.ID)}
		}
	}
	return toolExecResult{text: fmt.Sprintf("no running task or subagent %q found", args.ID), isError: true}
}

func (h *Harness) toolCode(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, code, callID string, rawArgs json.RawMessage) toolExecResult {
	if h.code == nil {
		return toolExecResult{text: "code runner unavailable", isError: true}
	}
	var args struct {
		Code    string `json:"code"`
		Wait    *int   `json:"wait,omitempty"`
		Timeout int    `json:"timeout,omitempty"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Code) == "" {
		return toolExecResult{text: "code tool requires non-empty code string", isError: true}
	}

	taskID, err := h.store.NextTaskID(ctx, actor.ID, "s")
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	nowMs := h.now().UnixMilli()
	taskRec := TaskRecord{
		ID:        taskID,
		ActorID:   actor.ID,
		Kind:      protocol.TaskCode,
		Label:     firstLineLabel(args.Code, "code"),
		Status:    protocol.TaskRunning,
		SpecJSON:  rawArgs,
		CreatedAt: nowMs,
		UpdatedAt: nowMs,
	}
	_ = h.store.CreateTask(ctx, taskRec)

	waitDur := h.opts.DefaultTaskWait
	if args.Wait != nil {
		waitDur = time.Duration(*args.Wait) * time.Second
	}
	return h.runCodeTask(ctx, taskRec, codeScriptJob{
		actor: actor, agent: agent, dep: dep, bundle: code,
		key: taskID, callID: callID, script: args.Code, timeout: codeTimeoutOf(args.Timeout),
	}, waitDur)
}

func codeTimeoutOf(seconds int) time.Duration {
	if seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return codeDefaultTimeout
}

// runCodeTask runs (or runs again, after a restart) the script of a `code` task as a waitable
// task ([HAR-020]). Once the task has its end, the script's journal is let go.
func (h *Harness) runCodeTask(turnCtx context.Context, taskRec TaskRecord, job codeScriptJob, waitDur time.Duration) toolExecResult {
	return h.runWaitableTask(turnCtx, job.actor.ID, taskRec, waitDur, func(bgCtx context.Context) bgTaskOutcome {
		e := h.runCodeScript(bgCtx, job)
		if e.lost {
			return bgTaskOutcome{status: protocol.TaskRunning}
		}
		out := h.codeTaskOutcome(job.actor.ID, taskRec.ID, e)
		out.onPersisted = func() { _ = h.store.EndCodeScript(context.Background(), job.actor.ID, job.key) }
		return out
	})
}

// resumeCodeTask runs again a `code` task whose script was running when the engine stopped: it is
// replayed from its journal and goes on from where it was ([HAR-026]).
func (h *Harness) resumeCodeTask(ctx context.Context, t TaskRecord, waitDur time.Duration) (toolExecResult, error) {
	actor, agent, err := h.actors.loadActorAndAgent(ctx, t.ActorID)
	if err != nil {
		return toolExecResult{}, err
	}
	dep, err := h.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return toolExecResult{}, err
	}
	bundle, err := h.actors.loadDeploymentCode(ctx, dep)
	if err != nil {
		return toolExecResult{}, err
	}
	var spec struct {
		Code    string `json:"code"`
		Timeout int    `json:"timeout,omitempty"`
	}
	_ = json.Unmarshal(t.SpecJSON, &spec)
	rec, err := h.store.GetCodeScript(ctx, t.ActorID, t.ID)
	if err != nil {
		return toolExecResult{}, err
	}
	return h.runCodeTask(ctx, t, codeScriptJob{
		actor: actor, agent: agent, dep: dep, bundle: bundle,
		key: t.ID, callID: rec.CallID, script: spec.Code, timeout: codeTimeoutOf(spec.Timeout),
	}, waitDur), nil
}

// recoverCodeCall answers a `code` call that was owed when the engine stopped: its script is
// continued where it was, or, when it had ended, its end is given; a script that never started is
// started now.
func (h *Harness) recoverCodeCall(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, code string, pc PendingToolCallRecord) toolExecResult {
	rec, err := h.store.FindCodeScriptByCall(ctx, actor.ID, pc.CallID)
	if err != nil {
		// Nothing of it ran: the script is stored before it first runs.
		return h.toolCode(ctx, actor, agent, dep, code, pc.CallID, pc.ArgsJSON)
	}
	task, err := h.store.GetTask(ctx, actor.ID, rec.Key)
	if err != nil {
		return toolExecResult{text: fmt.Sprintf("The script of call %s is gone: %v", pc.CallID, err), isError: true}
	}
	if task.Status == protocol.TaskRunning {
		res, err := h.resumeCodeTask(ctx, *task, h.opts.DefaultTaskWait)
		if err == nil {
			return res
		}
		return toolExecResult{text: fmt.Sprintf("The script %s could not be continued after the engine restarted: %v", task.ID, err), isError: true}
	}
	text := task.Logs
	if len(task.ResultJSON) > 0 {
		text = strings.TrimSpace(string(task.ResultJSON) + "\n" + task.Logs)
	}
	if text == "" {
		text = "(nothing returned)"
	}
	return toolExecResult{text: fmt.Sprintf("[%s %s]\n%s", task.ID, task.Status, text), isError: task.Status == protocol.TaskFailed}
}

func (h *Harness) toolBash(ctx context.Context, actor *ActorRecord, dep *DeploymentRecord, rawArgs json.RawMessage) toolExecResult {
	if !dep.Definition.Machine || actor.MachineID == nil || *actor.MachineID == "" {
		return toolExecResult{text: "bash tool requires a machine: true actor with an attached machine", isError: true}
	}
	if h.machines == nil {
		return toolExecResult{text: "machine runtime unavailable", isError: true}
	}
	var args struct {
		Command string `json:"command"`
		Cwd     string `json:"cwd,omitempty"`
		Wait    *int   `json:"wait,omitempty"`
		Timeout int    `json:"timeout,omitempty"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Command) == "" {
		return toolExecResult{text: "bash tool requires non-empty command", isError: true}
	}

	cwd := derefStr(actor.MachineCwd)
	if strings.TrimSpace(args.Cwd) != "" {
		c := strings.TrimSpace(args.Cwd)
		if strings.HasPrefix(c, "/") || strings.HasPrefix(c, "~") || cwd == "" {
			cwd = c
		} else {
			cwd = path.Join(cwd, c)
		}
	}
	timeoutSec := args.Timeout
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	waitDur := h.opts.DefaultTaskWait
	if args.Wait != nil {
		waitDur = time.Duration(*args.Wait) * time.Second
	}

	taskID, err := h.store.NextTaskID(ctx, actor.ID, "b")
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	nowMs := h.now().UnixMilli()
	taskRec := TaskRecord{
		ID:        taskID,
		ActorID:   actor.ID,
		Kind:      protocol.TaskBash,
		Label:     firstLineLabel(args.Command, "bash"),
		Status:    protocol.TaskRunning,
		SpecJSON:  rawArgs,
		CreatedAt: nowMs,
		UpdatedAt: nowMs,
	}
	_ = h.store.CreateTask(ctx, taskRec)

	env := h.unsealActorEnv(ctx, actor.ID)
	machineID := *actor.MachineID
	hasTools := hasProgrammaticTools(dep.Definition)

	return h.runWaitableTask(ctx, actor.ID, taskRec, waitDur, func(bgCtx context.Context) bgTaskOutcome {
		execRes, execErr := h.machines.ExecOnMachine(bgCtx, machineID, MachineExecRequest{
			CmdID:     taskID,
			Command:   args.Command,
			Cwd:       cwd,
			Env:       env,
			ActorID:   actor.ID,
			HasTools:  hasTools,
			TimeoutMs: int64(timeoutSec) * 1000,
		})
		return h.bashOutcome(actor.ID, taskID, execRes, execErr)
	})
}

// resumeBashTask waits again, in the background, for a bash task whose command had not ended
// when the engine stopped: the command went on on its machine (machines/daemon.md).
func (h *Harness) resumeBashTask(ctx context.Context, t TaskRecord) error {
	actor, err := h.store.GetActor(ctx, t.ActorID)
	if err != nil {
		return err
	}
	if h.machines == nil || actor.MachineID == nil || *actor.MachineID == "" {
		return fmt.Errorf("%w: the actor has no machine", ErrUnavailable)
	}
	machineID := *actor.MachineID
	h.runWaitableTask(ctx, t.ActorID, t, 0, func(bgCtx context.Context) bgTaskOutcome {
		execRes, execErr := h.machines.AwaitOnMachine(bgCtx, machineID, t.ActorID, t.ID)
		return h.bashOutcome(t.ActorID, t.ID, execRes, execErr)
	})
	return nil
}

// bashOutcome is how a bash task ended, from how its command did.
func (h *Harness) bashOutcome(actorID, taskID string, execRes MachineExecResult, execErr error) bgTaskOutcome {
	if execErr != nil {
		status := protocol.TaskFailed
		if errors.Is(execErr, ErrCommandLost) {
			status = protocol.TaskLost
		}
		return bgTaskOutcome{
			status:  status,
			errText: execErr.Error(),
			text:    fmt.Sprintf("Command %s failed: %s", taskID, execErr.Error()),
			isError: true,
		}
	}

	type persistedImage struct {
		Path      string `json:"path"`
		Digest    string `json:"digest"`
		MediaType string `json:"mediaType"`
	}
	var shown []persistedImage
	var parts []protocol.ContentPart
	for _, img := range execRes.Images {
		raw, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil || len(raw) == 0 {
			continue
		}
		digest, err := h.actors.PutActorBlob(context.Background(), actorID, img.MediaType, raw)
		if err != nil {
			continue
		}
		shown = append(shown, persistedImage{
			Path:      img.Path,
			Digest:    digest,
			MediaType: img.MediaType,
		})
		parts = append(parts, protocol.ContentPart{
			Type:      "image",
			Blob:      digest,
			MediaType: img.MediaType,
			Filename:  img.Path,
		})
	}

	result := map[string]any{
		"exit":   execRes.Exit,
		"ranMs":  execRes.RanMs,
		"bytes":  execRes.Bytes,
		"lines":  execRes.Lines,
		"log":    execRes.Log,
		"images": shown,
	}
	if execRes.StoppedBy != "" {
		result["stoppedBy"] = execRes.StoppedBy
	}
	resultPayload, _ := json.Marshal(result)

	var sb strings.Builder
	fmt.Fprintf(&sb, "[%s] exit=%d ranMs=%d", taskID, execRes.Exit, execRes.RanMs)
	if execRes.StoppedBy != "" {
		fmt.Fprintf(&sb, " stoppedBy=%s", execRes.StoppedBy)
	}
	if execRes.Log != "" {
		fmt.Fprintf(&sb, " log=%s", execRes.Log)
	}
	if execRes.Tail != "" {
		sb.WriteString("\n")
		sb.WriteString(execRes.Tail)
	}
	if len(shown) > 0 {
		sb.WriteString("\nImages:")
		for _, img := range shown {
			fmt.Fprintf(&sb, "\n- %s (%s, blob=%s)", img.Path, img.MediaType, img.Digest)
		}
	}
	summary := sb.String()
	if len(parts) > 0 {
		parts = append([]protocol.ContentPart{{Type: "text", Text: summary}}, parts...)
	}
	return bgTaskOutcome{
		status:     protocol.TaskDone,
		resultJSON: resultPayload,
		logs:       execRes.Tail,
		text:       summary,
		parts:      parts,
	}
}

func (h *Harness) unsealActorEnv(ctx context.Context, actorID string) map[string]string {
	recs, err := h.store.ListActorEnv(ctx, actorID)
	if err != nil || len(recs) == 0 {
		return nil
	}
	env := make(map[string]string, len(recs))
	for _, r := range recs {
		raw, err := h.sealer.Open(r.SealedValue)
		if err == nil {
			env[r.Name] = string(raw)
		}
	}
	return env
}

// HandleToolProxy serves `tools` CLI requests forwarded from an acentric-machine daemon over WebSocket ([HAR-017]).
func (h *Harness) HandleToolProxy(ctx context.Context, req protocol.DaemonToolProxyRequest) (json.RawMessage, error) {
	if strings.TrimSpace(req.ActorID) == "" {
		return nil, fmt.Errorf("%w: actorId is required", ErrInvalidRequest)
	}
	actor, agent, err := h.actors.loadActorAndAgent(ctx, req.ActorID)
	if err != nil {
		return nil, err
	}
	dep, err := h.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return nil, err
	}
	bundle, err := h.actors.loadDeploymentCode(ctx, dep)
	if err != nil {
		return nil, err
	}
	host := &actorCodeHost{h: h, actor: actor, agent: agent, dep: dep, bundle: bundle}
	switch req.Op {
	case "servers":
		servers, err := host.ListServers(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(servers)
	case "search":
		tools, err := host.SearchTools(ctx, req.Query, req.Server, req.Limit)
		if err != nil {
			return nil, err
		}
		return json.Marshal(tools)
	case "describe":
		tool, err := host.DescribeTool(ctx, req.Name)
		if err != nil {
			return nil, err
		}
		return json.Marshal(tool)
	case "call":
		args := req.Args
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		return host.CallTool(ctx, req.Name, args)
	default:
		return nil, fmt.Errorf("%w: unsupported tools proxy op %q", ErrInvalidRequest, req.Op)
	}
}

func (h *Harness) toolWebSearch(ctx context.Context, rawArgs json.RawMessage) toolExecResult {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Query) == "" {
		return toolExecResult{text: "web_search requires query", isError: true}
	}
	if h.settings == nil || h.search == nil {
		return toolExecResult{text: "fallback web_search is not configured on this server", isError: true}
	}
	prov, key, ok, err := h.settings.ResolveSearch(ctx)
	if err != nil || !ok {
		return toolExecResult{text: "fallback web_search provider is not configured", isError: true}
	}
	results, err := h.search.Search(ctx, prov, key, args.Query)
	if err != nil {
		return toolExecResult{text: "web_search error: " + err.Error(), isError: true}
	}
	raw, _ := json.Marshal(results)
	return toolExecResult{text: string(raw)}
}

func (h *Harness) fireSchedule(ctx context.Context, task TaskRecord, now time.Time) {
	var spec scheduleSpec
	if err := json.Unmarshal(task.SpecJSON, &spec); err != nil {
		task.Status = protocol.TaskFailed
		task.Error = err.Error()
		task.NextRunAt = nil
		task.UpdatedAt = now.UnixMilli()
		_ = h.store.UpdateTask(ctx, task)
		return
	}

	task.Runs++
	isCron := spec.Cron != nil

	advanceNext := func() bool {
		if isCron && (task.MaxRuns == 0 || task.Runs < task.MaxRuns) {
			next, err := NextCronRun(spec.Cron.Expression, spec.Cron.TZ, now)
			if err == nil {
				ms := next.UnixMilli()
				task.NextRunAt = &ms
				task.Status = protocol.TaskRunning
				return true
			}
		}
		task.NextRunAt = nil
		task.Status = protocol.TaskDone
		return false
	}

	// Case 1: note schedule -> always wakes actor.
	if spec.Note != "" {
		stillActive := advanceNext()
		task.UpdatedAt = now.UnixMilli()
		_ = h.store.UpdateTask(ctx, task)
		msg := fmt.Sprintf("Schedule %s: %s", task.ID, spec.Note)
		if stillActive {
			msg += fmt.Sprintf(" (%s · run %d · still active; call stop({ id: %q }) to cancel)", task.ID, task.Runs, task.ID)
		}
		_ = h.enqueueNotice(ctx, task.ActorID, "", msg)
		h.Wake(task.ActorID)
		return
	}

	// Case 2: code schedule -> run code, apply wake/quiet/3-error ceiling rules ([HAR-010]).
	if spec.Code != "" {
		actor, agent, err := h.actors.loadActorAndAgent(ctx, task.ActorID)
		if err != nil || actor.Status == protocol.ActorArchived {
			task.Status = protocol.TaskStopped
			task.NextRunAt = nil
			task.UpdatedAt = now.UnixMilli()
			_ = h.store.UpdateTask(ctx, task)
			return
		}
		dep, err := h.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
		if err != nil {
			return
		}
		bundle, _ := h.actors.loadDeploymentCode(ctx, dep)
		// One run of a scheduled script is journaled as "<task>/r<run>": a run cut off by a restart
		// is still due, and is replayed when it fires again ([HAR-026]).
		key := fmt.Sprintf("%s/r%d", task.ID, task.Runs)
		e := h.runCodeScript(ctx, codeScriptJob{
			actor: actor, agent: agent, dep: dep, bundle: bundle,
			key: key, script: spec.Code, timeout: codeDefaultTimeout,
		})
		if e.lost {
			return
		}
		defer func() { _ = h.store.DeleteCodeScript(context.Background(), actor.ID, key) }()
		value, logs := e.kept()
		task.Logs = logs
		task.UpdatedAt = now.UnixMilli()

		if !e.end.OK || e.diverged != "" {
			msg := strings.Join(append(e.failure(), e.notes...), "\n")
			if e.diverged != "" {
				msg = "the script could not be continued after the engine restarted: " + e.diverged
			}
			task.ConsecutiveErrors++
			task.Error = msg
			if !isCron || task.ConsecutiveErrors >= 3 {
				task.Status = protocol.TaskFailed
				task.NextRunAt = nil
				_ = h.store.UpdateTask(ctx, task)
				_ = h.enqueueNotice(ctx, task.ActorID, "", fmt.Sprintf("Schedule %s failed after %d error(s): %s", task.ID, task.ConsecutiveErrors, msg))
				h.Wake(task.ActorID)
				return
			}
			// Cron tolerates < 3 consecutive errors silently and retries next tick.
			advanceNext()
			_ = h.store.UpdateTask(ctx, task)
			return
		}
		res := struct {
			Value   json.RawMessage
			HasVal  bool
			IsFalsy bool
		}{Value: value, HasVal: value != nil, IsFalsy: value == nil || string(value) == "null" || string(value) == "false"}

		// Successful run resets consecutive error counter.
		task.ConsecutiveErrors = 0
		task.Error = ""
		task.ResultJSON = res.Value
		stillActive := advanceNext()
		_ = h.store.UpdateTask(ctx, task)

		if !res.IsFalsy && res.HasVal {
			msg := fmt.Sprintf("Schedule %s triggered: %s", task.ID, string(res.Value))
			if stillActive {
				msg += fmt.Sprintf(" (run %d; still active — call stop({ id: %q }) to cancel)", task.Runs, task.ID)
			}
			_ = h.enqueueNotice(ctx, task.ActorID, "", msg)
			h.Wake(task.ActorID)
			return
		}

		// Stayed quiet — if cron hit maxRuns without triggering, notify once!
		if isCron && !stillActive && task.MaxRuns > 0 {
			_ = h.enqueueNotice(ctx, task.ActorID, "", fmt.Sprintf("Schedule %s finished (%d/%d runs) without triggering.", task.ID, task.Runs, task.MaxRuns))
			h.Wake(task.ActorID)
		}
		return
	}

	// Case 3: bash schedule -> run on actor's machine, apply wake/quiet/3-error ceiling rules ([HAR-016]).
	if spec.Bash != "" {
		actor, _, err := h.actors.loadActorAndAgent(ctx, task.ActorID)
		if err != nil || actor.Status == protocol.ActorArchived || actor.MachineID == nil || *actor.MachineID == "" || h.machines == nil {
			task.Status = protocol.TaskStopped
			task.NextRunAt = nil
			task.UpdatedAt = now.UnixMilli()
			_ = h.store.UpdateTask(ctx, task)
			return
		}
		agent, _ := h.store.GetAgent(ctx, actor.AgentID)
		var hasTools bool
		if agent != nil {
			if dep, err := h.store.GetDeployment(ctx, agent.ID, actor.DeploymentID); err == nil {
				hasTools = hasProgrammaticTools(dep.Definition)
			}
		}
		env := h.unsealActorEnv(ctx, actor.ID)
		execRes, execErr := h.machines.ExecOnMachine(ctx, *actor.MachineID, MachineExecRequest{
			CmdID:     fmt.Sprintf("%s-r%d", task.ID, task.Runs),
			Command:   spec.Bash,
			Cwd:       derefStr(actor.MachineCwd),
			Env:       env,
			ActorID:   actor.ID,
			HasTools:  hasTools,
			TimeoutMs: 60_000,
			// Whether it wakes the actor is whether it printed anything on its stdout.
			WantStdout: true,
		})
		task.Logs = execRes.Tail
		task.UpdatedAt = now.UnixMilli()

		if execErr != nil || execRes.Exit != 0 {
			errMsg := ""
			if execErr != nil {
				errMsg = execErr.Error()
			} else {
				errMsg = fmt.Sprintf("exit status %d", execRes.Exit)
				if execRes.Status == protocol.CommandStopped {
					errMsg = fmt.Sprintf("stopped by %s", execRes.StoppedBy)
				}
				if t := strings.TrimSpace(execRes.Tail); t != "" {
					errMsg += ": " + t
				}
			}
			task.ConsecutiveErrors++
			task.Error = errMsg
			if !isCron || task.ConsecutiveErrors >= 3 {
				task.Status = protocol.TaskFailed
				task.NextRunAt = nil
				_ = h.store.UpdateTask(ctx, task)
				_ = h.enqueueNotice(ctx, task.ActorID, "", fmt.Sprintf("Schedule %s failed after %d error(s): %s", task.ID, task.ConsecutiveErrors, errMsg))
				h.Wake(task.ActorID)
				return
			}
			advanceNext()
			_ = h.store.UpdateTask(ctx, task)
			return
		}

		// Exit 0 resets consecutive error counter.
		task.ConsecutiveErrors = 0
		task.Error = ""
		stillActive := advanceNext()
		_ = h.store.UpdateTask(ctx, task)

		stdout := strings.TrimSpace(execRes.Stdout)
		if stdout != "" {
			msg := fmt.Sprintf("Schedule %s triggered:\n%s", task.ID, stdout)
			if stillActive {
				msg += fmt.Sprintf("\n(run %d; still active — call stop({ id: %q }) to cancel)", task.Runs, task.ID)
			}
			_ = h.enqueueNotice(ctx, task.ActorID, "", msg)
			h.Wake(task.ActorID)
			return
		}

		// Exit 0 + empty stdout stays quiet; if cron reached maxRuns quietly, notify once.
		if isCron && !stillActive && task.MaxRuns > 0 {
			_ = h.enqueueNotice(ctx, task.ActorID, "", fmt.Sprintf("Schedule %s finished (%d/%d runs) without triggering.", task.ID, task.Runs, task.MaxRuns))
			h.Wake(task.ActorID)
		}
	}
}

// --- Helpers ---

func (h *Harness) tryAutoUpgrade(ctx context.Context, actor *ActorRecord, agent *AgentRecord) {
	newDep, err := h.store.GetDeployment(ctx, agent.ID, agent.ActiveDeployID)
	if err != nil {
		return
	}
	code, err := h.actors.loadDeploymentCode(ctx, newDep)
	if err != nil {
		return
	}
	validatedCfg, err := h.actors.validateConfiguration(ctx, newDep, code, actor.Configuration)
	if err != nil {
		updated := *actor
		updated.Behind = &protocol.ActorBehind{
			Deployment: protocol.DeploymentRef{ID: newDep.ID, Version: newDep.Version},
			Reason:     err.Error(),
		}
		_, _ = h.store.UpdateActor(ctx, updated, actor.Epoch)
		return
	}
	updated := *actor
	updated.DeploymentID = newDep.ID
	updated.DeploymentVersion = newDep.Version
	updated.Configuration = validatedCfg
	updated.Behind = nil
	if instr, err := h.actors.evalInstructions(ctx, agent, newDep, code, updated); err == nil {
		updated.CachedInstructions = instr
	}
	_, _ = h.store.UpdateActor(ctx, updated, actor.Epoch)
}

func (h *Harness) drainMailboxToMessages(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, code string) error {
	pending, err := h.store.DrainPendingInputs(ctx, actor.ID, h.now().UnixMilli())
	if err != nil {
		return err
	}
	for _, in := range pending {
		ts := time.UnixMilli(in.CreatedAt).UTC().Format("2006-01-02T15:04Z")
		switch in.Type {
		case "notice":
			var p struct {
				From string `json:"from"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(in.Payload, &p)
			tag := fmt.Sprintf(`<notice at="%s">`, ts)
			if p.From != "" {
				tag = fmt.Sprintf(`<notice from="%s" at="%s">`, p.From, ts)
			}
			wrapped := tag + "\n" + p.Text + "\n</notice>"
			raw, _ := json.Marshal(map[string]any{"text": wrapped})
			_, _ = h.actors.AppendMessage(ctx, actor.ID, "notice", raw)
		case "agent":
			var p struct {
				From string `json:"from"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(in.Payload, &p)
			wrapped := fmt.Sprintf("<message from=%q at=%q>\n%s\n</message>", p.From, ts, p.Text)
			raw, _ := json.Marshal(map[string]any{"text": wrapped})
			_, _ = h.actors.AppendMessage(ctx, actor.ID, "input", raw)
		default:
			// What the handler made of it as it was sent ([ACT-010]).
			if len(in.Content) > 0 {
				var handled struct {
					Text  string                 `json:"text"`
					Parts []protocol.ContentPart `json:"parts"`
				}
				_ = json.Unmarshal(in.Content, &handled)
				wrapped := fmt.Sprintf("<input type=%q at=%q>\n%s\n</input>", in.Type, ts, handled.Text)
				payload := map[string]any{"type": in.Type, "text": wrapped}
				if len(handled.Parts) > 0 {
					payload["parts"] = handled.Parts
				}
				raw, _ := json.Marshal(payload)
				_, _ = h.actors.AppendMessage(ctx, actor.ID, "input", raw)
				continue
			}
			text := string(in.Payload)
			outcome, callErr := h.executor.Call(ctx, BundleCallParams{
				Key:            dep.Hash,
				Code:           code,
				AllowedSecrets: dep.Definition.Secrets,
				Op:             protocol.BundleOp{Op: protocol.BundleOpInputHandle, Type: in.Type, Payload: in.Payload},
				Context:        buildBundleContext(agent, actor),
				Host:           h.bundleHostFor(actor),
			})
			var parts []protocol.ContentPart
			if callErr == nil && outcome.OK {
				text, parts = h.parseContentParts(ctx, actor.ID, outcome.Value)
			}
			wrapped := fmt.Sprintf("<input type=%q at=%q>\n%s\n</input>", in.Type, ts, text)
			payload := map[string]any{"type": in.Type, "text": wrapped}
			if len(parts) > 0 {
				payload["parts"] = parts
			}
			raw, _ := json.Marshal(payload)
			_, _ = h.actors.AppendMessage(ctx, actor.ID, "input", raw)
		}
	}
	return nil
}

// handleInput runs the agent's handler of an input as it is sent, and is what the actor will read
// of it, as {text, parts}. A payload the handler refuses, or that it fails on, is invalid_input;
// code that does not answer is unavailable ([ACT-010]).
func (h *Harness) handleInput(ctx context.Context, actor *ActorRecord, agent *AgentRecord, dep *DeploymentRecord, typ string, payload json.RawMessage) (json.RawMessage, error) {
	code, err := h.actors.loadDeploymentCode(ctx, dep)
	if err != nil {
		return nil, err
	}
	outcome, err := h.executor.Call(ctx, BundleCallParams{
		Key:            dep.Hash,
		Code:           code,
		AllowedSecrets: dep.Definition.Secrets,
		Op:             protocol.BundleOp{Op: protocol.BundleOpInputHandle, Type: typ, Payload: payload},
		Context:        buildBundleContext(agent, actor),
		Host:           h.bundleHostFor(actor),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: the agent's code did not take the input: %v", ErrUnavailable, err)
	}
	if !outcome.OK {
		if outcome.Kind == "invalid" {
			said := make([]string, 0, len(outcome.Issues))
			for _, issue := range outcome.Issues {
				where := ""
				for _, step := range issue.Path {
					where += fmt.Sprintf(".%v", step)
				}
				if where != "" {
					said = append(said, strings.TrimPrefix(where, ".")+": "+issue.Message)
				} else {
					said = append(said, issue.Message)
				}
			}
			return nil, fmt.Errorf("%w: the input is not what %s takes. %s", ErrInvalidInput, typ, strings.Join(said, "; "))
		}
		msg := "its handler failed"
		if outcome.Error != nil && outcome.Error.Message != "" {
			msg = outcome.Error.Message
		}
		return nil, fmt.Errorf("%w: %s", ErrInvalidInput, msg)
	}
	text, parts := h.parseContentParts(ctx, actor.ID, outcome.Value)
	return json.Marshal(map[string]any{"text": text, "parts": parts})
}

func (h *Harness) buildSystemPrompt(actor *ActorRecord, dep *DeploymentRecord, prov ModelProvider) string {
	scaffold := BuildScaffold(ScaffoldParams{
		HasCode:        hasCodeMode(dep.Definition),
		HasBash:        dep.Definition.Machine,
		HasMCP:         dep.Definition.MCP,
		HasSubagents:   len(dep.Definition.Subagents) > 0,
		IsSpawnedChild: actor.ParentID != nil,
		HasImages:      modelTakes(prov, actor.Model.ID, protocol.InputImage),
		MachineCwd:     derefStr(actor.MachineCwd),
	})
	if strings.TrimSpace(actor.CachedInstructions) == "" {
		return scaffold
	}
	return scaffold + "\n\n" + actor.CachedInstructions
}

func (h *Harness) buildOfferedTools(dep *DeploymentRecord, prov ModelProvider, actor *ActorRecord) []ToolSpec {
	var tools []ToolSpec
	for _, t := range dep.Definition.Tools {
		if t.Codemode {
			continue
		}
		tools = append(tools, ToolSpec{Name: t.Name, Description: t.Description, Schema: t.Schema})
	}
	if dep.Definition.Machine {
		desc := "Run a non-interactive bash command on the actor's machine. Persistent scratch directory is $ACTOR_DIR. Use `show <image>` to return PNG/JPEG/GIF/WebP images."
		if hasProgrammaticTools(dep.Definition) {
			var cmNames []string
			for _, t := range dep.Definition.Tools {
				if t.Codemode {
					cmNames = append(cmNames, t.Name)
				}
			}
			if len(cmNames) > 0 {
				desc += " Programmatic agent tools available via `tools call <name> '<json>'`: " + strings.Join(cmNames, ", ") + "."
			}
			if dep.Definition.MCP {
				desc += " Discover and call attached MCP tools via `tools servers`, `tools search <q>`, `tools describe <name>`, and `tools call <name> '<json>'`."
			}
		}
		tools = append(tools, ToolSpec{
			Name:        "bash",
			Description: desc,
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string"},
					"cwd":     map[string]any{"type": "string"},
					"wait":    map[string]any{"type": "integer"},
					"timeout": map[string]any{"type": "integer"},
				},
				"required": []string{"command"},
			},
		})
	} else if hasCodeMode(dep.Definition) {
		tools = append(tools, ToolSpec{
			Name:        "code",
			Description: "Run isolated JavaScript with tools.*, store.get/set/delete/list, listServers(), and searchTools().",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"code": map[string]any{"type": "string"}},
				"required":   []string{"code"},
			},
		})
	}
	tools = append(tools,
		scheduleTool(dep.Definition),
		ToolSpec{
			Name:        "stop",
			Description: "Stop a running task (s*, b*, t*) or spawned subagent by ID or name.",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"id": map[string]any{"type": "string"}},
				"required":   []string{"id"},
			},
		},
	)
	if len(dep.Definition.Subagents) > 0 {
		tools = append(tools, spawnAgentTool(dep.Definition.Subagents))
	}
	if len(dep.Definition.Subagents) > 0 || actor.ParentID != nil {
		tools = append(tools, messageAgentTool(len(dep.Definition.Subagents) > 0, actor.ParentID != nil))
	}
	if dep.Definition.WebSearch && !prov.Describe().WebSearch {
		tools = append(tools, ToolSpec{
			Name:        "web_search",
			Description: "Search the web using the server's configured fallback search backend.",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": map[string]any{"type": "string"}},
				"required":   []string{"query"},
			},
		})
	}
	return tools
}

func (h *Harness) generateWithRetry(ctx context.Context, prov ModelProvider, req GenerateRequest) (GenerateResult, error) {
	backoff := h.opts.InitialBackoff
	var lastErr error
	for attempt := 0; attempt < h.opts.MaxRetries; attempt++ {
		res, err := prov.Generate(ctx, req)
		if err == nil {
			return res, nil
		}
		lastErr = err
		var pErr *ProviderError
		if !errors.As(err, &pErr) || !pErr.Retryable || attempt == h.opts.MaxRetries-1 {
			return GenerateResult{}, err
		}
		wait := backoff
		if pErr.RetryAfterMs > 0 {
			wait = time.Duration(pErr.RetryAfterMs) * time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return GenerateResult{}, ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, h.opts.MaxBackoff)
	}
	return GenerateResult{}, lastErr
}

type resolvedCredential struct {
	Secret    protocol.Secret
	BaseURL   string
	AccountID string
	CredKind  protocol.CredentialKind
	// Sealed is the account's credential as it was sealed when resolved.
	Sealed []byte
}

// markSignedOut keeps, on an account of a provider whose sign-in a refused call ends (as Claude
// Code's), that a call was refused as signed out: the account says so until it is signed in
// again. One signed in again meanwhile is left as it is.
func (h *Harness) markSignedOut(ctx context.Context, prov ModelProvider, rc resolvedCredential, err error) {
	var pErr *ProviderError
	if !prov.Describe().SignedOutOnAuthFailure || rc.CredKind == protocol.CredentialAPIKey || rc.AccountID == "" || !errors.As(err, &pErr) || pErr.Kind != protocol.FailureAuth {
		return
	}
	rec, gErr := h.store.GetAccount(ctx, rc.AccountID)
	if gErr != nil || rec.SignInSignedOut != "" || !bytes.Equal(rec.SealedCredential, rc.Sealed) {
		return
	}
	rec.SignInSignedOut = pErr.Message
	_, _ = h.store.UpdateAccount(ctx, *rec)
}

func (h *Harness) resolveActorProviderCredential(ctx context.Context, actor *ActorRecord) (resolvedCredential, error) {
	var rec *AccountRecord
	if accID, ok := actor.Accounts[actor.Model.Provider]; ok && accID != "" {
		var err error
		rec, err = h.store.GetAccount(ctx, accID)
		if err != nil {
			return resolvedCredential{}, fmt.Errorf("configured account %q not found", accID)
		}
	} else {
		accs, _, err := h.store.ListAccounts(ctx, actor.Model.Provider, 50, "")
		if err != nil {
			return resolvedCredential{}, err
		}
		for i := range accs {
			if accs[i].Default {
				rec = &accs[i]
				break
			}
		}
		if rec == nil && len(accs) > 0 {
			rec = &accs[0]
		}
	}
	if rec == nil {
		return resolvedCredential{}, fmt.Errorf("no account configured for provider %q", actor.Model.Provider)
	}
	if rec.SignInSignedOut != "" {
		return resolvedCredential{}, &ProviderError{
			Kind:    protocol.FailureAuth,
			Message: rec.SignInSignedOut,
		}
	}
	raw, err := h.sealer.Open(rec.SealedCredential)
	if err != nil {
		return resolvedCredential{}, err
	}
	baseURL := ""
	if rec.BaseURL != nil {
		baseURL = *rec.BaseURL
	}
	sec := protocol.NewSecret(string(raw))
	switch rec.Credential {
	case protocol.CredentialAPIKey:
		var payload sealedAPIKeyPayload
		if err := json.Unmarshal(raw, &payload); err == nil && payload.APIKey != "" {
			sec = protocol.NewSecret(payload.APIKey)
		}
	case protocol.CredentialAccessToken:
		var env AccessTokenEnvelope
		if err := json.Unmarshal(raw, &env); err == nil {
			// An access token is renewed when it has ended, or ends within the time its provider
			// renews before.
			prov, known := h.registry.Get(rec.Provider)
			if known && env.ExpiresAt > 0 && env.ExpiresAt <= h.now().Add(time.Duration(prov.Describe().RenewBefore)*time.Millisecond).UnixMilli() {
				if renewer, ok := prov.(CredentialRenewer); ok {
					renewed, rErr := renewer.RenewAccount(ctx, raw)
					if rErr != nil {
						var pErr *ProviderError
						if errors.As(rErr, &pErr) && pErr.Kind == protocol.FailureAuth {
							rec.SignInSignedOut = pErr.Message
							_, _ = h.store.UpdateAccount(ctx, *rec)
						}
						return resolvedCredential{}, rErr
					}
					if sealed, sErr := h.sealer.Seal(renewed.Payload); sErr == nil {
						rec.SealedCredential = sealed
						rec.SignInSignedOut = ""
						if renewed.Email != nil {
							rec.SignInEmail = renewed.Email
						}
						_, _ = h.store.UpdateAccount(ctx, *rec)
					}
					raw = renewed.Payload
					var updatedEnv AccessTokenEnvelope
					if err := json.Unmarshal(raw, &updatedEnv); err == nil {
						env = updatedEnv
					}
				}
			}
			if env.AccessToken != "" {
				sec = protocol.NewSecret(env.AccessToken)
			}
		}
	}
	return resolvedCredential{
		Secret:    sec,
		BaseURL:   baseURL,
		AccountID: rec.ID,
		CredKind:  rec.Credential,
		Sealed:    rec.SealedCredential,
	}, nil
}

func (h *Harness) recordModelUsage(ctx context.Context, actor *ActorRecord, rc resolvedCredential, kind string, res GenerateResult, genErr error, elapsedMs int64) {
	if h.usage == nil || actor == nil {
		return
	}
	rootID := actor.ID
	cur := actor
	for depth := 0; depth < 16 && cur != nil && cur.ParentID != nil && *cur.ParentID != ""; depth++ {
		parent, err := h.store.GetActor(ctx, *cur.ParentID)
		if err != nil {
			rootID = *cur.ParentID
			break
		}
		rootID = parent.ID
		cur = parent
	}
	dur := res.Usage.DurationMs
	if dur <= 0 && elapsedMs > 0 {
		dur = elapsedMs
	}
	rec := UsageCallRecord{
		ActorID:     actor.ID,
		RootActorID: rootID,
		AgentID:     actor.AgentID,
		Version:     actor.DeploymentVersion,
		AccountID:   rc.AccountID,
		Provider:    actor.Model.Provider,
		Model:       actor.Model.ID,
		Kind:        kind,
		DurationMs:  dur,
		At:          h.now().UnixMilli(),
	}
	if genErr != nil {
		rec.Failed = true
		fk := protocol.FailureOther
		var pErr *ProviderError
		if errors.As(genErr, &pErr) && pErr.Kind != "" {
			fk = pErr.Kind
		}
		rec.Failure = &fk
	} else {
		rec.TotalInput = int64(res.Usage.TotalInput)
		rec.Input = int64(res.Usage.Input)
		rec.CacheRead = int64(res.Usage.CacheRead)
		rec.CacheWrite = int64(res.Usage.CacheWrite)
		rec.Output = int64(res.Usage.Output)
		rec.Reasoning = int64(res.Usage.Reasoning)
		rec.WebSearches = res.Usage.WebSearches
		rec.Cost, rec.CostSource = EstimateModelCost(res.Usage)
	}
	_ = h.usage.RecordUsage(ctx, rec)
}

func (h *Harness) buildPostCompactionNotice(ctx context.Context, actor *ActorRecord) string {
	var lines []string
	lines = append(lines, "Conversation compacted.")
	if tasks, err := h.store.ListTasks(ctx, actor.ID, true); err == nil && len(tasks) > 0 {
		parts := make([]string, 0, len(tasks))
		for _, t := range tasks {
			parts = append(parts, fmt.Sprintf("%s (%s · %s)", t.ID, t.Kind, t.Label))
		}
		lines = append(lines, "Running tasks: "+strings.Join(parts, ", "))
	}
	if subs, _, err := h.store.ListActors(ctx, ActorListFilter{ParentID: actor.ID}, 50, ""); err == nil && len(subs) > 0 {
		parts := make([]string, 0, len(subs))
		for _, s := range subs {
			n := s.ID
			if s.ParentName != nil && *s.ParentName != "" {
				n = *s.ParentName
			} else if s.Name != nil && *s.Name != "" {
				n = *s.Name
			}
			parts = append(parts, fmt.Sprintf("%s (%s)", n, s.Status))
		}
		lines = append(lines, "Subagents: "+strings.Join(parts, ", "))
	}
	if mcps, err := h.store.ListActorMCPs(ctx, actor.ID); err == nil && len(mcps) > 0 {
		parts := make([]string, 0, len(mcps))
		for _, m := range mcps {
			parts = append(parts, m.Name)
		}
		lines = append(lines, "MCP servers: "+strings.Join(parts, ", "))
	}
	if storeEntries, err := h.store.ListActorStoreKV(ctx, actor.ID, ""); err == nil && len(storeEntries) > 0 {
		keys := make([]string, 0, len(storeEntries))
		for _, e := range storeEntries {
			keys = append(keys, e.Key)
		}
		lines = append(lines, "Store keys: "+strings.Join(keys, ", "))
	}
	return fmt.Sprintf("<notice at=%q>\n%s\n</notice>", h.now().UTC().Format("2006-01-02T15:04Z"), strings.Join(lines, "\n"))
}

func (h *Harness) enqueueNotice(ctx context.Context, actorID, from, text string) error {
	return h.enqueueMail(ctx, actorID, "notice", "", from, text)
}

// enqueueMail puts mail of the engine's in the actor's mailbox: a notice, or an agent's message.
// Mail with a key is put there once.
func (h *Harness) enqueueMail(ctx context.Context, actorID, typ, key, from, text string) error {
	idHex, err := randomHex(13)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]string{"from": from, "text": text})
	rec := ActorInputRecord{
		ID:        "inp_" + idHex,
		ActorID:   actorID,
		Type:      typ,
		Payload:   payload,
		Status:    "pending",
		CreatedAt: h.now().UnixMilli(),
	}
	if key != "" {
		rec.ExternalID = &key
	}
	_, _, err = h.store.CreateActorInput(ctx, rec)
	return err
}

// --- CodeHost & BundleHost bridges ---

func (h *Harness) bundleHostFor(actor *ActorRecord) *actorBundleHost {
	return &actorBundleHost{actors: h.actors, machines: h.machines, actor: actor}
}

type actorBundleHost struct {
	actors   *ActorService
	machines *MachineService
	actor    *ActorRecord
}

func (h *actorBundleHost) Secret(ctx context.Context, name string) (string, bool, error) {
	return h.actors.ResolveSecret(ctx, h.actor.ID, name)
}

func (h *actorBundleHost) File(ctx context.Context, req protocol.MachineFileRequest) (*protocol.MachineFilePart, error) {
	if h.machines == nil || h.actor == nil || h.actor.MachineID == nil || *h.actor.MachineID == "" {
		return nil, fmt.Errorf("%w: machine daemon not connected", ErrUnavailable)
	}
	target := strings.TrimSpace(req.Path)
	if target == "" {
		return nil, fmt.Errorf("%w: path is required", ErrInvalidRequest)
	}
	if !strings.HasPrefix(target, "/") && !strings.HasPrefix(target, "~") && h.actor.MachineCwd != nil && *h.actor.MachineCwd != "" {
		target = path.Join(*h.actor.MachineCwd, target)
	}
	switch req.Op {
	case "read":
		data, total, err := h.machines.ReadFileInternal(ctx, *h.actor.MachineID, target, req.From, req.Size)
		if err != nil {
			return nil, err
		}
		return &protocol.MachineFilePart{
			Size: total,
			Data: base64.StdEncoding.EncodeToString(data),
		}, nil
	case "write":
		raw, err := base64.StdEncoding.DecodeString(req.Data)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid base64 file payload", ErrInvalidRequest)
		}
		written, err := h.machines.WriteFileInternal(ctx, *h.actor.MachineID, target, req.From, raw)
		if err != nil {
			return nil, err
		}
		return &protocol.MachineFilePart{Size: written}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported machine file op %q", ErrInvalidRequest, req.Op)
	}
}

type actorCodeHost struct {
	h      *Harness
	actor  *ActorRecord
	agent  *AgentRecord
	dep    *DeploymentRecord
	bundle string
}

func (c *actorCodeHost) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	// MCP tool: mcp__<server>__<tool>
	if strings.HasPrefix(name, "mcp__") {
		rest := strings.TrimPrefix(name, "mcp__")
		serverName, toolName, ok := strings.Cut(rest, "__")
		if !ok || serverName == "" || toolName == "" {
			return nil, fmt.Errorf("invalid MCP tool name %q", name)
		}
		if c.h.mcp == nil {
			return nil, errors.New("MCP client unavailable")
		}
		mcps, err := c.h.store.ListActorMCPs(ctx, c.actor.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range mcps {
			if m.Name == serverName {
				headers := c.unsealHeaders(m.SealedHeaders)
				return c.h.mcp.CallTool(ctx, m.URL, headers, toolName, args)
			}
		}
		return nil, fmt.Errorf("MCP server %q is not attached to this actor", serverName)
	}

	// Agent tool (both codemode:true and codemode:false!)
	res := c.h.executeAgentBundleTool(ctx, c.actor, c.agent, c.dep, c.bundle, name, args)
	if res.isError {
		return nil, errors.New(res.text)
	}
	if json.Valid([]byte(res.text)) {
		return json.RawMessage(res.text), nil
	}
	b, _ := json.Marshal(res.text)
	return b, nil
}

func (c *actorCodeHost) ListServers(ctx context.Context) ([]MCPServerInfo, error) {
	mcps, err := c.h.store.ListActorMCPs(ctx, c.actor.ID)
	if err != nil {
		return nil, err
	}
	out := make([]MCPServerInfo, 0, len(mcps))
	for _, m := range mcps {
		out = append(out, MCPServerInfo{Name: m.Name, Description: derefStr(m.Description)})
	}
	return out, nil
}

func (c *actorCodeHost) SearchTools(ctx context.Context, query, server string, limit int) ([]MCPTool, error) {
	if limit <= 0 {
		limit = 20
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var all []MCPTool
	if server == "" {
		for _, t := range c.dep.Definition.Tools {
			all = append(all, MCPTool{Name: t.Name, Description: t.Description, Schema: t.Schema})
		}
	}
	if c.h.mcp != nil && c.dep.Definition.MCP {
		mcps, _ := c.h.store.ListActorMCPs(ctx, c.actor.ID)
		for _, m := range mcps {
			if server != "" && m.Name != server {
				continue
			}
			tools, err := c.h.mcp.ListTools(ctx, m.URL, c.unsealHeaders(m.SealedHeaders))
			if err != nil {
				continue
			}
			for _, mt := range tools {
				all = append(all, MCPTool{
					Name:        "mcp__" + m.Name + "__" + mt.Name,
					Server:      m.Name,
					Description: mt.Description,
					Schema:      mt.Schema,
				})
			}
		}
	}
	var matched []MCPTool
	for _, t := range all {
		if q == "" || strings.Contains(strings.ToLower(t.Name), q) || strings.Contains(strings.ToLower(t.Description), q) {
			matched = append(matched, t)
			if len(matched) >= limit {
				break
			}
		}
	}
	return matched, nil
}

func (c *actorCodeHost) DescribeTool(ctx context.Context, name string) (*MCPTool, error) {
	tools, err := c.SearchTools(ctx, name, "", 50)
	if err != nil {
		return nil, err
	}
	for i := range tools {
		if tools[i].Name == name {
			return &tools[i], nil
		}
	}
	return nil, ErrNotFound
}

func (c *actorCodeHost) StoreGet(ctx context.Context, key string) (json.RawMessage, bool, error) {
	items, err := c.h.store.ListActorStoreKV(ctx, c.actor.ID, key)
	if err != nil || len(items) == 0 {
		return nil, false, err
	}
	return items[0].Value, true, nil
}

func (c *actorCodeHost) StoreSet(ctx context.Context, key string, value json.RawMessage) error {
	total, err := c.h.store.ActorStoreTotalBytes(ctx, c.actor.ID)
	if err != nil {
		return err
	}
	if total+int64(len(key)+len(value)) > actorStoreMaxBytes {
		return fmt.Errorf("actor store exceeds 10 MiB cap")
	}
	return c.h.store.SetActorStoreKV(ctx, c.actor.ID, key, value, c.h.now().UnixMilli())
}

func (c *actorCodeHost) StoreDelete(ctx context.Context, key string) error {
	return c.h.store.DeleteActorStoreKV(ctx, c.actor.ID, key)
}

func (c *actorCodeHost) StoreList(ctx context.Context) ([]string, error) {
	items, err := c.h.store.ListActorStoreKV(ctx, c.actor.ID, "")
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(items))
	for _, it := range items {
		keys = append(keys, it.Key)
	}
	return keys, nil
}

func (c *actorCodeHost) unsealHeaders(sealed []byte) map[string]string {
	if len(sealed) == 0 {
		return nil
	}
	raw, err := c.h.sealer.Open(sealed)
	if err != nil {
		return nil
	}
	var out map[string]string
	_ = json.Unmarshal(raw, &out)
	return out
}

// --- Pure helpers ---

func hasCodeMode(def protocol.AgentDefinition) bool {
	if def.Machine {
		return false
	}
	return hasProgrammaticTools(def)
}

func hasProgrammaticTools(def protocol.AgentDefinition) bool {
	if def.MCP {
		return true
	}
	for _, t := range def.Tools {
		if t.Codemode {
			return true
		}
	}
	return false
}

func isToolRetrySafe(def protocol.AgentDefinition, name string) bool {
	for _, t := range def.Tools {
		if t.Name == name {
			return t.RetrySafe
		}
	}
	return false
}

func buildBundleContext(agent *AgentRecord, actor *ActorRecord) protocol.BundleContext {
	var mach *protocol.BundleMachineRef
	if actor.MachineID != nil && actor.MachineCwd != nil {
		mach = &protocol.BundleMachineRef{ID: *actor.MachineID, Cwd: *actor.MachineCwd}
	}
	return protocol.BundleContext{
		Agent:         protocol.BundleAgentRef{ID: agent.ID, Name: agent.Name},
		Actor:         protocol.BundleActorRef{ID: actor.ID, Name: actor.Name, ExternalID: actor.ExternalID},
		Model:         protocol.BundleModelRef{Provider: actor.Model.Provider, ID: actor.Model.ID, Reasoning: actor.Model.Reasoning},
		Configuration: actor.Configuration,
		Machine:       mach,
	}
}

func formatContentJSON(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return string(raw)
}

func toTaskDTO(r TaskRecord) protocol.Task {
	return protocol.Task{
		ID:                r.ID,
		Actor:             r.ActorID,
		Kind:              r.Kind,
		Label:             r.Label,
		Status:            r.Status,
		Runs:              r.Runs,
		MaxRuns:           r.MaxRuns,
		NextRunAt:         r.NextRunAt,
		ConsecutiveErrors: r.ConsecutiveErrors,
		Error:             r.Error,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}
}

func toCompactionDTO(r CompactionRecord) protocol.Compaction {
	return protocol.Compaction{
		ID:          r.ID,
		Actor:       r.ActorID,
		AtSeq:       r.AtSeq,
		Kind:        r.Kind,
		Replacement: r.Replacement,
		KeepFromSeq: r.KeepFromSeq,
		CreatedAt:   r.CreatedAt,
	}
}

func firstLineLabel(s, fallback string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(line) > 80 {
		line = line[:80]
	}
	if line == "" {
		return fallback
	}
	return line
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
