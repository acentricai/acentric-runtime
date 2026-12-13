package engine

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

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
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
	done      chan struct{}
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
		if actor, gErr := h.store.GetActor(ctx, t.ActorID); gErr != nil || actor.Status == protocol.ActorArchived {
			continue
		}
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
		// connection (machines/daemon.md).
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

	// Cancel any detached background task goroutines cleanly (their DB rows stay running for next boot)
	// and wait briefly for them to unwind so they don't touch closed stores.
	h.bgMu.Lock()
	bgs := make([]*bgTaskHandle, 0, len(h.bgTasks))
	for _, bg := range h.bgTasks {
		bgs = append(bgs, bg)
		bg.cancel()
	}
	h.bgMu.Unlock()

	if len(bgs) > 0 {
		bgDone := make(chan struct{})
		go func() {
			for _, bg := range bgs {
				if bg.done != nil {
					<-bg.done
				}
			}
			close(bgDone)
		}()
		drainTimer := time.NewTimer(2 * time.Second)
		select {
		case <-bgDone:
		case <-drainTimer.C:
		}
		drainTimer.Stop()
	}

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
	if at, active := h.running[actorID]; active {
		// Record rewake so driveTurnRunner loops if the active runner is about to exit.
		at.rewake = true
		if forceStart {
			at.forceRewake = true
		}
		h.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	at := &activeTurn{cancel: cancel, done: make(chan struct{})}
	h.running[actorID] = at
	h.mu.Unlock()

	go h.driveTurnRunner(ctx, cancel, actorID, at, forceStart)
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
	handle := &bgTaskHandle{cancel: bgCancel, done: make(chan struct{})}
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
			close(handle.done)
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

		// Persist final task record (re-checking stopped right before writing to avoid overwriting TaskStopped).
		if !handle.stopped.Load() {
			taskRec.Status = outcome.status
			taskRec.ResultJSON = outcome.resultJSON
			taskRec.Logs = outcome.logs
			taskRec.Error = outcome.errText
			taskRec.UpdatedAt = h.now().UnixMilli()
			_ = h.store.UpdateTask(context.Background(), taskRec)
		}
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
		if wasDetached && !h.isClosing() && !handle.stopped.Load() && handle.delivered.CompareAndSwap(false, true) {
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
	var floorTimer *time.Timer
	defer func() {
		if floorTimer != nil {
			floorTimer.Stop()
		}
	}()
	var floor <-chan time.Time
	steer := func() {
		if floor != nil || !h.hasUserMail(actorID) {
			return
		}
		floorTimer = time.NewTimer(max(0, h.opts.TaskFloor-h.now().Sub(startedAt)))
		floor = floorTimer.C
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
			if h.isClosing() {
				// During graceful shutdown, keep pending tool call owed for recovery rather than detaching a notice.
				return toolExecResult{text: fmt.Sprintf("[%s] Engine shutting down.", taskRec.ID), isError: true}
			}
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
func compactAtFor(prov providers.ModelProvider, threshold int) int {
	if prov.Describe().Compaction.Mode != protocol.CompactionInside {
		return 0
	}
	return threshold
}

// --- Multimodal ContentPart Persistence & Hydration ([HAR-022]) ---

type incomingMediaSource struct {
	SampleRate int    `json:"sampleRate,omitempty"`
	Type       string `json:"type"`
	URL        string `json:"url,omitempty"`
	MediaType  string `json:"mediaType,omitempty"`
	Data       string `json:"data,omitempty"`
	Digest     string `json:"digest,omitempty"`
}

type incomingContentPart struct {
	protocol.ContentPart
	Source *incomingMediaSource `json:"source,omitempty"`
}

// storeRecording accepts flat bundle parts and the SDK's nested source. Persist only
// the link and playback metadata. Never fall back to showing base64 as text.
func (h *Harness) storeRecording(ctx context.Context, actorID string, rp incomingContentPart) (protocol.ContentPart, error) {
	p := rp.ContentPart
	if src := rp.Source; src != nil {
		if p.Data != "" || p.Blob != "" || p.MediaType != "" || p.SampleRate != 0 || src.URL != "" {
			return protocol.ContentPart{}, fmt.Errorf("expected a single recording source")
		}
		p.MediaType, p.SampleRate = src.MediaType, src.SampleRate
		switch {
		case src.Type == "base64" && src.Digest == "":
			p.Data = src.Data
		case src.Type == "blob" && src.Data == "":
			p.Blob = src.Digest
		default:
			return protocol.ContentPart{}, fmt.Errorf("recording requires base64 data or an actor blob")
		}
	}
	if p.URL != "" || (p.Blob == "") == (p.Data == "") {
		return protocol.ContentPart{}, fmt.Errorf("recording requires exactly one of base64 data or an actor blob")
	}
	validate, decode := kit.ValidateAudio, kit.DecodeAudio
	if p.Type == "video" {
		validate, decode = kit.ValidateVideo, kit.DecodeVideo
	}
	if p.Blob != "" {
		if h.blobs == nil || !h.actorOwnsBlob(ctx, actorID, p.Blob) {
			return protocol.ContentPart{}, fmt.Errorf("recording blob unavailable")
		}
		raw, err := h.blobs.Get(ctx, p.Blob)
		if err != nil {
			return protocol.ContentPart{}, fmt.Errorf("recording blob unavailable")
		}
		if err := validate(p.MediaType, p.SampleRate, len(raw)); err != nil {
			return protocol.ContentPart{}, err
		}
	} else {
		raw, err := decode(p.MediaType, p.SampleRate, p.Data)
		if err != nil {
			return protocol.ContentPart{}, err
		}
		p.Blob, err = h.actors.PutActorBlob(ctx, actorID, p.MediaType, raw)
		if err != nil {
			return protocol.ContentPart{}, fmt.Errorf("could not store recording: %w", kit.ErrUnavailable)
		}
	}
	return protocol.ContentPart{Type: p.Type, Blob: p.Blob, MediaType: p.MediaType, SampleRate: p.SampleRate, Filename: p.Filename}, nil
}

func (h *Harness) parseContentParts(ctx context.Context, actorID string, raw json.RawMessage) (string, []protocol.ContentPart, error) {
	var rawParts []incomingContentPart
	if err := json.Unmarshal(raw, &rawParts); err == nil && len(rawParts) > 0 && isValidIncomingContentParts(rawParts) {
		var textLines []string
		stored := make([]protocol.ContentPart, 0, len(rawParts))
		for _, rp := range rawParts {
			p := rp.ContentPart
			if p.Type == "audio" || p.Type == "video" {
				clip, err := h.storeRecording(ctx, actorID, rp)
				if err != nil {
					return "", nil, err
				}
				stored = append(stored, clip)
				textLines = append(textLines, fmt.Sprintf("[%s: %s blob=%s]", clip.Type, clip.MediaType, clip.Blob))
				continue
			}
			// Unpack SDK MediaSource ({ type: 'image'|'file', source: { type: 'base64'|'url'|'blob', ... } }).
			if rp.Source != nil {
				switch rp.Source.Type {
				case "base64":
					if p.MediaType == "" {
						p.MediaType = rp.Source.MediaType
					}
					if p.Data == "" {
						p.Data = rp.Source.Data
					}
				case "url":
					if p.URL == "" {
						p.URL = rp.Source.URL
					}
					if p.MediaType == "" {
						p.MediaType = rp.Source.MediaType
					}
				case "blob":
					if p.Blob == "" {
						p.Blob = rp.Source.Digest
					}
					if p.MediaType == "" {
						p.MediaType = rp.Source.MediaType
					}
				}
			}
			switch p.Type {
			case "text":
				textLines = append(textLines, p.Text)
				stored = append(stored, protocol.ContentPart{Type: "text", Text: p.Text})
			case "image", "file":
				blobDigest := ""
				if p.Blob != "" && h.store != nil {
					// Only permit digests explicitly linked to this actor (prevents cross-actor/bundle exfiltration).
					if _, linked, err := h.store.HasActorBlob(ctx, actorID, p.Blob); err == nil && linked {
						blobDigest = p.Blob
					}
				}
				cp := protocol.ContentPart{
					Type:      p.Type,
					Blob:      blobDigest,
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
		return strings.Join(textLines, "\n"), stored, nil
	}
	// Even if a malformed field prevented decoding the part, a recording array
	// must never become a plain JSON message containing the recording.
	for _, p := range rawParts {
		if p.Type == "audio" || p.Type == "video" {
			return "", nil, fmt.Errorf("malformed recording content")
		}
	}
	return formatContentJSON(raw), nil, nil
}

func isValidIncomingContentParts(parts []incomingContentPart) bool {
	for _, p := range parts {
		switch p.Type {
		case "text", "image", "file", "audio", "video":
		default:
			return false
		}
	}
	return true
}

func (h *Harness) hydratePartsForProvider(ctx context.Context, actorID string, parts []protocol.ContentPart, target providers.ModelProvider, model string) []protocol.ContentPart {
	if len(parts) == 0 {
		return nil
	}
	out := make([]protocol.ContentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			out = append(out, p)
		case "image", "file", "audio", "video":
			if !modelTakes(target, model, protocol.InputKind(p.Type)) {
				kind := p.Type + "s"
				if p.Type == "audio" || p.Type == "video" {
					kind = p.Type
				}
				out = append(out, protocol.ContentPart{Type: "text", Text: fmt.Sprintf("[%s omitted: %s does not support %s]", strings.TrimSpace(p.Type+" "+p.Filename), model, kind)})
				continue
			}
			// A video is a reference. Only a requested segment is ever hydrated.
			if p.Type == "video" {
				if p.Blob == "" || !h.actorOwnsBlob(ctx, actorID, p.Blob) {
					p = protocol.ContentPart{Type: "text", Text: "[video omitted: blob unavailable]"}
				}
				out = append(out, p)
				continue
			}
			if p.Data == "" && p.Blob != "" && h.blobs != nil && h.actorOwnsBlob(ctx, actorID, p.Blob) {
				if raw, err := h.blobs.Get(ctx, p.Blob); err == nil {
					p.Data = base64.StdEncoding.EncodeToString(raw)
				}
			}
			if p.Type == "audio" && p.Data == "" {
				p = protocol.ContentPart{Type: "text", Text: "[audio omitted: blob unavailable]"}
			}
			out = append(out, p)
		}
	}
	return out
}

func (h *Harness) actorOwnsBlob(ctx context.Context, actorID, digest string) bool {
	if h.store == nil || actorID == "" {
		return false
	}
	_, linked, err := h.store.HasActorBlob(ctx, actorID, digest)
	return err == nil && linked
}

// --- Reasoning-Binding Prompt Fingerprint ([HAR-023]) ---

// computePromptFingerprint names what a call sends besides its conversation: the
// instructions, offered functions, native tools and reasoning mode. The
// same for the same ones, and another when anything of them differs.
func computePromptFingerprint(systemPrompt string, tools []providers.ToolSpec, webSearch, video bool, mode protocol.ReasoningMode) string {
	payload, _ := json.Marshal(struct {
		System    string                 `json:"system"`
		Tools     []providers.ToolSpec   `json:"tools"`
		WebSearch bool                   `json:"webSearch,omitempty"`
		Video     bool                   `json:"video,omitempty"`
		Mode      protocol.ReasoningMode `json:"reasoningMode,omitempty"`
	}{
		System:    systemPrompt,
		Tools:     tools,
		WebSearch: webSearch,
		Video:     video,
		Mode:      mode,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:16])
}

// modelTakes says whether a provider's model takes a kind of input. Every model takes text.
func modelTakes(prov providers.ModelProvider, model string, kind protocol.InputKind) bool {
	if kind == protocol.InputText {
		return true
	}
	m, ok := prov.Describe().Model(model)
	return ok && m.Takes(kind)
}
