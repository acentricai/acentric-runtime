package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/mcp"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/search"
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
	VideoDecoder       executors.VideoDecoder
	MaxRetries         int
	InitialBackoff     time.Duration
	MaxBackoff         time.Duration
	MaxRetryAfter      time.Duration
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
	blobs    kit.BlobStore
	bus      kit.EventBus
	sealer   kit.Sealer
	executor executors.Executor
	registry *providers.Registry
	actors   *ActorService
	settings SearchSettings
	machines MachineRunner
	usage    kit.UsageRecorder
	audit    kit.AuditRecorder
	code     executors.CodeRunner
	mcp      mcp.Client
	search   search.Client
	now      func() time.Time
	opts     HarnessOptions

	sem        chan struct{}
	videoSlots chan struct{}

	mu      sync.Mutex
	closing bool
	running map[string]*activeTurn

	bgMu    sync.Mutex
	bgTasks map[string]*bgTaskHandle

	mailMu   sync.Mutex
	mailSubs map[string]map[chan struct{}]struct{}

	renewMu      sync.Mutex
	renewFlights map[string]*renewFlight

	storeMu sync.Mutex
}

type renewFlight struct {
	done chan struct{}
	err  error
}

var _ machines.ToolProxyHandler = (*Harness)(nil)

// SetMachines attaches the MachineService used by machine:true actors for bash, scheduled bash, and isolate file bridging.
func (h *Harness) SetMachines(m MachineRunner) {
	h.machines = m
}

// SetOps attaches usage and audit recorders for immutable model-call metering and control-plane auditing.
func (h *Harness) SetOps(usage kit.UsageRecorder, audit kit.AuditRecorder) {
	h.usage = usage
	h.audit = audit
}

type activeTurn struct {
	cancel      context.CancelFunc
	interrupted atomic.Bool
	rewake      bool
	forceRewake bool
	done        chan struct{}
}

