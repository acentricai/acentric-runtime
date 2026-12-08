package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	// defaultMaxConcurrentTurns is how many actors are in a turn at once: the rest wait their
	// turn, in order ([HAR-032]).
	defaultMaxConcurrentTurns = 1000
	defaultTaskWait           = 30 * time.Second
	defaultTaskFloor          = 10 * time.Second
	defaultContextWindow      = 200_000
	defaultCompactionShare    = 0.80
	defaultRetainRecentTokens = 20_000
)

type bgTaskHandle struct {
	cancel    context.CancelFunc
	stopped   atomic.Bool
	delivered atomic.Bool
}

type bgTaskOutcome struct {
	status     protocol.TaskStatus
	resultJSON []byte
	logs       string
	errText    string
	text       string
	isError    bool
	parts      []protocol.ContentPart
	// onPersisted runs once the task's end is stored (or it was stopped).
	onPersisted func()
}

func bgTaskKey(actorID, taskID string) string {
	return actorID + ":" + taskID
}

// RecoverAll scans durable storage on startup and automatically resumes:
//  1. Interrupted cascading aborts (actor_stopping),
//  2. Orphaned running detached bash/code tasks (bash waited for again on its machine, code
//     replayed, any other marked lost + single wake notice),
//  3. Every unfinished actor (status == working, pending inputs, or pending owed tool calls).
func (h *Harness) RecoverAll(ctx context.Context) (int, error) {
	ownerP := protocol.Principal{Kind: protocol.PrincipalOwner}

	// 1. Resume any interrupted cascading aborts.
	stoppingIDs, err := h.store.ListStoppingActorIDs(ctx)
	if err != nil {
		return 0, err
	}
	for _, actorID := range stoppingIDs {
		if _, abortErr := h.Abort(ctx, ownerP, actorID); abortErr != nil {
			_ = h.store.ClearActorStopping(ctx, actorID)
		}
	}

	// 2. Reconcile orphaned detached bash/code tasks left in status=running before crash.
	runningTasks, err := h.store.ListRunningDetachedTasks(ctx)
	if err != nil {
		return 0, err
	}
	nowMs := h.now().UnixMilli()
	for _, t := range runningTasks {
		h.bgMu.Lock()
		_, live := h.bgTasks[bgTaskKey(t.ActorID, t.ID)]
		h.bgMu.Unlock()
		if live {
			continue
		}
		// A `code` task whose script is stored is replayed and goes on in the background
		// ([HAR-026]); one whose turn still owes its call is continued by that turn instead.
		if t.Kind == protocol.TaskCode {
			if rec, err := h.store.GetCodeScript(ctx, t.ActorID, t.ID); err == nil {
				if rec.CallID != "" && h.owesCall(ctx, t.ActorID, rec.CallID) {
					continue
				}
				if _, err := h.resumeCodeTask(ctx, t, 0); err == nil {
					continue
				}
			}
		}
		// A `bash` task's command went on on its machine, which says how it ended on its next
		// connection ([MACH-016]).
		if t.Kind == protocol.TaskBash {
			if err := h.resumeBashTask(ctx, t); err == nil {
				continue
			}
		}
		t.Status = protocol.TaskLost
		t.Error = "task lost during engine restart"
		t.UpdatedAt = nowMs
		_ = h.store.UpdateTask(ctx, t)
		_ = h.enqueueNotice(ctx, t.ActorID, "", fmt.Sprintf("Task %s (%s) was lost when the engine restarted.", t.ID, t.Label))
	}

	// 3. Wake/recover every unfinished actor through the concurrency semaphore.
	unfinished, err := h.store.ListUnfinishedActorIDs(ctx)
	if err != nil {
		return 0, err
	}
	for _, actorID := range unfinished {
		h.wakeInternal(actorID, true)
	}
	return len(unfinished), nil
}

// owesCall reports whether actorID's turn still owes the tool call callID.
func (h *Harness) owesCall(ctx context.Context, actorID, callID string) bool {
	pending, err := h.store.ListPendingToolCalls(ctx, actorID)
	if err != nil {
		return false
	}
	for _, pc := range pending {
		if pc.CallID == callID {
			return true
		}
	}
	return false
}

