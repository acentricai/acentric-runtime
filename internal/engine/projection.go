package engine

// Projecting an actor's stored conversation into what its provider and account can be sent
// ([HAR-014], [HAR-023]). Stored messages are never changed.
//
// When every message and the compaction in use belong to the actor's provider and account,
// the conversation is sent as it was stored, each answer with its reasoning, except answers
// before the reasoning watermark. When the actor has switched providers or accounts, foreign
// answers are read and encoded again (text and tool calls, no reasoning), a native compaction
// that cannot be sent is turned into a portable summary or passed over, and tool call IDs that
// some provider would refuse are given new ones.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// messagePage is how many stored messages are read at once.
const messagePage = 1000

// historyView is the conversation as the actor's next call sends it.
type historyView struct {
	entries []sentEntry
	// mixed: the view holds answers of another provider, or passed over a compaction it could
	// not send, so its size is estimated rather than taken from a provider's count.
	mixed bool
	// latestAtSeq is where the newest compaction was made, whether the view uses it or not.
	latestAtSeq       int64
	hasLatest         bool
	hasNewSinceLatest bool
	nextSeq           int64
}

// size is how large the conversation is, in tokens: what the provider counted for its newest
// answer since the newest compaction, and an estimate of what came after it. A view that is
// mixed is estimated whole as well, and the larger is taken.
func (v historyView) size() int {
	reported, after := 0, -1
	for i := len(v.entries) - 1; i >= 0; i-- {
		e := v.entries[i]
		if e.item.Role != itemAssistant || e.seq == 0 || (v.hasLatest && e.seq <= v.latestAtSeq) {
			continue
		}
		var am protocol.AssistantMessage
		if json.Unmarshal(e.item.Data, &am) == nil && am.Tokens > 0 {
			reported, after = am.Tokens, i
		}
		break
	}
	if after < 0 {
		return estimateEntries(v.entries)
	}
	total := reported + estimateEntries(v.entries[after+1:])
	if v.mixed {
		total = max(total, estimateEntries(v.entries))
	}
	return total
}

// listMessagesAfter reads every stored message after afterSeq, oldest first.
func (h *Harness) listMessagesAfter(ctx context.Context, actorID string, afterSeq int64) ([]protocol.ConversationEntry, error) {
	var out []protocol.ConversationEntry
	for {
		page, next, err := h.store.ListMessages(ctx, actorID, afterSeq, 0, true, messagePage)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if next == nil || len(page) == 0 {
			return out, nil
		}
		afterSeq = page[len(page)-1].Seq
	}
}

// nextSeqOf is the place the actor's next stored message gets.
func (h *Harness) nextSeqOf(ctx context.Context, actorID string) (int64, error) {
	last, _, err := h.store.ListMessages(ctx, actorID, 0, 0, false, 1)
	if err != nil {
		return 0, err
	}
	if len(last) == 0 {
		return 1, nil
	}
	return last[0].Seq + 1, nil
}

// decodeReplacement reads what a compaction stored in place of the older part. A record from
// before replacements were stored as conversation items holds one written summary.
func decodeReplacement(raw []json.RawMessage) (items []storedItem, legacy bool) {
	for _, r := range raw {
		var item struct {
			Role string          `json:"role"`
			Data json.RawMessage `json:"data"`
			Text string          `json:"text"`
		}
		if json.Unmarshal(r, &item) != nil {
			continue
		}
		if len(item.Data) == 0 {
			legacy = true
			data, _ := json.Marshal(map[string]string{"text": item.Text})
			items = append(items, storedItem{Role: itemSummary, Data: data})
			continue
		}
		items = append(items, storedItem{Role: item.Role, Data: item.Data})
	}
	return items, legacy
}

func encodeReplacement(items []storedItem) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		raw, _ := json.Marshal(item)
		out = append(out, raw)
	}
	return out
}

// compactionOrigin is the provider that wrote a native compaction: as recorded, or else the
// provider of the answer it holds.
func compactionOrigin(c CompactionRecord, items []storedItem) string {
	if c.Provider != "" {
		return c.Provider
	}
	for _, item := range items {
		if item.Role == itemAssistant {
			var am protocol.AssistantMessage
			if json.Unmarshal(item.Data, &am) == nil {
				return am.Provider
			}
		}
	}
	return ""
}

