package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// stepContext is what one model call of an actor is made with ([HAR-023]).
type stepContext struct {
	turn         *ActorTurnRecord
	rc           resolvedCredential
	systemPrompt string
	// tools is what the model may call now. sendTools is the call's own tools: tools, or those
	// its calls go on being sent with where its model takes a change of tools in its
	// conversation (toolsInPlace), and allowed then names the only ones it may call, when not
	// nil.
	tools        []providers.ToolSpec
	sendTools    []providers.ToolSpec
	allowed      []string
	toolsInPlace providers.ToolsChanger
	webSearch    bool
	// model is what the actor's model is declared to do.
	model protocol.ProviderModel
	// reasoning is what is stored once the call is answered: the provider, account and prompt
	// fingerprint it was made with, and the watermark it sent reasoning from.
	reasoning       ReasoningRecord
	storedReasoning *ReasoningRecord
	view            historyView
}

func (st *stepContext) reasoningChanged() bool {
	return st.storedReasoning == nil || *st.storedReasoning != st.reasoning
}

// prepareStep resolves what the actor's next call is sent: its instructions and tools, and its
// conversation, with reasoning left out of every stored answer the model would no longer take
// it from. That is every answer before the watermark, which moves to the end of the
// conversation when the instructions or tools changed on a model whose reasoning is bound to
// what came before it, when its account changed on such a model, and when the conversation
// has been with another provider.
func (h *Harness) prepareStep(ctx context.Context, actor *ActorRecord, dep *agents.DeploymentRecord, prov providers.ModelProvider) (*stepContext, error) {
	rc, err := h.resolveActorProviderCredential(ctx, actor)
	if err != nil {
		return nil, err
	}
	desc := prov.Describe()
	model, ok := desc.Model(actor.Model.ID)
	if !ok {
		return nil, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: fmt.Sprintf("%s is no longer one of %s's models", actor.Model.ID, desc.Name)}
	}
	st := &stepContext{
		rc:           rc,
		systemPrompt: h.buildSystemPrompt(actor, dep, prov),
		tools:        h.buildOfferedTools(dep, prov, actor),
		webSearch:    dep.Definition.WebSearch && desc.WebSearch,
		model:        model,
	}
	state, persisted, err := h.loadReasoning(ctx, actor.ID)
	if err != nil {
		return nil, err
	}
	if persisted {
		saved := state
		st.storedReasoning = &saved
	}
	// Where the model takes a change of tools in its conversation, its calls go on being sent
	// with the tools they were sent with, as long as nothing else they are bound to changed.
	// Native video availability changes the set of tools bound to reasoning.
	st.view, err = h.projectHistory(ctx, actor.ID, prov, rc.AccountID, actor.Model.ID, state.ReasoningFrom)
	if err != nil {
		return nil, err
	}
	video := model.Takes(protocol.InputVideo) && providers.HasVideo(messagesOf(st.view.entries))
	st.sendTools = st.tools
	if changer, ok := prov.(providers.ToolsChanger); ok && st.model.Reasoning.ToolsInPlace {
		st.toolsInPlace = changer
		var sent []providers.ToolSpec
		if state.Provider == desc.ID && state.Tools != "" && json.Unmarshal([]byte(state.Tools), &sent) == nil &&
			computePromptFingerprint(st.systemPrompt, sent, st.webSearch, video, actor.Model.ReasoningMode) == state.Fingerprint {
			st.sendTools = sent
		}
	}
	fingerprint := computePromptFingerprint(st.systemPrompt, st.sendTools, st.webSearch, video, actor.Model.ReasoningMode)
	nextSeq := st.view.nextSeq
	from := state.ReasoningFrom
	if state.Provider != "" && state.Provider != desc.ID {
		from = nextSeq
	} else {
		if st.bindsPrompt() && state.Fingerprint != "" && state.Fingerprint != fingerprint {
			from = nextSeq
		}
		if st.model.Binds(protocol.BindsAccount) && state.Account != "" && rc.AccountID != "" && state.Account != rc.AccountID {
			from = nextSeq
		}
	}
	st.reasoning = ReasoningRecord{
		ActorID:       actor.ID,
		Provider:      desc.ID,
		Account:       rc.AccountID,
		Fingerprint:   fingerprint,
		ReasoningFrom: max(from, state.ReasoningFrom),
	}
	// Where its level was changed in its conversation, the call's own stays what it was until
	// a compaction or a switch of provider ([HAR-033]).
	if actor.Model.ReasoningMode == "" {
		st.reasoning.Sent = state.Sent
	}
	if st.toolsInPlace != nil {
		sent, err := json.Marshal(st.sendTools)
		if err != nil {
			return nil, err
		}
		st.reasoning.Tools = string(sent)
	}
	if st.reasoning.ReasoningFrom != state.ReasoningFrom {
		if err := h.reproject(ctx, actor, prov, st); err != nil {
			return nil, err
		}
	} else if st.toolsInPlace != nil {
		if err := h.changeToolsInPlace(ctx, actor, prov, st); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// bindsPrompt says whether the model's reasoning is bound to what a call sends besides its
// conversation: its instructions, its tools or its web search, which the fingerprint names.
func (st *stepContext) bindsPrompt() bool {
	return st.model.Binds(protocol.BindsInstructions) || st.model.Binds(protocol.BindsTools) || st.model.Binds(protocol.BindsWebSearch)
}

// level is the reasoning level the step's calls are sent with: the one they were sent with
// before the actor's level was changed by a message in its conversation, or its own.
func (st *stepContext) level(actor *ActorRecord) protocol.Reasoning {
	if st.reasoning.Sent != "" {
		return st.reasoning.Sent
	}
	return actor.Model.Reasoning
}

// reproject builds the step's conversation again, after its watermark moved or the
// conversation was compacted.
func (h *Harness) reproject(ctx context.Context, actor *ActorRecord, prov providers.ModelProvider, st *stepContext) error {
	view, err := h.projectHistory(ctx, actor.ID, prov, st.rc.AccountID, actor.Model.ID, st.reasoning.ReasoningFrom)
	if err != nil {
		return err
	}
	st.view = view
	if st.toolsInPlace != nil {
		return h.changeToolsInPlace(ctx, actor, prov, st)
	}
	return nil
}

// changeToolsInPlace gives the model, in its conversation, the tools it may call now that it
// was not given: the call's own tools and those its conversation added are what it has. Those
// of them it may no longer call are left out of what the call allows.
func (h *Harness) changeToolsInPlace(ctx context.Context, actor *ActorRecord, prov providers.ModelProvider, st *stepContext) error {
	providerID := prov.Describe().ID
	given := map[string]string{}
	give := func(tools []providers.ToolSpec) {
		for _, t := range tools {
			def, _ := json.Marshal(t)
			given[t.Name] = string(def)
		}
	}
	give(st.sendTools)
	for _, e := range st.view.entries {
		if e.item.Role != itemNative {
			continue
		}
		var m struct {
			Provider string               `json:"provider"`
			Tools    []providers.ToolSpec `json:"tools"`
		}
		if json.Unmarshal(e.item.Data, &m) == nil && m.Provider == providerID {
			give(m.Tools)
		}
	}
	var added []providers.ToolSpec
	for _, t := range st.tools {
		if def, _ := json.Marshal(t); given[t.Name] != string(def) {
			added = append(added, t)
		}
	}
	if len(added) > 0 {
		data, err := json.Marshal(map[string]any{
			"provider": providerID,
			"message":  st.toolsInPlace.ToolsChange(actor.Model.ID, added),
			"tools":    added,
		})
		if err != nil {
			return err
		}
		if _, err := h.actors.AppendMessage(ctx, actor.ID, itemNative, data); err != nil {
			return err
		}
		give(added)
		view, err := h.projectHistory(ctx, actor.ID, prov, st.rc.AccountID, actor.Model.ID, st.reasoning.ReasoningFrom)
		if err != nil {
			return err
		}
		st.view = view
	}
	st.allowed = nil
	if len(given) != len(st.tools) {
		st.allowed = make([]string, 0, len(st.tools))
		for _, t := range st.tools {
			st.allowed = append(st.allowed, t.Name)
		}
	}
	return nil
}

// loadReasoning is the actor's stored reasoning record. An actor from before the record was
// kept takes the provider and fingerprint of its newest answer.
func (h *Harness) loadReasoning(ctx context.Context, actorID string) (ReasoningRecord, bool, error) {
	rec, err := h.store.GetActorReasoning(ctx, actorID)
	if err == nil {
		return *rec, true, nil
	}
	if !errors.Is(err, kit.ErrNotFound) {
		return ReasoningRecord{}, false, err
	}
	state := ReasoningRecord{ActorID: actorID}
	var before int64
	for {
		page, next, err := h.store.ListMessages(ctx, actorID, 0, before, false, 200)
		if err != nil {
			return ReasoningRecord{}, false, err
		}
		for _, e := range page {
			if e.Role != itemAssistant {
				continue
			}
			var am protocol.AssistantMessage
			if json.Unmarshal(e.Data, &am) == nil {
				state.Provider, state.Fingerprint = am.Provider, am.PromptFingerprint
				return state, false, nil
			}
		}
		if next == nil || len(page) == 0 {
			return state, false, nil
		}
		before = page[len(page)-1].Seq
	}
}

// compactWhenDue compacts the conversation before a call once it has grown past the model's
// threshold ([HAR-021]). A provider that compacts inside keeps what it sends small itself.
func (h *Harness) compactWhenDue(ctx context.Context, actor *ActorRecord, dep *agents.DeploymentRecord, prov providers.ModelProvider, st *stepContext) error {
	if prov.Describe().Compaction.Mode == protocol.CompactionInside {
		return nil
	}
	threshold, _, _ := compactionNumbers(dep, prov, actor.Model.ID)
	if st.view.size() < threshold {
		return nil
	}
	rec, err := h.compactNow(ctx, actor, dep, prov, st)
	if err != nil {
		return fmt.Errorf("the conversation could not be compacted: %w", err)
	}
	if rec == nil {
		return nil
	}
	return h.afterCompaction(ctx, actor, prov, st)
}

// afterCompaction brings a step up to date with a compaction just stored.
func (h *Harness) afterCompaction(ctx context.Context, actor *ActorRecord, prov providers.ModelProvider, st *stepContext) error {
	if state, err := h.store.GetActorReasoning(ctx, actor.ID); err == nil {
		st.reasoning.ReasoningFrom = max(st.reasoning.ReasoningFrom, state.ReasoningFrom)
	}
	return h.reproject(ctx, actor, prov, st)
}

// compactNow compacts the conversation ([HAR-021], [HAR-027]): by the actor's provider where
// it has a compaction of its own, by a summary its model writes where it has none or the
// provider's came back with nothing. Nil when there was nothing to compact. Nothing is stored
// unless all of it is: a compaction that fails leaves the conversation as it was.
func (h *Harness) compactNow(ctx context.Context, actor *ActorRecord, dep *agents.DeploymentRecord, prov providers.ModelProvider, st *stepContext) (*CompactionRecord, error) {
	compaction := prov.Describe().Compaction
	if compaction.Mode == protocol.CompactionInside {
		return nil, nil
	}
	view := st.view
	// Nothing was said since the last one, but the line it left: there is nothing new to compact.
	if view.hasLatest && !view.hasNewSinceLatest {
		return nil, nil
	}
	_, reserve, window := compactionNumbers(dep, prov, actor.Model.ID)
	maxChars := max(1000, (window-reserve)*3)

	// A conversation projected from another provider can be larger than the model's window
	// (after passing over a compaction it could not send): it is folded in window-sized chunks,
	// so that its early part is summarized and not left out. A conversation of the provider's
	// own is compacted by the provider where it can, so that its reasoning is kept.
	if view.mixed && estimateEntries(view.entries) > window {
		if chunked := planChunkedSummary(view.entries, reserve, view.nextSeq, prov, maxChars); chunked != nil {
			rolling, has := chunked.split.previous, chunked.split.hasPrevious
			for _, chunk := range chunked.chunks {
				res, err := h.askCompaction(ctx, actor, prov, st, summaryRequest(summaryPrompt(chunk, rolling, has)))
				if err != nil {
					return nil, err
				}
				summary, err := readSummary(res, prov)
				if err != nil {
					return nil, err
				}
				rolling, has = summary, true
			}
			return h.storeCompaction(ctx, actor, prov, st, protocol.CompactionSummary, chunked.finish(rolling), chunked.split.keepFromSeq)
		}
	}

	written := func(chars int) *compactionPlan {
		return planSummary(view.entries, reserve, view.nextSeq, prov, chars)
	}
	var plan *compactionPlan
	if compactor, ok := prov.(providers.NativeCompactor); ok {
		switch compaction.Mode {
		case protocol.CompactionOlder:
			plan = planOlder(view.entries, reserve, view.nextSeq, compactor, compaction.KeptAtTurnChange)
		case protocol.CompactionAll:
			plan = planAll(view.entries, reserve, view.nextSeq, compactor)
		}
	}
	// A provider's own compaction that can cut nowhere is still one a summary may make.
	if plan == nil {
		plan = written(0)
	}
	if plan == nil {
		return nil, nil
	}
	for tries := 1; ; tries++ {
		var req providers.GenerateRequest
		if plan.byProvider {
			// The actor's own call, with its instructions and its tools, that asks to compact.
			req = providers.GenerateRequest{
				SessionID:    actor.ID,
				SystemPrompt: st.systemPrompt,
				Messages:     plan.messages,
				Tools:        st.sendTools,
				AllowedTools: st.allowed,
				WebSearch:    st.webSearch,
				Compact:      true,
			}
		} else {
			req = summaryRequest(plan.messages[0].Text)
		}
		res, err := h.askCompaction(ctx, actor, prov, st, req)
		if err == nil {
			items, keepFromSeq, ferr := plan.finish(res)
			if ferr == nil {
				return h.storeCompaction(ctx, actor, prov, st, plan.kind, items, keepFromSeq)
			}
			err = ferr
		}
		if ctx.Err() != nil {
			return nil, err
		}
		var none *noSummaryError
		var pErr *providers.ProviderError
		tooLong := errors.As(err, &pErr) && pErr.Kind == protocol.FailureContextLength
		if !errors.As(err, &none) && !tooLong {
			return nil, err
		}
		if tries >= maxCompactionTries {
			return nil, err
		}
		// The provider's own came back with nothing, or the conversation is too long to be read
		// whole: a summary is written, of as much of its end as fits.
		less := plan.kind == protocol.CompactionSummary || tooLong
		chars := 0
		if less {
			maxChars /= 2
			chars = maxChars
		}
		next := written(chars)
		if next == nil {
			return nil, err
		}
		plan = next
	}
}

// summaryRequest asks the actor's model for a written summary: its own instructions, and no tools.
func summaryRequest(prompt string) providers.GenerateRequest {
	return providers.GenerateRequest{
		SystemPrompt: summaryInstructions,
		Messages:     []providers.ConversationMessage{{Role: "user", Text: prompt}},
	}
}

// askCompaction makes one call of the model for a compaction, on the actor's account and model,
// tried again as any call is, and records it as a call of kind "compaction".
func (h *Harness) askCompaction(ctx context.Context, actor *ActorRecord, prov providers.ModelProvider, st *stepContext, req providers.GenerateRequest) (providers.GenerateResult, error) {
	req.Credential = st.rc.Secret
	req.BaseURL = st.rc.BaseURL
	req.Model = actor.Model.ID
	req.Reasoning = st.level(actor)
	if st.turn != nil {
		req.DeadlineMs = st.turn.DeadlineMs
	}
	// Only native compaction continues the conversation. A standalone summary
	// still observes the local cutoff, but cannot open a new reasoning window.
	if req.Compact {
		req.ReasoningMode = actor.Model.ReasoningMode
	}
	start := h.now()
	res, err := h.generateWithRetry(ctx, prov, req)
	h.recordModelUsage(context.Background(), actor, st.rc, "compaction", res, err, h.now().Sub(start).Milliseconds())
	if res.StopReason == providers.StopDeadline {
		return res, deadlineError()
	}
	if err == nil && st.turn != nil && st.turn.tightenDeadline(res.DeadlineMs) {
		err = h.store.PutActorTurn(context.Background(), *st.turn)
	}
	return res, err
}

// storeCompaction keeps a compaction, says again what is still going on (the model no longer
// has where each was started), and, after a summary the provider did not write on a model
// whose reasoning is bound to what came before it, moves the watermark past the turns that
// were there before it: the provider would refuse their reasoning.
func (h *Harness) storeCompaction(ctx context.Context, actor *ActorRecord, prov providers.ModelProvider, st *stepContext, kind protocol.CompactionMode, items []storedItem, keepFromSeq int64) (*CompactionRecord, error) {
	idHex, err := kit.RandomHex(13)
	if err != nil {
		return nil, err
	}
	items = retainVideoReferences(st.view.entries, items, keepFromSeq)
	// Manual compaction can hide a completed turn's final answer inside the
	// replacement. Persist its boundary once, before the notice and new input.
	// Automatic compactions and retries must keep the existing deadline.
	betweenTurns := st.turn == nil && actor.LastTurn != nil && actor.LastTurn.End == "ok"
	if betweenTurns && kind == protocol.CompactionAll && actor.Model.ReasoningMode == protocol.ReasoningPersistent {
		if starter, ok := prov.(providers.PersistentTurnStarter); ok {
			data, err := json.Marshal(map[string]any{"provider": prov.Describe().ID, "message": starter.PersistentTurnUpdate()})
			if err != nil {
				return nil, err
			}
			items = append(items, storedItem{Role: itemNative, Data: data})
		}
	}
	rec := CompactionRecord{
		ID:          "cmp_" + idHex,
		ActorID:     actor.ID,
		AtSeq:       st.view.nextSeq - 1,
		Kind:        kind,
		Replacement: encodeReplacement(items),
		KeepFromSeq: keepFromSeq,
		CreatedAt:   h.now().UnixMilli(),
		Provider:    prov.Describe().ID,
		Account:     st.rc.AccountID,
	}
	if err := h.store.CreateCompaction(ctx, rec); err != nil {
		return nil, err
	}
	// Once the compaction is stored, finish appending its notice and updating reasoning state
	// with context.Background() so cancellation cannot leave the compaction half-recorded.
	notice, _ := json.Marshal(map[string]any{"text": h.buildPostCompactionNotice(context.Background(), actor)})
	if _, err := h.actors.AppendMessage(context.Background(), actor.ID, itemNotice, notice); err != nil {
		return nil, err
	}
	// The conversation starts anew: its calls are sent with the actor's own level again
	// ([HAR-033]).
	state := st.reasoning
	state.Sent = ""
	if kind == protocol.CompactionSummary && len(st.model.Reasoning.BoundTo) > 0 {
		next, err := h.nextSeqOf(context.Background(), actor.ID)
		if err != nil {
			return nil, err
		}
		state.ReasoningFrom = max(state.ReasoningFrom, next)
	}
	if err := h.store.PutActorReasoning(context.Background(), state); err != nil {
		return nil, err
	}
	st.reasoning = state
	return &rec, nil
}
