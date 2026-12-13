package engine

// Compaction plans ([HAR-021], [HAR-027]): what a conversation is replaced with, for the model,
// once it has grown long. Nothing is taken out of the conversation itself: a compaction is a
// record of what the model is sent in place of the older part, and from which message the
// conversation is sent as it is.
//
// The actor's provider says how:
//
//	older    The provider writes the summary itself, on request, and returns one signed block.
//	         The block is sent first from then on, and the recent turns follow it as they were.
//	         Only a summary the provider wrote lets those turns keep their reasoning.
//	all      The provider compacts all it is sent, and returns one opaque item, which carries
//	         what the model knew, its reasoning included. The recent messages of the user are
//	         kept before it.
//	summary  The actor's own model is asked to write a summary, as text. For a provider with
//	         no compaction of its own, and for when a provider's comes back with nothing.
//	inside   The provider keeps a conversation of its own and compacts it itself.
//
// This file plans a compaction and reads its answer. Making the call, and storing what comes
// of it, is the harness's.

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

const (
	// maxCompactionTries is how many times a compaction is asked for, with a summary of less
	// each time it is refused, before it is given up.
	maxCompactionTries = 3
	// mediaTokens estimates a media part when its duration or dimensions are unknown.
	mediaTokens = 1000
	// summaryToolResultChars is how much of a tool's result the summarizer is shown.
	summaryToolResultChars = 2000
)

// Stored roles of the conversation, and the one a written summary is kept as.
const (
	itemInput     = "input"
	itemNotice    = "notice"
	itemTool      = "tool"
	itemAssistant = "assistant"
	itemSummary   = "summary"
	// itemNative is a message of a provider's own, `{ provider, message }`, such as one that
	// changes the reasoning level from where it is on ([HAR-033]).
	itemNative = "native"
)

// storedItem is one message of the conversation as it is stored: an entry of the actor's log,
// or one a compaction put in place of the older part.
type storedItem struct {
	Role string          `json:"role"`
	Data json.RawMessage `json:"data"`
}

// sentEntry is one message of the conversation as the model is sent it. seq is 0 for one a
// compaction put there.
type sentEntry struct {
	seq  int64
	item storedItem
	msg  providers.ConversationMessage
}

const summaryInstructions = `You are a context summarization assistant. Your task is to read a conversation between a user and an AI assistant, then produce a structured summary following the exact format specified.

Do NOT continue the conversation. Do NOT respond to any questions in the conversation. ONLY output the structured summary.`

const summaryFormat = `## Goal
[What is the user trying to accomplish? Can be multiple items if the session covers different tasks.]

## Constraints & Preferences
- [Any constraints, preferences, or requirements mentioned by user]
- [Or "(none)" if none were mentioned]

## Progress
### Done
- [x] [Completed tasks/changes]

### In Progress
- [ ] [Current work]

### Blocked
- [Issues preventing progress, if any]

## Key Decisions
- **[Decision]**: [Brief rationale]

## Next Steps
1. [Ordered list of what should happen next]

## Critical Context
- [Any data, examples, or references needed to continue]
- [Or "(none)" if not applicable]

Keep each section concise. Preserve exact file paths, function names, and error messages.`

const summaryFirstPrompt = `The messages above are a conversation to summarize. Create a structured context checkpoint summary that another LLM will use to continue the work.

Use this EXACT format:

` + summaryFormat

const summaryUpdatePrompt = `The messages above are NEW conversation messages to incorporate into the existing summary provided in <previous-summary> tags.

Update the existing structured summary with new information. RULES:
- PRESERVE all existing information from the previous summary
- ADD new progress, decisions, and context from the new messages
- UPDATE the Progress section: move items from "In Progress" to "Done" when completed
- UPDATE "Next Steps" based on what was accomplished
- PRESERVE exact file paths, function names, and error messages
- If something is no longer relevant, you may remove it

Use this EXACT format:

` + summaryFormat