// Close prevents new turns from starting, waits up to ctx deadline for in-flight turns
// to finish and commit, and cancels remaining turns cleanly while preserving durable state.
func (h *Harness) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closing = true
	active := make([]*activeTurn, 0, len(h.running))
	for _, at := range h.running {
		active = append(active, at)
	}
	h.mu.Unlock()

	allDone := make(chan struct{})
	go func() {
		for _, at := range active {
			<-at.done
		}
		close(allDone)
	}()

	var waitErr error
	select {
	case <-allDone:
	case <-ctx.Done():
		waitErr = ctx.Err()
		// Cancel still-running turns without marking them interrupted so durable state remains owed for next boot.
		for _, at := range active {
			at.cancel()
		}
		<-allDone
	}

	// Cancel any detached background task goroutines cleanly (their DB rows stay running for next boot).
	h.bgMu.Lock()
	for _, bg := range h.bgTasks {
		bg.cancel()
	}
	h.bgMu.Unlock()

	return waitErr
}

func (h *Harness) isClosing() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closing
}

func (h *Harness) acquireTurnSlot(ctx context.Context) bool {
	select {
	case h.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *Harness) releaseTurnSlot() {
	<-h.sem
}

func (h *Harness) wakeInternal(actorID string, forceStart bool) {
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		return
	}
	if _, active := h.running[actorID]; active {
		h.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	at := &activeTurn{cancel: cancel, done: make(chan struct{})}
	h.running[actorID] = at
	h.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			h.mu.Lock()
			delete(h.running, actorID)
			close(at.done)
			h.mu.Unlock()
		}()
		h.runLoop(ctx, actorID, at, forceStart)
	}()
}

// --- Detached Async Task Execution ([HAR-020]) ---

func (h *Harness) stopDetachedTask(actorID, taskID string) bool {
	key := bgTaskKey(actorID, taskID)
	h.bgMu.Lock()
	bg := h.bgTasks[key]
	h.bgMu.Unlock()
	if bg == nil {
		return false
	}
	bg.stopped.Store(true)
	bg.delivered.Store(true) // suppress any duplicate completion <notice>
	bg.cancel()
	return true
}

