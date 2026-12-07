package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	defaultMaxConcurrentTurns = 32
	defaultTaskWait           = 30 * time.Second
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
// 1. Interrupted cascading aborts (actor_stopping),
// 2. Orphaned running detached bash/code tasks (marked lost + single wake notice),
// 3. Every unfinished actor (status == working, pending inputs, or pending owed tool calls).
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

	select {
	case <-doneCh:
		stateMu.Lock()
		out := finalOutcome
		stateMu.Unlock()
		return toolExecResult{text: out.text, isError: out.isError, parts: out.parts}
	case <-timer.C:
		stateMu.Lock()
		if finished {
			out := finalOutcome
			stateMu.Unlock()
			return toolExecResult{text: out.text, isError: out.isError, parts: out.parts}
		}
		detached = true
		stateMu.Unlock()
		return toolExecResult{
			text: fmt.Sprintf("[%s] Still running in background after %s (still active; call stop({ id: %q }) to cancel).", taskRec.ID, waitDur.Round(time.Millisecond), taskRec.ID),
		}
	case <-turnCtx.Done():
		stateMu.Lock()
		if finished {
			out := finalOutcome
			stateMu.Unlock()
			return toolExecResult{text: out.text, isError: out.isError, parts: out.parts}
		}
		detached = true
		stateMu.Unlock()
		return toolExecResult{
			text: fmt.Sprintf("[%s] Turn interrupted while task continues in background.", taskRec.ID),
		}
	}
}

// --- Auto & Reactive Context-Window Compaction ([HAR-021]) ---

func modelCompactionConfig(dep *DeploymentRecord, prov ModelProvider, modelID string) (threshold int, retain int) {
	ctxWindow := defaultContextWindow
	if prov != nil {
		for _, m := range prov.Spec().Models {
			if m.ID == modelID && m.ContextWindow > 0 {
				ctxWindow = m.ContextWindow
				break
			}
		}
	}
	threshold = int(float64(ctxWindow) * defaultCompactionShare)
	retain = defaultRetainRecentTokens

	if dep != nil && prov != nil {
		provID := prov.Spec().ID
		for _, p := range dep.Definition.Providers {
			if p.ID == provID && p.Compaction != nil {
				if mc, ok := p.Compaction[modelID]; ok {
					if mc.ThresholdTokens != nil && *mc.ThresholdTokens > 0 {
						threshold = *mc.ThresholdTokens
					}
					if mc.RetainRecentTokens != nil && *mc.RetainRecentTokens >= 0 {
						retain = *mc.RetainRecentTokens
					}
				}
				break
			}
		}
	}
	return threshold, retain
}

func estimateEntryTokens(e protocol.ConversationEntry) int {
	tokens := (len(e.Data) + 3) / 4
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}

func estimateHistoryTokens(entries []protocol.ConversationEntry) int {
	total := 0
	for _, e := range entries {
		total += estimateEntryTokens(e)
	}
	return total
}

func (h *Harness) compactActorInternal(ctx context.Context, actor *ActorRecord, prov ModelProvider, retainTokens int) (*CompactionRecord, error) {
	var afterSeq int64
	if prev, err := h.store.LatestCompaction(ctx, actor.ID); err == nil {
		afterSeq = prev.KeepFromSeq - 1
	}
	msgs, _, err := h.store.ListMessages(ctx, actor.ID, afterSeq, 0, true, 1000)
	if err != nil || len(msgs) == 0 {
		return nil, err
	}

	// Determine split point: keep recent messages up to retainTokens (unless retainTokens <= 0, which compacts all).
	splitIdx := len(msgs)
	if retainTokens > 0 && len(msgs) > 1 {
		kept := 0
		splitIdx = len(msgs)
		for i := len(msgs) - 1; i >= 1; i-- {
			t := estimateEntryTokens(msgs[i])
			if kept+t > retainTokens && splitIdx < len(msgs) {
				break
			}
			kept += t
			splitIdx = i
		}
		if splitIdx <= 0 {
			splitIdx = 1
		}
	}

	older := msgs[:splitIdx]
	if len(older) == 0 {
		return nil, nil
	}
	atSeq := older[len(older)-1].Seq
	keepFromSeq := atSeq + 1

	compKind := protocol.CompactionSummary
	if prov != nil {
		compKind = prov.Spec().Capabilities.Compaction
	}
	summaryText := fmt.Sprintf("Compacted %d conversation entries (up to seq %d).", len(older), atSeq)
	if prov != nil {
		if rc, err := h.resolveActorProviderCredential(ctx, actor); err == nil {
			start := h.now()
			res, genErr := prov.Generate(ctx, GenerateRequest{
				Credential:   rc.Secret,
				BaseURL:      rc.BaseURL,
				Model:        actor.Model.ID,
				SystemPrompt: "Summarize the conversation concisely, preserving key facts, decisions, and pending work.",
				Messages:     h.projectMessagesForProvider(ctx, actor.ID, older, prov, ""),
				Reasoning:    protocol.ReasoningLow,
			})
			h.recordModelUsage(context.Background(), actor, rc, "compaction", res, genErr, h.now().Sub(start).Milliseconds())
			if genErr == nil {
				view := prov.Read(res.Message)
				if strings.TrimSpace(view.Text) != "" {
					summaryText = view.Text
				}
			}
		}
	}

	replEntry, _ := json.Marshal(map[string]any{
		"role": "user",
		"text": "<compaction_summary>\n" + summaryText + "\n</compaction_summary>",
	})
	idHex, _ := randomHex(13)
	rec := CompactionRecord{
		ID:          "cmp_" + idHex,
		ActorID:     actor.ID,
		AtSeq:       atSeq,
		Kind:        compKind,
		Replacement: []json.RawMessage{replEntry},
		KeepFromSeq: keepFromSeq,
		CreatedAt:   h.now().UnixMilli(),
	}
	if err := h.store.CreateCompaction(ctx, rec); err != nil {
		return nil, err
	}

	notice := h.buildPostCompactionNotice(ctx, actor)
	noticeJSON, _ := json.Marshal(map[string]any{"text": notice})
	_, _ = h.actors.AppendMessage(ctx, actor.ID, "notice", noticeJSON)
	return &rec, nil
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

func (h *Harness) hydratePartsForProvider(ctx context.Context, parts []protocol.ContentPart, target ModelProvider) []protocol.ContentPart {
	if len(parts) == 0 {
		return nil
	}
	caps := target.Spec().Capabilities
	out := make([]protocol.ContentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			out = append(out, p)
		case "image":
			if !caps.Images {
				out = append(out, protocol.ContentPart{
					Type: "text",
					Text: fmt.Sprintf("[image %s omitted: provider %s does not support images]", p.Filename, target.Spec().ID),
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
			if !caps.Files {
				out = append(out, protocol.ContentPart{
					Type: "text",
					Text: fmt.Sprintf("[file %s omitted: provider %s does not support files]", p.Filename, target.Spec().ID),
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

func computePromptFingerprint(systemPrompt string, tools []ToolSpec) string {
	payload, _ := json.Marshal(struct {
		System string     `json:"system"`
		Tools  []ToolSpec `json:"tools"`
	}{
		System: systemPrompt,
		Tools:  tools,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:16])
}