// selectCompaction picks the newest compaction that can be sent to (provider, account):
//   - a written summary always can;
//   - a native one ("older" or "all") from the same provider and account is sent as it is;
//   - an "older" one from another provider or account is sent as a portable summary when its
//     block can be read;
//   - an "all" one from another is opaque, and is passed over for an earlier one, or for the
//     whole conversation when there is none.
func selectCompaction(comps []CompactionRecord, provider, account string, summaryFn func(protocol.AssistantMessage) (string, bool)) (items []storedItem, keepFromSeq int64, adapted bool) {
	skipped := false
	for _, c := range comps {
		items, legacy := decodeReplacement(c.Replacement)
		kind := c.Kind
		if legacy {
			kind = protocol.CompactionSummary
		}
		if kind == protocol.CompactionSummary {
			// If a summary compaction carries an opaque provider-native compaction item in its
			// lead (from an earlier CompactionAll), bind it to the originating provider/account.
			if hasOpaqueAssistant(items, summaryFn) {
				origin := compactionOrigin(c, items)
				if !((origin == "" || origin == provider) && (c.Account == "" || c.Account == account)) {
					skipped = true
					continue
				}
			}
			return items, c.KeepFromSeq, skipped
		}
		origin := compactionOrigin(c, items)
		if (origin == "" || origin == provider) && (c.Account == "" || c.Account == account) {
			return items, c.KeepFromSeq, skipped
		}
		if kind == protocol.CompactionOlder {
			for _, item := range items {
				if item.Role != itemAssistant {
					continue
				}
				var am protocol.AssistantMessage
				if json.Unmarshal(item.Data, &am) != nil {
					continue
				}
				if text, ok := summaryFn(am); ok {
					return []storedItem{summaryItem(text)}, c.KeepFromSeq, true
				}
			}
		}
		skipped = true
	}
	return nil, 1, skipped
}

// projectHistory is the actor's conversation as target, on account and model, is sent it.
// Its own answers stored before reasoningFrom are sent without their reasoning.
func (h *Harness) projectHistory(ctx context.Context, actorID string, target providers.ModelProvider, account, model string, reasoningFrom int64) (historyView, error) {
	var view historyView
	comps, err := h.store.ListCompactions(ctx, actorID)
	if err != nil && !errors.Is(err, kit.ErrNotFound) {
		return view, err
	}
	if len(comps) > 0 {
		view.hasLatest, view.latestAtSeq = true, comps[0].AtSeq
	}
	replacement, keepFromSeq, adapted := selectCompaction(comps, target.Describe().ID, account, h.registry.SummaryOf)
	stored, err := h.listMessagesAfter(ctx, actorID, keepFromSeq-1)
	if err != nil {
		return view, err
	}
	if len(stored) > 0 {
		view.nextSeq = stored[len(stored)-1].Seq + 1
	} else if view.nextSeq, err = h.nextSeqOf(ctx, actorID); err != nil {
		return view, err
	}

	if !view.hasLatest {
		view.hasNewSinceLatest = len(stored) > 0
	} else {
		for _, e := range stored {
			if e.LeftOut || e.Seq <= view.latestAtSeq {
				continue
			}
			// Ignore the single post-compaction <notice> appended immediately at latestAtSeq+1.
			if e.Seq == view.latestAtSeq+1 && e.Role == itemNotice {
				continue
			}
			view.hasNewSinceLatest = true
			break
		}
	}

	p := projector{h: h, ctx: ctx, actorID: actorID, target: target, model: model, reasoningFrom: reasoningFrom,
		idMap: map[string]string{}, foreignCalls: map[string]bool{}, keptCalls: map[string]bool{}}
	for _, item := range replacement {
		p.add(0, item)
	}
	for _, e := range stored {
		// Kept, and never sent to the model again: a turn it declined ([HAR-029]).
		if e.LeftOut {
			continue
		}
		p.add(e.Seq, storedItem{Role: e.Role, Data: e.Data})
	}
	view.entries = p.entries
	view.mixed = adapted || p.foreign
	return view, nil
}

func hasOpaqueAssistant(items []storedItem, summaryFn func(protocol.AssistantMessage) (string, bool)) bool {
	for _, item := range items {
		if item.Role != itemAssistant {
			continue
		}
		var am protocol.AssistantMessage
		if json.Unmarshal(item.Data, &am) != nil {
			continue
		}
		if _, ok := summaryFn(am); !ok {
			return true
		}
	}
	return false
}

type projector struct {
	h             *Harness
	ctx           context.Context
	actorID       string
	target        providers.ModelProvider
	model         string
	reasoningFrom int64

	videoBytes   int64
	entries      []sentEntry
	foreign      bool
	idMap        map[string]string
	nextMappedID int
	foreignCalls map[string]bool
	keptCalls    map[string]bool
}

func (p *projector) push(seq int64, item storedItem, msg providers.ConversationMessage) {
	p.entries = append(p.entries, sentEntry{seq: seq, item: item, msg: msg})
}