// NewHarness constructs a Harness and registers its wake hook onto actors.
func NewHarness(
	store Store,
	blobs kit.BlobStore,
	bus kit.EventBus,
	sealer kit.Sealer,
	executor executors.Executor,
	registry *providers.Registry,
	actors *ActorService,
	settings SearchSettings,
	code executors.CodeRunner,
	mcp mcp.Client,
	search search.Client,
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
	if opts.MaxRetryAfter <= 0 {
		opts.MaxRetryAfter = time.Hour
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
		store:        store,
		blobs:        blobs,
		bus:          bus,
		sealer:       sealer,
		executor:     executor,
		registry:     registry,
		actors:       actors,
		settings:     settings,
		code:         code,
		mcp:          mcp,
		search:       search,
		now:          now,
		opts:         opts,
		sem:          make(chan struct{}, opts.MaxConcurrentTurns),
		videoSlots:   make(chan struct{}, 2),
		running:      make(map[string]*activeTurn),
		bgTasks:      make(map[string]*bgTaskHandle),
		mailSubs:     make(map[string]map[chan struct{}]struct{}),
		renewFlights: make(map[string]*renewFlight),
	}
	if actors != nil {
		actors.SetWakeHook(h.Wake)
		actors.SetInputHandler(h.handleInput)
		actors.SetBeforeDeleteHook(h.stopForDelete)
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
	if h.closing {
		h.mu.Unlock()
		return nil
	}
	if _, active := h.running[actorID]; active {
		h.mu.Unlock()
		return nil
	}
	turnCtx, cancel := context.WithCancel(ctx)
	at := &activeTurn{cancel: cancel, done: make(chan struct{})}
	h.running[actorID] = at
	h.mu.Unlock()

	h.driveTurnRunner(turnCtx, cancel, actorID, at, true)
	return nil
}

// Interrupt ends an active turn cleanly while keeping pending mailbox & running tasks intact.
func (h *Harness) Interrupt(ctx context.Context, p protocol.Principal, actorID string) (protocol.Actor, error) {
	actor, _, err := h.actors.resolveActor(ctx, p, protocol.PermActorsStop, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.Actor{}, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	h.cancelActive(actor.ID)
	_ = h.WaitIdle(ctx, actor.ID)
	return h.actors.GetActor(ctx, p, actor.ID)
}

// Abort hard-stops an actor: interrupts active turn, stops all running tasks & direct subagents,
// and marks waiting mailbox inputs quiet.
func (h *Harness) Abort(ctx context.Context, p protocol.Principal, actorID string) (protocol.AbortResponse, error) {
	actor, _, err := h.actors.resolveActor(ctx, p, protocol.PermActorsStop, actorID)
	if err != nil {
		return protocol.AbortResponse{}, err
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.AbortResponse{}, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}

	_ = h.store.MarkActorStopping(ctx, actor.ID, h.now().UnixMilli())
	abortCompleted := false
	defer func() {
		if abortCompleted {
			_ = h.store.ClearActorStopping(context.Background(), actor.ID)
		}
	}()

	interrupted := h.cancelActive(actor.ID)
	if err := h.WaitIdle(ctx, actor.ID); err != nil {
		return protocol.AbortResponse{}, err
	}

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

	// Abort direct subagents (paginated so >200 children are never missed).
	stoppedAgents := 0
	cursor := ""
	for {
		children, next, err := h.store.ListActors(ctx, ActorListFilter{ParentID: actor.ID}, 200, cursor)
		if err != nil {
			return protocol.AbortResponse{}, err
		}
		for _, child := range children {
			if child.Status == protocol.ActorArchived {
				continue
			}
			if _, err := h.Abort(ctx, p, child.ID); err == nil {
				stoppedAgents++
			}
		}
		if next == nil || *next == "" {
			break
		}
		cursor = *next
	}

	// Mark waiting mailbox inputs quiet
	_, _ = h.store.MarkPendingInputsQuiet(ctx, actor.ID)
	abortCompleted = true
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
	actor, _, err := h.actors.resolveActor(ctx, p, protocol.PermActorsSend, actorID)
	if err != nil {
		return protocol.Actor{}, err
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.Actor{}, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	if actor.Status == protocol.ActorWorking {
		return protocol.Actor{}, fmt.Errorf("%w: actor is already working", kit.ErrActorBusy)
	}
	if actor.LastTurn != nil && actor.LastTurn.Reason == string(protocol.FailureReasoningDeadline) {
		return protocol.Actor{}, fmt.Errorf("%w: reasoning deadline expired, send new input", kit.ErrConflict)
	}
	if actor.LastTurn == nil || actor.LastTurn.End != "failed" {
		return protocol.Actor{}, fmt.Errorf("%w: actor's last turn did not fail", kit.ErrConflict)
	}

	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		return protocol.Actor{}, fmt.Errorf("%w: engine is shutting down", kit.ErrUnavailable)
	}
	if _, active := h.running[actor.ID]; active {
		h.mu.Unlock()
		return protocol.Actor{}, fmt.Errorf("%w: actor is already working", kit.ErrActorBusy)
	}
	turnCtx, cancel := context.WithCancel(context.Background())
	at := &activeTurn{cancel: cancel, done: make(chan struct{})}
	h.running[actor.ID] = at
	h.mu.Unlock()

	go h.driveTurnRunner(turnCtx, cancel, actor.ID, at, true)

	return h.actors.GetActor(ctx, p, actor.ID)
}

// Compact performs non-destructive conversation compaction between turns and appends a post-compaction <notice>.
func (h *Harness) Compact(ctx context.Context, p protocol.Principal, actorID string) (protocol.CompactResponse, error) {
	actor, agent, err := h.actors.resolveActor(ctx, p, protocol.PermActorsWrite, actorID)
	if err != nil {
		return protocol.CompactResponse{}, err
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.CompactResponse{}, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	if actor.Status == protocol.ActorWorking {
		return protocol.CompactResponse{}, fmt.Errorf("%w: cannot compact while actor is working", kit.ErrActorBusy)
	}

	// Reserve the actor's running slot so a concurrent Wake/Retry/Compact cannot race with compaction.
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		return protocol.CompactResponse{}, fmt.Errorf("%w: engine is shutting down", kit.ErrUnavailable)
	}
	if _, active := h.running[actor.ID]; active {
		h.mu.Unlock()
		return protocol.CompactResponse{}, fmt.Errorf("%w: cannot compact while actor is working", kit.ErrActorBusy)
	}
	compactCtx, cancel := context.WithCancel(ctx)
	at := &activeTurn{cancel: cancel, done: make(chan struct{})}
	h.running[actor.ID] = at
	h.mu.Unlock()

	defer func() {
		cancel()
		h.mu.Lock()
		rewake := at.rewake && !h.closing
		force := at.forceRewake
		delete(h.running, actor.ID)
		close(at.done)
		h.mu.Unlock()
		if rewake {
			h.wakeInternal(actor.ID, force)
		}
	}()

	// Re-check status after acquiring the running slot.
	if fresh, gErr := h.store.GetActor(compactCtx, actor.ID); gErr == nil {
		actor = fresh
		if actor.Status == protocol.ActorArchived {
			return protocol.CompactResponse{}, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
		}
		if actor.Status == protocol.ActorWorking {
			return protocol.CompactResponse{}, fmt.Errorf("%w: cannot compact while actor is working", kit.ErrActorBusy)
		}
	}

	prov, ok := h.registry.Get(actor.Model.Provider)
	if !ok {
		return protocol.CompactResponse{}, fmt.Errorf("%w: provider %q not registered", kit.ErrUnavailable, actor.Model.Provider)
	}
	dep, err := h.store.GetDeployment(compactCtx, agent.ID, actor.DeploymentID)
	if err != nil {
		return protocol.CompactResponse{}, err
	}
	st, err := h.prepareStep(compactCtx, actor, dep, prov)
	if err != nil {
		return protocol.CompactResponse{}, err
	}
	if len(st.view.entries) == 0 {
		return protocol.CompactResponse{Compacted: false}, nil
	}
	// The recent turns are kept as they are, as in any compaction ([HAR-013]).
	rec, err := h.compactNow(compactCtx, actor, dep, prov, st)
	if err != nil {
		if compactCtx.Err() != nil {
			return protocol.CompactResponse{}, err
		}
		return protocol.CompactResponse{}, fmt.Errorf("%w: the conversation could not be compacted: %v", kit.ErrProviderFailed, err)
	}
	if rec == nil {
		return protocol.CompactResponse{Compacted: false}, nil
	}
	dto := toCompactionDTO(*rec)
	return protocol.CompactResponse{Compacted: true, Compaction: &dto}, nil
}

// ListCompactions returns past compaction records, newest first.
func (h *Harness) ListCompactions(ctx context.Context, p protocol.Principal, actorID string) (protocol.CompactionListResponse, error) {
	actor, _, err := h.actors.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.CompactionListResponse{}, err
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
	actor, _, err := h.actors.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.TaskListResponse{}, err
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
	actor, _, err := h.actors.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.TaskDetail{}, err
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
	actor, _, err := h.actors.resolveActor(ctx, p, protocol.PermActorsStop, actorID)
	if err != nil {
		return protocol.Task{}, err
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
	due, err := h.store.ListDueSchedules(ctx, h.now().UnixMilli())
	if err != nil {
		return err
	}
	for _, task := range due {
		h.fireSchedule(ctx, task, h.now())
	}
	return nil
}

// --- Turn State Machine ---

func (h *Harness) stopForDelete(ctx context.Context, actorID string) {
	h.cancelActive(actorID)
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	_ = h.WaitIdle(waitCtx, actorID)
	cancel()

	actor, _ := h.store.GetActor(ctx, actorID)
	tasks, _ := h.store.ListTasks(ctx, actorID, true)
	for _, t := range tasks {
		h.stopDetachedTask(actorID, t.ID)
		if t.Kind == protocol.TaskBash && h.machines != nil && actor != nil && actor.MachineID != nil && *actor.MachineID != "" {
			h.machines.StopCommandInternal(ctx, *actor.MachineID, actorID, t.ID)
		}
	}
}

func (h *Harness) cancelActive(actorID string) bool {
	h.mu.Lock()
	at := h.running[actorID]
	if at != nil {
		at.interrupted.Store(true)
		at.cancel()
	}
	h.mu.Unlock()
	return at != nil
}

// driveTurnRunner runs runLoop and atomically checks for any Wake that arrived while exiting
// before releasing h.running[actorID], eliminating lost-wakeup races.
func (h *Harness) driveTurnRunner(ctx context.Context, cancel context.CancelFunc, actorID string, at *activeTurn, forceStart bool) {
	defer cancel()
	force := forceStart
	for {
		h.runLoop(ctx, actorID, at, force)
		h.mu.Lock()
		if !h.closing && ctx.Err() == nil && at.rewake {
			at.rewake = false
			force = at.forceRewake
			at.forceRewake = false
			h.mu.Unlock()
			continue
		}
		delete(h.running, actorID)
		close(at.done)
		h.mu.Unlock()
		return
	}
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
func (h *Harness) executeSingleTurn(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, at *activeTurn, recoveringCalls []PendingToolCallRecord, recovering bool) {
	if !h.acquireTurnSlot(ctx) {
		return
	}
	defer h.releaseTurnSlot()

	endTurn := func(end, reason string) {
		nowMs := h.now().UnixMilli()
		lt := &protocol.TurnEnd{End: end, Reason: reason, At: nowMs}
		for attempt := 0; attempt < 8; attempt++ {
			latest, err := h.store.GetActor(context.Background(), actor.ID)
			if err != nil || latest.Status == protocol.ActorArchived {
				return
			}
			_, err = h.actors.TransitionStatus(context.Background(), actor.ID, latest.Epoch, protocol.ActorIdle, lt)
			if err == nil || !errors.Is(err, kit.ErrConflict) {
				return
			}
		}
	}

	// A turn that goes on after a restart keeps where it started and stays on its current
	// deployment until settled; a fresh turn may auto-upgrade before draining mailbox ([HAR-029]).
	goesOn := recovering && actor.Status == protocol.ActorWorking
	if !goesOn && !actor.Pinned && actor.DeploymentID != agent.ActiveDeployID {
		h.tryAutoUpgrade(ctx, actor, agent)
		if reloaded, err := h.store.GetActor(ctx, actor.ID); err == nil {
			actor = reloaded
		}
	}

	dep, err := h.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		if goesOn {
			endTurn("failed", err.Error())
		}
		return
	}
	code, err := h.actors.loadDeploymentCode(ctx, dep)
	if err != nil {
		if goesOn {
			endTurn("failed", err.Error())
		}
		return
	}

	turn, err := h.store.GetActorTurn(ctx, actor.ID)
	// Explicit retries of a failed persistent call resume its existing window.
	retryPersistent := recovering && actor.LastTurn != nil && actor.LastTurn.End == "failed" && actor.Model.ReasoningMode == protocol.ReasoningPersistent && turn.DeadlineMs != 0
	if (!goesOn && !retryPersistent) || errors.Is(err, kit.ErrNotFound) {
		next, nErr := h.nextSeqOf(ctx, actor.ID)
		if nErr != nil {
			if goesOn {
				endTurn("failed", nErr.Error())
			}
			return
		}
		turn = ActorTurnRecord{ActorID: actor.ID, StartSeq: next}
	} else if err != nil {
		if goesOn {
			endTurn("failed", err.Error())
		}
		return
	}
	if actor.Status != protocol.ActorWorking {
		saved, err := h.actors.TransitionStatus(ctx, actor.ID, actor.Epoch, protocol.ActorWorking, nil)
		if err != nil {
			return
		}
		actor = &saved
	}

	if actor.Model.ReasoningMode == protocol.ReasoningPersistent && turn.DeadlineMs == 0 {
		// Bound the very first request too, even if a restart loses its response.
		turn.DeadlineMs = h.now().Add(24 * time.Hour).UnixMilli()
	}
	handleCtxErr := func(err error) {
		if ctx.Err() != nil {
			if h.isClosing() && !at.interrupted.Load() {
				// Graceful shutdown timeout: preserve working state for next boot RecoverAll.
				return
			}
			endTurn("interrupted", "turn interrupted")
			return
		}
		var pErr *providers.ProviderError
		if errors.As(err, &pErr) && pErr.Kind == protocol.FailureReasoningDeadline {
			if leaveErr := h.store.LeaveOutMessages(context.Background(), actor.ID, turn.StartSeq); leaveErr != nil {
				endTurn("failed", leaveErr.Error())
				return
			}
			endTurn("failed", string(pErr.Kind))
			return
		}
		endTurn("failed", err.Error())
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
		handleCtxErr(err)
		return
	}
	if len(recoveringCalls) > 0 {
		if !h.recoverPendingCalls(ctx, actor, agent, dep, code, at, recoveringCalls, turn.DeadlineMs) {
			return
		}
	}

	// 4. Drain any pending inputs (and quiet notices) into conversation messages.
	if err := h.drainMailboxToMessages(ctx, actor, agent, dep, code); err != nil {
		handleCtxErr(err)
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
			if h.isClosing() && !at.interrupted.Load() {
				// Graceful shutdown timeout: preserve working state in SQLite for next boot RecoverAll.
				return
			}
			endTurn("interrupted", "turn interrupted")
			return
		}

		if turn.DeadlineMs > 0 && h.now().UnixMilli() >= turn.DeadlineMs {
			handleCtxErr(deadlineError())
			return
		}
		st, err := h.prepareStep(ctx, actor, dep, prov)
		if err != nil {
			handleCtxErr(err)
			return
		}

		st.turn = &turn
		// Proactive context-window compaction ([HAR-021]); a failed one fails the turn.
		if err := h.compactWhenDue(ctx, actor, dep, prov, st); err != nil {
			handleCtxErr(err)
			return
		}
		threshold, _, _ := compactionNumbers(dep, prov, actor.Model.ID)

		var genRes providers.GenerateResult
		staleRetried := false
		for {
			callStart := h.now()
			genRes, err = h.generateWithRetry(ctx, prov, providers.GenerateRequest{
				Credential:    st.rc.Secret,
				BaseURL:       st.rc.BaseURL,
				Model:         actor.Model.ID,
				SessionID:     actor.ID,
				SystemPrompt:  st.systemPrompt,
				Messages:      messagesOf(st.view.entries),
				Tools:         st.sendTools,
				AllowedTools:  st.allowed,
				Reasoning:     st.level(actor),
				ReasoningMode: actor.Model.ReasoningMode,
				DeadlineMs:    turn.DeadlineMs,
				WebSearch:     st.webSearch,
				CompactAt:     compactAtFor(prov, threshold),
				Logs:          providers.ActorSessionLog(h.store, actor.ID),
			})
			h.recordModelUsage(context.Background(), actor, st.rc, "turn", genRes, err, h.now().Sub(callStart).Milliseconds())
			if err == nil {
				break
			}
			h.markSignedOut(context.Background(), prov, st.rc, err)
			var pErr *providers.ProviderError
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
					err = fmt.Errorf("%v Compacting it failed: %w", err, cErr)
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
			if h.isClosing() && !at.interrupted.Load() {
				return
			}
			if ctx.Err() != nil || at.interrupted.Load() {
				endTurn("interrupted", "turn interrupted")
				return
			}
			handleCtxErr(err)
			return
		}
		justCompacted = false

		// Persist the provider-native AssistantMessage verbatim, with the prompt fingerprint it
		// was answered under and the size of the call ([HAR-023], [HAR-021]), and then what the
		// call was sent, for deciding which reasoning the next call may be sent back.
		// Use context.Background() across this persistence sequence so a turn cancellation cannot
		// leave an unanswered assistant tool_use without its corresponding pending tool calls.
		genRes.Message.PromptFingerprint = st.reasoning.Fingerprint
		genRes.Message.Tokens = genRes.Usage.TotalInput + genRes.Usage.Output
		if genRes.Usage.TotalInput == 0 {
			genRes.Message.Tokens = genRes.Usage.Input + genRes.Usage.Output
		}
		msgBytes, _ := json.Marshal(genRes.Message)

		view := prov.Read(genRes.Message)
		var owed []PendingToolCallRecord
		turnChanged := turn.tightenDeadline(genRes.DeadlineMs)
		expired := genRes.StopReason == providers.StopDeadline ||
			(len(view.ToolCalls) > 0 && turn.DeadlineMs > 0 && h.now().UnixMilli() >= turn.DeadlineMs)
		if expired {
			// A restart after committing the response must not resume an expired turn.
			turnChanged = turn.tightenDeadline(h.now().UnixMilli()) || turnChanged
		}
		if !expired && genRes.StopReason != providers.StopRefusal && len(view.ToolCalls) > 0 {
			owed = make([]PendingToolCallRecord, len(view.ToolCalls))
			for i, tc := range view.ToolCalls {
				if tc.NativeVideo {
					tc.Arguments = bindVideo(tc.Arguments, st.view.entries)
					view.ToolCalls[i] = tc
				} else if protocol.IsVideoCall(tc.Name) {
					endTurn("failed", "A function cannot impersonate a video call")
					return
				}
				owed[i] = PendingToolCallRecord{
					ActorID:   actor.ID,
					CallID:    tc.ID,
					ToolName:  tc.Name,
					ArgsJSON:  tc.Arguments,
					RetrySafe: tc.NativeVideo || isToolRetrySafe(dep.Definition, tc.Name),
					Ordinal:   i,
				}
			}
		}
		var reasoningToSave *ReasoningRecord
		if st.reasoningChanged() {
			r := st.reasoning
			reasoningToSave = &r
		}
		var resetTurn *ActorTurnRecord
		if turnChanged || turn.CutOffs != 0 {
			turn.CutOffs = 0
			t := turn
			resetTurn = &t
		}
		// Commit the answer, reasoning, owed work and deadline together for restart recovery.
		entry, err := h.store.CommitAssistantStep(context.Background(), actor.ID, msgBytes, h.now().UnixMilli(), reasoningToSave, owed, resetTurn)
		if err != nil {
			endTurn("failed", err.Error())
			return
		}
		h.actors.publishMessageEvent(context.Background(), actor.ID, entry)

		if expired {
			handleCtxErr(deadlineError())
			return
		}
		// The model declined: its answer is kept, and the turn, from the mail it began with, is
		// left out of what the model is sent from now on ([HAR-029]).
		if genRes.StopReason == providers.StopRefusal {
			if err := h.store.LeaveOutMessages(context.Background(), actor.ID, turn.StartSeq); err != nil {
				endTurn("failed", err.Error())
				return
			}
			endTurn("refused", "The model declined")
			return
		}

		if len(view.ToolCalls) == 0 {
			// The provider paused in the middle of its own work (a search it runs itself):
			// sent its answer back, it goes on.
			if genRes.StopReason == providers.StopPauseTurn {
				_ = h.drainMailboxToMessages(ctx, actor, agent, dep, code)
				continue
			}
			endTurn("ok", "")
			return
		}

		// When a step has multiple tool calls, persist each result as it finishes so a restart
		// before slower siblings finish never re-runs completed calls ([HAR-004]). For a single
		// tool call, CommitToolResults commits the result and clears pending calls immediately.
		var onToolDone func(int, toolExecResult)
		if len(view.ToolCalls) > 1 {
			onToolDone = func(i int, res toolExecResult) {
				if ctx.Err() != nil && h.isClosing() && !at.interrupted.Load() {
					return
				}
				tc := view.ToolCalls[i]
				_ = h.store.SetPendingToolCallResult(context.Background(), actor.ID, tc.ID, toolResultPayload(tc.ID, tc.Name, res))
			}
		}
		results := h.executeToolCalls(ctx, actor, agent, dep, code, view.ToolCalls, onToolDone)
		if h.isClosing() && !at.interrupted.Load() && ctx.Err() != nil {
			// Shutdown timed out while tools were executing: leave owed calls in SQLite for RecoverAll.
			return
		}
		payloads := make([][]byte, len(view.ToolCalls))
		for i, tc := range view.ToolCalls {
			payloads[i] = toolResultPayload(tc.ID, tc.Name, results[i])
		}
		entries, err := h.store.CommitToolResults(context.Background(), actor.ID, payloads, h.now().UnixMilli())
		if err != nil {
			endTurn("failed", err.Error())
			return
		}
		for _, te := range entries {
			h.actors.publishMessageEvent(context.Background(), actor.ID, te)
		}

		if ctx.Err() != nil || at.interrupted.Load() {
			if h.isClosing() && !at.interrupted.Load() {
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
	if res.video != nil {
		payload["video"] = res.video
	}
	if len(res.parts) > 0 {
		payload["parts"] = res.parts
	}
	b, _ := json.Marshal(payload)
	return b
}

// recoverPendingCalls settles owed tool calls after a restart (Phase 1 spawn_agent before
// Phase 2 sibling calls, appended in Ordinal order). Returns false if graceful shutdown
// interrupted recovery and owed calls were preserved for next boot.
func (h *Harness) recoverPendingCalls(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code string, at *activeTurn, pending []PendingToolCallRecord, deadlineMs int64) bool {
	payloads := make([][]byte, len(pending))
	runOne := func(i int) bool {
		pc := pending[i]
		if len(pc.ResultJSON) > 0 {
			payloads[i] = pc.ResultJSON
			return true
		}
		if h.isClosing() && !at.interrupted.Load() && ctx.Err() != nil {
			return false
		}
		var res toolExecResult
		if deadlineMs > 0 && h.now().UnixMilli() >= deadlineMs {
			res = toolExecResult{text: "The reasoning deadline passed. This call was not retried.", isError: true}
		} else if pc.ToolName == "code" && hasCodeMode(dep.Definition) {
			res = h.recoverCodeCall(ctx, actor, agent, dep, code, pc)
		} else if pc.RetrySafe || remadeAfterRestart(pc.ToolName) {
			res = h.executeSingleTool(ctx, actor, agent, dep, code, protocol.ToolCall{
				ID:          pc.CallID,
				Name:        pc.ToolName,
				Arguments:   pc.ArgsJSON,
				NativeVideo: protocol.IsVideoCall(pc.ToolName),
			})
		} else {
			res = toolExecResult{
				text:    fmt.Sprintf("Tool call %q (%s) was cut off by an engine restart and was not re-executed because retrySafe is false; it may or may not have completed.", pc.ToolName, pc.CallID),
				isError: true,
			}
		}
		if h.isClosing() && !at.interrupted.Load() && ctx.Err() != nil {
			return false
		}
		payload := toolResultPayload(pc.CallID, pc.ToolName, res)
		payloads[i] = payload
		_ = h.store.SetPendingToolCallResult(context.Background(), actor.ID, pc.CallID, payload)
		return true
	}

	// Phase 1: settle spawn_agent calls first so recovered message_agent calls find the child ([HAR-002]).
	for i, pc := range pending {
		if pc.ToolName == "spawn_agent" {
			if !runOne(i) {
				return false
			}
		}
	}
	// Phase 2: settle remaining owed calls.
	for i, pc := range pending {
		if pc.ToolName != "spawn_agent" {
			if !runOne(i) {
				return false
			}
		}
	}
	// Commit and clear together so a second crash cannot duplicate an output.
	entries, err := h.store.CommitToolResults(context.Background(), actor.ID, payloads, h.now().UnixMilli())
	if err != nil {
		return false
	}
	for _, entry := range entries {
		h.actors.publishMessageEvent(context.Background(), actor.ID, entry)
	}
	return true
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