const (
	summaryPrefix = "The conversation history before this point was compacted into the following summary:\n\n<summary>\n"
	summarySuffix = "\n</summary>"
)

// noSummaryError says a compaction was answered with nothing to stand for the conversation.
// The conversation is as it was.
type noSummaryError struct{ reason string }

func (e *noSummaryError) Error() string { return e.reason }

// compactionPlan is a compaction that can be asked for: what the model is sent, and how its
// answer is read.
type compactionPlan struct {
	kind     protocol.CompactionMode
	messages []providers.ConversationMessage
	// byProvider: the actor's own step, with its instructions and tools, asks the provider to
	// compact. Otherwise a call with summaryInstructions and no tools asks for text.
	byProvider bool
	// finish gives what stands for the older part once the model has answered, and where the
	// conversation follows it as it is. A *noSummaryError when the answer holds none.
	finish func(res providers.GenerateResult) ([]storedItem, int64, error)
}

// estimateMessageTokens is a message's size, roughly: four characters a token.
func estimateMessageTokens(m providers.ConversationMessage) int {
	if m.Role == "assistant" {
		if m.Assistant != nil {
			raw, _ := json.Marshal(m.Assistant.Content)
			return ceilDiv(len(raw), 4)
		}
		return ceilDiv(len(m.Text), 4)
	}
	if m.Role == "native" && m.Native != nil {
		raw, _ := json.Marshal(m.Native)
		return ceilDiv(len(raw), 4)
	}
	if v := m.Video; v != nil && (len(v.Frames) > 0 || v.Audio != nil) {
		tokens := len(v.Frames) * mediaTokens
		if v.Audio != nil {
			tokens += ceilDiv(max(0, len(v.Audio.Data)-44), 4800)
		}
		return tokens
	}
	if len(m.Parts) == 0 {
		return ceilDiv(len(m.Text), 4)
	}
	tokens := 0
	for _, p := range m.Parts {
		if p.Type == "text" {
			tokens += ceilDiv(len(p.Text), 4)
		} else if p.Type == "audio" && p.MediaType == "audio/pcm" && p.SampleRate > 0 && p.Data != "" {
			// Mono 16-bit PCM occupies 10 context tokens per second.
			size := len(strings.TrimRight(p.Data, "=")) * 3 / 4
			tokens += ceilDiv(size*5, p.SampleRate)
		} else {
			tokens += mediaTokens
		}
	}
	return tokens
}

func estimateEntries(entries []sentEntry) int {
	total := 0
	for _, e := range entries {
		total += estimateMessageTokens(e.msg)
	}
	return total
}

func ceilDiv(n, d int) int { return (n + d - 1) / d }

// summaryText wraps a summary as the message that stands for the older part.
func summaryItem(summary string) storedItem {
	data, _ := json.Marshal(map[string]string{"text": summaryPrefix + summary + summarySuffix})
	return storedItem{Role: itemSummary, Data: data}
}

// summaryIn is the summary an entry holds, if it is one a compaction left: a written one, or a
// provider's block its provider says can be read.
func summaryIn(e sentEntry, reader providers.ModelProvider) (string, bool) {
	switch e.item.Role {
	case itemSummary:
		text := e.msg.Text
		if len(text) >= len(summaryPrefix)+len(summarySuffix) && strings.HasPrefix(text, summaryPrefix) && strings.HasSuffix(text, summarySuffix) {
			return text[len(summaryPrefix) : len(text)-len(summarySuffix)], true
		}
		return text, true
	case itemAssistant:
		if e.msg.Assistant != nil {
			return providers.SummaryOf(reader, *e.msg.Assistant)
		}
	}
	return "", false
}

// seqOf is where the kept part starts: its first stored message's place, or the one after the
// last when nothing is kept.
func seqOf(kept []sentEntry, nextSeq int64) int64 {
	for _, e := range kept {
		if e.seq > 0 {
			return e.seq
		}
	}
	return nextSeq
}