func (h *Harness) runWaitableTask(
	turnCtx context.Context,
	actorID string,
	taskRec TaskRecord,
	waitDur time.Duration,
	work func(bgCtx context.Context) bgTaskOutcome,
) toolExecResult {
	bgCtx, bgCancel := context.WithCancel(context.Background())
	handle := &bgTaskHandle{cancel: bgCancel}
	key := bgTaskKey(actorID, taskRec.ID)

	h.bgMu.Lock()
	h.bgTasks[key] = handle
	h.bgMu.Unlock()

	var stateMu sync.Mutex
	detached := waitDur <= 0
	finished := false
	var finalOutcome bgTaskOutcome
	doneCh := make(chan struct{})

	go func() {
		defer func() {
			bgCancel()
			h.bgMu.Lock()
			if h.bgTasks[key] == handle {
				delete(h.bgTasks, key)
			}
			h.bgMu.Unlock()
		}()

		outcome := work(bgCtx)

		// If shutting down while task was cancelled, keep status=running so next boot recovers it as lost.
		if h.isClosing() && bgCtx.Err() != nil {
			stateMu.Lock()
			finalOutcome = outcome
			finished = true
			stateMu.Unlock()
			close(doneCh)
			return
		}
		if handle.stopped.Load() {
			if outcome.onPersisted != nil {
				outcome.onPersisted()
			}
			stateMu.Lock()
			finalOutcome = outcome
			finished = true
			stateMu.Unlock()
			close(doneCh)
			return
		}

		// Persist final task record.
		taskRec.Status = outcome.status
		taskRec.ResultJSON = outcome.resultJSON
		taskRec.Logs = outcome.logs
		taskRec.Error = outcome.errText
		taskRec.UpdatedAt = h.now().UnixMilli()
		_ = h.store.UpdateTask(context.Background(), taskRec)
		if outcome.onPersisted != nil {
			outcome.onPersisted()
		}

		stateMu.Lock()
		finalOutcome = outcome
		finished = true
		wasDetached := detached
		stateMu.Unlock()
		close(doneCh)

		// Only if caller already detached (or wait == 0), deliver exactly ONE <notice> and wake actor.
		if wasDetached && !handle.stopped.Load() && handle.delivered.CompareAndSwap(false, true) {
			noticeText := fmt.Sprintf("Background task %s (%s) finished (%s):\n%s", taskRec.ID, taskRec.Kind, taskRec.Status, outcome.text)
			_ = h.enqueueNotice(context.Background(), actorID, "", noticeText)
			h.Wake(actorID)
		}
	}()

	// wait == 0: detach immediately!
	if waitDur <= 0 {
		return toolExecResult{
			text: fmt.Sprintf("[%s] Running in background (still active; call stop({ id: %q }) to cancel).", taskRec.ID, taskRec.ID),
		}
	}

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	// A person's message, once the task has run for the floor, moves it to the background, so
	// that the model reads the message rather than waiting the task out ([HAR-020]).
	mail, unsubscribe := h.subscribeMail(actorID)
	defer unsubscribe()
	startedAt := time.UnixMilli(taskRec.CreatedAt)
	if taskRec.CreatedAt == 0 {
		startedAt = h.now()
	}
	var floor <-chan time.Time
	steer := func() {
		if floor != nil || !h.hasUserMail(actorID) {
			return
		}
		ft := time.NewTimer(max(0, h.opts.TaskFloor-h.now().Sub(startedAt)))
		floor = ft.C
	}
	steer()

	detach := func(text string) toolExecResult {
		stateMu.Lock()
		defer stateMu.Unlock()
		if finished {
			return toolExecResult{text: finalOutcome.text, isError: finalOutcome.isError, parts: finalOutcome.parts}
		}
		detached = true
		return toolExecResult{text: text}
	}

	for {
		select {
		case <-doneCh:
			stateMu.Lock()
			out := finalOutcome
			stateMu.Unlock()
			return toolExecResult{text: out.text, isError: out.isError, parts: out.parts}
		case <-mail:
			steer()
			continue
		case <-floor:
			ran := h.now().Sub(startedAt).Round(time.Millisecond)
			return detach(fmt.Sprintf("[%s] Moved to the background after %s, for a new message (still active; call stop({ id: %q }) to cancel).", taskRec.ID, ran, taskRec.ID))
		case <-timer.C:
			return detach(fmt.Sprintf("[%s] Still running in background after %s (still active; call stop({ id: %q }) to cancel).", taskRec.ID, waitDur.Round(time.Millisecond), taskRec.ID))
		case <-turnCtx.Done():
			return detach(fmt.Sprintf("[%s] Turn interrupted while task continues in background.", taskRec.ID))
		}
	}
}

// subscribeMail hears of mail for the actor, until the returned func is called.
func (h *Harness) subscribeMail(actorID string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mailMu.Lock()
	subs := h.mailSubs[actorID]
	if subs == nil {
		subs = make(map[chan struct{}]struct{})
		h.mailSubs[actorID] = subs
	}
	subs[ch] = struct{}{}
	h.mailMu.Unlock()
	return ch, func() {
		h.mailMu.Lock()
		delete(subs, ch)
		if len(h.mailSubs[actorID]) == 0 {
			delete(h.mailSubs, actorID)
		}
		h.mailMu.Unlock()
	}
}