// sendableCallID is a tool call ID every provider takes. Another is sent as a new one.
var sendableCallID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (p *projector) mapCallID(id string) string {
	if sendableCallID.MatchString(id) {
		return id
	}
	if mapped, ok := p.idMap[id]; ok {
		return mapped
	}
	for {
		p.nextMappedID++
		mapped := fmt.Sprintf("tc_%d", p.nextMappedID)
		if !p.keptCalls[mapped] {
			p.idMap[id] = mapped
			return mapped
		}
	}
}

func (p *projector) add(seq int64, item storedItem) {
	switch item.Role {
	case itemInput, itemNotice:
		var m struct {
			Text  string                 `json:"text"`
			Parts []protocol.ContentPart `json:"parts,omitempty"`
		}
		_ = json.Unmarshal(item.Data, &m)
		p.push(seq, item, providers.ConversationMessage{Role: "user", Text: m.Text, Parts: p.h.hydratePartsForProvider(p.ctx, p.actorID, m.Parts, p.target, p.model)})
	case itemSummary:
		var m struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(item.Data, &m)
		p.push(seq, item, providers.ConversationMessage{Role: "user", Text: m.Text})
	case itemNative:
		// Only the provider that wrote it is sent it: for another it says nothing.
		var m struct {
			Provider string         `json:"provider"`
			Message  map[string]any `json:"message"`
		}
		if json.Unmarshal(item.Data, &m) != nil || m.Provider != p.target.Describe().ID || m.Message == nil {
			return
		}
		p.push(seq, item, providers.ConversationMessage{Role: "native", Native: m.Message})
	case itemTool:
		var m struct {
			ToolCallID string                 `json:"toolCallId"`
			ToolName   string                 `json:"toolName"`
			Video      *protocol.VideoResult  `json:"video"`
			Text       string                 `json:"text"`
			IsError    bool                   `json:"isError"`
			Parts      []protocol.ContentPart `json:"parts,omitempty"`
		}
		_ = json.Unmarshal(item.Data, &m)
		id := m.ToolCallID
		if p.foreignCalls[id] {
			if mapped := p.idMap[id]; mapped != "" {
				id = mapped
			}
		}
		// Never emit an orphaned tool_result whose assistant tool_use was dropped or not kept.
		if id != "" && !p.keptCalls[id] {
			return
		}
		if m.Video != nil {
			if !modelTakes(p.target, p.model, protocol.InputVideo) {
				return
			}
			p.hydrateVideo(m.Video)
		}
		p.push(seq, item, providers.ConversationMessage{
			Video:      m.Video,
			Role:       "tool",
			ToolCallID: id,
			ToolName:   m.ToolName,
			Text:       m.Text,
			Parts:      p.h.hydratePartsForProvider(p.ctx, p.actorID, m.Parts, p.target, p.model),
			IsError:    m.IsError,
		})
	case itemAssistant:
		var am protocol.AssistantMessage
		if json.Unmarshal(item.Data, &am) != nil {
			return
		}
		targetID := p.target.Describe().ID
		if am.Provider == "" || am.Provider == targetID {
			if seq > 0 && seq < p.reasoningFrom {
				am = p.target.WithoutReasoning(am)
			}
			for _, c := range p.target.Read(am).ToolCalls {
				p.keptCalls[c.ID] = true
			}
			p.push(seq, item, providers.ConversationMessage{Role: "assistant", Assistant: &am})
			return
		}
		p.foreign = true
		// A foreign compaction block that can be read is sent as a portable summary.
		if text, ok := p.h.registry.SummaryOf(am); ok {
			summary := summaryItem(text)
			var m struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(summary.Data, &m)
			p.push(seq, summary, providers.ConversationMessage{Role: "user", Text: m.Text})
			return
		}
		source, ok := p.h.registry.Get(am.Provider)
		if !ok {
			return
		}
		view := source.Read(am)
		view.Reasoning = ""
		view.ToolCalls = slices.DeleteFunc(view.ToolCalls, func(call protocol.ToolCall) bool { return call.NativeVideo })
		for i, c := range view.ToolCalls {
			p.foreignCalls[c.ID] = true
			view.ToolCalls[i].ID = p.mapCallID(c.ID)
		}
		encoded := p.target.Encode(view, p.model)
		if len(encoded.Content) == 0 {
			return
		}
		for _, c := range view.ToolCalls {
			p.keptCalls[c.ID] = true
		}
		p.push(seq, item, providers.ConversationMessage{Role: "assistant", Assistant: &encoded})
	}
}