// --- A provider that compacts the older part ---

// cutsAt says whether the kept part can start at index at. Where the provider says so
// (turnChange), the message there and the one before it have to be one the model's and one
// not, or the provider joins the two. A tool's result is never where it starts: it belongs with
// its call. Nor does it start inside what an earlier compaction put there.
func cutsAt(entries []sentEntry, at int, turnChange bool) bool {
	if at <= 0 || at >= len(entries) {
		return false
	}
	first := entries[at]
	if first.seq == 0 {
		return false
	}
	// A provider's own message, such as a change of reasoning level, joins neither side.
	before := entries[at-1]
	for i := at - 1; i > 0 && before.msg.Role == "native"; i-- {
		before = entries[i-1]
	}
	if first.msg.Role != "user" && first.msg.Role != "assistant" {
		return false
	}
	if !turnChange {
		return true
	}
	return (first.msg.Role == "assistant") != (before.msg.Role == "assistant")
}

// olderCut is where the kept part starts. Walking back from the newest message, the first one
// that brings the kept part to reserve tokens is where to cut, or the nearest point after it
// where a cut can be made, or else the nearest before. False when all of it fits, or when it
// can be cut nowhere.
func olderCut(entries []sentEntry, reserve int, turnChange bool) (int, bool) {
	tokens := 0
	for index := len(entries) - 1; index >= 0; index-- {
		tokens += estimateMessageTokens(entries[index].msg)
		if tokens < reserve {
			continue
		}
		for at := max(index, 1); at < len(entries); at++ {
			if cutsAt(entries, at, turnChange) {
				return at, true
			}
		}
		for at := index - 1; at >= 1; at-- {
			if cutsAt(entries, at, turnChange) {
				return at, true
			}
		}
		return 0, false
	}
	return 0, false
}

// planOlder is a compaction by a provider that summarizes the older part: the recent turns are
// kept as they are, reasoning included. Nil when there is nothing to compact.
//
// For the reasoning of the kept turns to stay good, the kept part has to follow the older one
// directly and unchanged, starting where the model's turn and another's change over, and the
// instructions and tools have to be the same on this call as on the calls around it. It is the
// actor's own step that asks, so they are.
func planOlder(entries []sentEntry, reserve int, nextSeq int64, compactor providers.NativeCompactor, turnChange bool) *compactionPlan {
	cut, ok := olderCut(entries, reserve, turnChange)
	if !ok {
		return nil
	}
	older, kept := entries[:cut], entries[cut:]
	stored := false
	for _, e := range older {
		if e.seq > 0 {
			stored = true
			break
		}
	}
	// What an earlier compaction left, alone, holds nothing a new one would not.
	if !stored {
		return nil
	}
	return &compactionPlan{
		kind:       protocol.CompactionOlder,
		messages:   messagesOf(older),
		byProvider: true,
		finish: func(res providers.GenerateResult) ([]storedItem, int64, error) {
			// Of the answer only the block is kept, exactly as it came: it is signed.
			block, ok := compactor.Compacted(res.Message)
			if !ok {
				return nil, 0, &noSummaryError{fmt.Sprintf("the provider wrote no summary: the summarization ended with %s", stopOf(res))}
			}
			return []storedItem{assistantItem(block)}, seqOf(kept, nextSeq), nil
		},
	}
}

// --- A provider that compacts all it is sent ---

// recentUserItems are the newest messages of the user that fit in budget tokens, whole, in the
// order they were sent.
func recentUserItems(entries []sentEntry, budget int) []storedItem {
	var kept []storedItem
	left := budget
	for index := len(entries) - 1; index >= 0; index-- {
		e := entries[index]
		if e.item.Role != itemInput {
			continue
		}
		tokens := estimateMessageTokens(e.msg)
		if tokens > left {
			break
		}
		kept = append(kept, e.item)
		left -= tokens
	}
	slices.Reverse(kept)
	return kept
}