// mailArrived tells those waiting on the actor's tasks that it has mail.
func (h *Harness) mailArrived(actorID string) {
	h.mailMu.Lock()
	defer h.mailMu.Unlock()
	for ch := range h.mailSubs[actorID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// hasUserMail is whether the actor has a message waiting that a person, or its parent, sent: not
// a notice.
func (h *Harness) hasUserMail(actorID string) bool {
	cursor := ""
	for {
		inputs, next, err := h.store.ListActorInputs(context.Background(), actorID, true, 100, cursor)
		if err != nil {
			return false
		}
		for _, in := range inputs {
			if in.Type != "notice" {
				return true
			}
		}
		if next == nil || *next == "" {
			return false
		}
		cursor = *next
	}
}

// --- Auto & Reactive Context-Window Compaction ([HAR-021]) ---

// compactAtFor is, for a provider that compacts inside, the size past which it is to compact
// the conversation it keeps: the actor's threshold.
func compactAtFor(prov ModelProvider, threshold int) int {
	if prov.Spec().Capabilities.Compaction != protocol.CompactionInside {
		return 0
	}
	return threshold
}

// --- Multimodal ContentPart Persistence & Hydration ([HAR-022]) ---

func (h *Harness) parseContentParts(ctx context.Context, actorID string, raw json.RawMessage) (string, []protocol.ContentPart) {
	var parts []protocol.ContentPart
	if err := json.Unmarshal(raw, &parts); err == nil && len(parts) > 0 && parts[0].Type != "" {
		var textLines []string
		stored := make([]protocol.ContentPart, 0, len(parts))
		for _, p := range parts {
			switch p.Type {
			case "text":
				textLines = append(textLines, p.Text)
				stored = append(stored, protocol.ContentPart{Type: "text", Text: p.Text})
			case "image", "file":
				cp := protocol.ContentPart{
					Type:      p.Type,
					Blob:      p.Blob,
					MediaType: p.MediaType,
					Filename:  p.Filename,
					URL:       p.URL,
				}
				if cp.Blob == "" && p.Data != "" && h.actors != nil {
					if rawBytes, err := base64.StdEncoding.DecodeString(p.Data); err == nil && len(rawBytes) > 0 {
						if digest, err := h.actors.PutActorBlob(ctx, actorID, cp.MediaType, rawBytes); err == nil {
							cp.Blob = digest
						}
					}
				}
				stored = append(stored, cp)
				label := cp.Filename
				if label == "" {
					label = cp.MediaType
				}
				textLines = append(textLines, fmt.Sprintf("[%s: %s blob=%s]", cp.Type, label, cp.Blob))
			}
		}
		return strings.Join(textLines, "\n"), stored
	}
	return formatContentJSON(raw), nil
}

func (h *Harness) hydratePartsForProvider(ctx context.Context, parts []protocol.ContentPart, target ModelProvider, model string) []protocol.ContentPart {
	if len(parts) == 0 {
		return nil
	}
	out := make([]protocol.ContentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			out = append(out, p)
		case "image":
			if !modelTakes(target, model, "image") {
				out = append(out, protocol.ContentPart{
					Type: "text",
					Text: fmt.Sprintf("[image %s omitted: %s does not support images]", p.Filename, model),
				})
				continue
			}
			hydrated := p
			if hydrated.Data == "" && hydrated.Blob != "" && h.blobs != nil {
				if raw, err := h.blobs.Get(ctx, hydrated.Blob); err == nil {
					hydrated.Data = base64.StdEncoding.EncodeToString(raw)
				}
			}
			out = append(out, hydrated)
		case "file":
			if !modelTakes(target, model, "file") {
				out = append(out, protocol.ContentPart{
					Type: "text",
					Text: fmt.Sprintf("[file %s omitted: %s does not support files]", p.Filename, model),
				})
				continue
			}
			hydrated := p
			if hydrated.Data == "" && hydrated.Blob != "" && h.blobs != nil {
				if raw, err := h.blobs.Get(ctx, hydrated.Blob); err == nil {
					hydrated.Data = base64.StdEncoding.EncodeToString(raw)
				}
			}
			out = append(out, hydrated)
		}
	}
	return out
}

// --- Reasoning-Binding Prompt Fingerprint ([HAR-023]) ---

// computePromptFingerprint names what a call sends besides its conversation: the
// instructions, the offered tools, and the provider's own web search when it is asked for. The
// same for the same ones, and another when anything of them differs.
func computePromptFingerprint(systemPrompt string, tools []ToolSpec, webSearch bool) string {
	payload, _ := json.Marshal(struct {
		System    string     `json:"system"`
		Tools     []ToolSpec `json:"tools"`
		WebSearch bool       `json:"webSearch,omitempty"`
	}{
		System:    systemPrompt,
		Tools:     tools,
		WebSearch: webSearch,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:16])
}

// modelTakes says whether a provider's model takes a kind of input ("image" or "file"): the
// provider has to, and the model too, as the catalog says. A model the catalog does not list, or
// lists with nothing it takes, is taken to take what its provider does.
func modelTakes(prov ModelProvider, model, kind string) bool {
	spec := prov.Spec()
	switch kind {
	case "image":
		if !spec.Capabilities.Images {
			return false
		}
	case "file":
		if !spec.Capabilities.Files {
			return false
		}
	default:
		return kind == "text"
	}
	for _, m := range spec.Models {
		if m.ID == model && len(m.Input) > 0 {
			return slices.Contains(m.Input, kind)
		}
	}
	return true
}