// planAll is a compaction by a provider that compacts all it is sent: the call that was about
// to be made, asking to compact instead of answer. Its one item stands for everything before
// it, so nothing of the conversation follows it as it was: what is kept is the user's recent
// messages, before the item.
func planAll(entries []sentEntry, reserve int, nextSeq int64, compactor providers.NativeCompactor) *compactionPlan {
	if len(entries) == 0 {
		return nil
	}
	return &compactionPlan{
		kind:       protocol.CompactionAll,
		messages:   messagesOf(entries),
		byProvider: true,
		finish: func(res providers.GenerateResult) ([]storedItem, int64, error) {
			item, ok := compactor.Compacted(res.Message)
			if !ok {
				return nil, 0, &noSummaryError{"the provider answered a compaction with nothing that stands for the conversation"}
			}
			return append(recentUserItems(entries, reserve), assistantItem(item)), nextSeq, nil
		},
	}
}

// --- A written summary ---

// serialize is the conversation as text for the summarizer. A model's reasoning is left out:
// what it said, what it called and what came back say what happened.
func serialize(entries []sentEntry, reader providers.ModelProvider) string {
	var parts []string
	for _, e := range entries {
		switch e.msg.Role {
		case "user":
			if text := messageText(e.msg); text != "" {
				who := "User"
				if e.item.Role == itemNotice {
					who = "System"
				}
				parts = append(parts, fmt.Sprintf("[%s]: %s", who, text))
			}
		case "assistant":
			if e.msg.Assistant == nil {
				if e.msg.Text != "" {
					parts = append(parts, "[Assistant]: "+e.msg.Text)
				}
				continue
			}
			view := reader.Read(*e.msg.Assistant)
			if view.Text != "" {
				parts = append(parts, "[Assistant]: "+view.Text)
			}
			if len(view.ToolCalls) > 0 {
				calls := make([]string, 0, len(view.ToolCalls))
				for _, c := range view.ToolCalls {
					args := strings.TrimSpace(string(c.Arguments))
					if args == "" {
						args = "{}"
					}
					calls = append(calls, fmt.Sprintf("%s(%s)", c.Name, args))
				}
				parts = append(parts, "[Assistant tool calls]: "+strings.Join(calls, "; "))
			}
		case "tool":
			text := messageText(e.msg)
			if text == "" {
				continue
			}
			if len(text) > summaryToolResultChars {
				head := truncateUTF8Head(text, summaryToolResultChars)
				text = fmt.Sprintf("%s\n\n[... %d more bytes truncated]", head, len(text)-len(head))
			}
			parts = append(parts, "[Tool result]: "+text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func messageText(m providers.ConversationMessage) string {
	if len(m.Parts) == 0 {
		return m.Text
	}
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		} else {
			b.WriteString("[" + p.Type + "]")
		}
	}
	return b.String()
}

// summaryCut is where the kept part of a written summary starts: the nearest message after
// reserve tokens that a conversation can go on from. A tool's result is never parted from its
// call. When all of it fits, nothing is cut.
func summaryCut(entries []sentEntry, reserve int) int {
	startsHere := func(e sentEntry) bool { return e.seq > 0 && e.msg.Role != "tool" }
	// A turn starts with what set the model to work: a message, or a line of the engine's own.
	startsTurn := func(e sentEntry) bool {
		return e.seq > 0 && (e.item.Role == itemInput || e.item.Role == itemNotice)
	}
	tokens := 0
	for index := len(entries) - 1; index >= 0; index-- {
		tokens += estimateMessageTokens(entries[index].msg)
		if tokens < reserve {
			continue
		}
		// Where a turn starts, so that the summary does not have what was asked and the kept
		// part what was answered. Inside a turn only when the turn is all that is recent.
		for at := index; at < len(entries); at++ {
			if startsTurn(entries[at]) {
				return at
			}
		}
		for at := index; at < len(entries); at++ {
			if startsHere(entries[at]) {
				return at
			}
		}
		// Nothing after it to start from, such as one large tool result: all of it is summarized.
		return len(entries)
	}
	return 0
}

// summarySplit is what a written summary is made of: an earlier summary to update, what an
// earlier compaction left that cannot be read (kept before the summary), the part to
// summarize, and where the kept part starts.
type summarySplit struct {
	previous    string
	hasPrevious bool
	lead        []storedItem
	earlier     string
	keepFromSeq int64
}

func splitForSummary(entries []sentEntry, reserve int, nextSeq int64, reader providers.ModelProvider) (summarySplit, bool) {
	var s summarySplit
	from := len(entries)
	for i, e := range entries {
		if e.seq > 0 {
			from = i
			break
		}
	}
	// Separate earlier replacement entries (seq == 0) into any prior summary to update vs.
	// unreadable lead items (e.g. an opaque provider compaction block) so repeated summaries
	// fold cleanly instead of accumulating unbounded summary entries in s.lead.
	for _, e := range entries[:from] {
		if prev, ok := summaryIn(e, reader); ok {
			s.previous, s.hasPrevious = prev, true
			continue
		}
		s.lead = append(s.lead, e.item)
	}
	body := entries[from:]
	cut := summaryCut(body, reserve)
	s.earlier = serialize(body[:cut], reader)
	if s.earlier == "" {
		return s, false
	}
	s.keepFromSeq = seqOf(body[cut:], nextSeq)
	return s, true
}

func summaryPrompt(conversation, previous string, hasPrevious bool) string {
	prompt := "<conversation>\n" + conversation + "\n</conversation>\n\n"
	if !hasPrevious {
		return prompt + summaryFirstPrompt
	}
	return prompt + "<previous-summary>\n" + previous + "\n</previous-summary>\n\n" + summaryUpdatePrompt
}

// planSummary is a compaction by a summary the actor's own model writes. A summary an earlier
// compaction left is updated, not summarized again. maxChars is how much of the older part the
// summarizer is shown, from its end: what is older than that is left out, for a conversation
// too long to be read whole. Nil when there is nothing to summarize.
func planSummary(entries []sentEntry, reserve int, nextSeq int64, reader providers.ModelProvider, maxChars int) *compactionPlan {
	s, ok := splitForSummary(entries, reserve, nextSeq, reader)
	if !ok {
		return nil
	}
	earlier := s.earlier
	if maxChars > 0 && len(earlier) > maxChars {
		earlier = "[... the oldest part of the conversation is left out: it was too long to read ...]\n\n" + truncateUTF8Tail(earlier, maxChars)
	}
	prompt := summaryPrompt(earlier, s.previous, s.hasPrevious)
	return &compactionPlan{
		kind:     protocol.CompactionSummary,
		messages: []providers.ConversationMessage{{Role: "user", Text: prompt}},
		finish: func(res providers.GenerateResult) ([]storedItem, int64, error) {
			summary, err := readSummary(res, reader)
			if err != nil {
				return nil, 0, err
			}
			return append(append([]storedItem{}, s.lead...), summaryItem(summary)), s.keepFromSeq, nil
		},
	}
}

// readSummary is the summary a summarizer's answer holds, when it wrote a whole one.
func readSummary(res providers.GenerateResult, reader providers.ModelProvider) (string, error) {
	switch res.StopReason {
	case "", providers.StopEnd:
	case providers.StopLength:
		return "", &noSummaryError{"the summarizer did not write a summary: it reached its output limit, so the summary is not whole"}
	default:
		return "", &noSummaryError{fmt.Sprintf("the summarizer did not write a summary: it ended with %s", res.StopReason)}
	}
	summary := strings.TrimSpace(reader.Read(res.Message).Text)
	if summary == "" {
		return "", &noSummaryError{"the summarizer answered with no text"}
	}
	return summary, nil
}

// chunkedSummary splits a serialized conversation too long for one call into chunks of at most
// maxChars, folded one after another into one summary: a conversation projected from another
// provider can be larger than the model's window, and its early part is summarized rather than
// left out. Nil when it fits in one call.
type chunkedSummary struct {
	split  summarySplit
	chunks []string
}

func planChunkedSummary(entries []sentEntry, reserve int, nextSeq int64, reader providers.ModelProvider, maxChars int) *chunkedSummary {
	s, ok := splitForSummary(entries, reserve, nextSeq, reader)
	if !ok || maxChars <= 0 || len(s.earlier) <= maxChars {
		return nil
	}
	chunks := chunkUTF8(s.earlier, maxChars)
	return &chunkedSummary{split: s, chunks: chunks}
}

func truncateUTF8Head(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		if maxBytes <= 0 {
			return ""
		}
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func truncateUTF8Tail(s string, maxBytes int) string {
	if len(s) <= maxBytes || maxBytes <= 0 {
		if maxBytes <= 0 {
			return ""
		}
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func chunkUTF8(s string, maxBytes int) []string {
	var chunks []string
	for at := 0; at < len(s); {
		end := min(at+maxBytes, len(s))
		if end < len(s) {
			for end > at && !utf8.RuneStart(s[end]) {
				end--
			}
			if end == at {
				_, size := utf8.DecodeRuneInString(s[at:])
				if size <= 0 {
					size = 1
				}
				end = min(at+size, len(s))
			}
		}
		chunks = append(chunks, s[at:end])
		at = end
	}
	return chunks
}

func (c *chunkedSummary) finish(summary string) []storedItem {
	return append(append([]storedItem{}, c.split.lead...), summaryItem(summary))
}

// --- Sizes ---

// compactionNumbers are the size a conversation may reach before it is compacted, how much of
// its end is kept as it is, and the model's window.
func compactionNumbers(dep *agents.DeploymentRecord, prov providers.ModelProvider, modelID string) (threshold, reserve, window int) {
	desc := prov.Describe()
	window = defaultContextWindow
	dearer := 0
	if m, ok := desc.Model(modelID); ok && m.ContextWindow > 0 {
		// What the model reads of its window, which can be less.
		window = m.InputLimit()
		dearer = desc.DearerAbove(m)
	}
	threshold = int(math.Floor(float64(window) * defaultCompactionShare))
	// Before the conversation reaches a size its every token costs more at, where there is one
	// and its calls are charged by the token.
	if dearer > 0 && dearer < threshold {
		threshold = dearer
	}
	reserve = defaultRetainRecentTokens
	if dep != nil {
		for _, p := range dep.Definition.Providers {
			if p.ID != desc.ID || p.Compaction == nil {
				continue
			}
			if mc, ok := p.Compaction[modelID]; ok {
				if mc.ThresholdTokens != nil && *mc.ThresholdTokens > 0 {
					threshold = *mc.ThresholdTokens
				}
				if mc.RetainRecentTokens != nil && *mc.RetainRecentTokens >= 0 {
					reserve = *mc.RetainRecentTokens
				}
			}
			break
		}
	}
	return threshold, reserve, window
}

func messagesOf(entries []sentEntry) []providers.ConversationMessage {
	out := make([]providers.ConversationMessage, len(entries))
	for i, e := range entries {
		out[i] = e.msg
	}
	return out
}

func assistantItem(am protocol.AssistantMessage) storedItem {
	am.PromptFingerprint = ""
	am.Tokens = 0
	data, _ := json.Marshal(am)
	return storedItem{Role: itemAssistant, Data: data}
}

func stopOf(res providers.GenerateResult) providers.StopReason {
	if res.StopReason == "" {
		return providers.StopEnd
	}
	return res.StopReason
}
