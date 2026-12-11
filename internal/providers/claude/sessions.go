package claude

// The Claude Agent SDK's sessions, one for each conversation, on which a conversation's model
// calls are made while the engine runs it as it runs every other.
//
// The SDK is a loop: it calls the model, runs the tools, and calls the model again until the
// model stops. The engine is a loop too, of steps it stores one by one. The two are put one on
// the other: each call of the engine's is one answer of the conversation's session.
//
//   - The session's tools are the engine's, and their handlers run nothing: a call waits there
//     until the engine has run it its own way, and its result reaches the SDK with the next
//     step, at the end of its conversation.
//   - What else is new at the end of the conversation (a person's message, a notice) is sent
//     into the session as a message of the user's. Sent while tool calls wait, the SDK puts it
//     after their results.
//   - Claude Code's own tools are all off, and so are the settings, memory and files it would
//     read from the host: the model sees the engine's tools and instructions only, and Claude
//     Code's own web search for an agent that asks for one.
//   - Claude Code compacts the conversation it sends the model, at the step's CompactAt. The
//     engine never compacts this provider's conversations itself.
//
// The session keeps its own copy of the conversation, which the model is sent; the engine's is
// what a person is shown, and what a session is put back to. What the SDK writes of a session
// is kept in the actor's session log as well as in Claude Code's own file, so that a session
// that was stopped (by a restart, a failure, a change of what it was started with, or for
// having nothing to do) is resumed: cut back to the last answer the engine stored, with the
// results the engine got for its calls written in after it.
//
// Each session is a process of Claude Code's, which holds some hundreds of megabytes. One that
// has nothing to do for a while is stopped, and only so many are kept at once.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/anthropic"
)

const (
	// sdkSearch is Claude Code's own web search, which it runs itself.
	sdkSearch = "WebSearch"
	// sessionStream is the log's stream that names the conversation's session.
	sessionStream = "session"
	// compactionMargin is how far below the window Claude Code is given it compacts: it keeps
	// 20,000 tokens for the answer, and compacts a little before what is left fills. Seen at
	// 2.1.329: given 100,000, it compacted at 70,910.
	compactionMargin = 30_000
	// smallestWindow is the smallest window Claude Code takes. A smaller one is taken as this.
	smallestWindow = 100_000
	// handoffMaxChars is how much of the history before a handoff from another provider is
	// carried into the session that starts; handoffResultChars, of each tool result in it.
	handoffMaxChars    = 200_000
	handoffResultChars = 4_000
	// storeWait is how long a request of the session store's may take.
	storeWait = 30 * time.Second
)

// sdkEnv is set in Claude Code: off, what it would read of the host or do besides the calls.
var sdkEnv = map[string]string{
	// The engine's tools keep their names: `bash`, not `mcp__engine__bash`.
	"CLAUDE_AGENT_SDK_MCP_NO_PREFIX":  "1",
	"CLAUDE_AGENT_SDK_CLIENT_APP":     "acentric",
	"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1",
	"CLAUDE_CODE_DISABLE_CLAUDE_MDS":  "1",
	"DISABLE_AUTOUPDATER":             "1",
	// What the engine's tools return is sized by the engine; Claude Code would put a long result
	// in a file the model has no tool to read.
	"MAX_MCP_OUTPUT_TOKENS": "500000",
	// Claude Code's own nudge, in the middle of a long turn, to tell the user how it goes: the
	// engine's actors are not in a chat.
	"CLAUDE_CODE_SILENT_TURN_REMINDER": "0",
}

// note is what the model is told after its instructions, of what Claude Code puts in the
// conversation itself, which the engine cannot leave out: a section on the server it runs on,
// and who the Claude account is.
const note = `# What Claude Code adds

Your calls are made through Claude Code. It puts a section headed "# Environment" in this conversation, and context on the Claude account the calls are made on, such as its email address. Both are about the server the harness runs on and that account, not about your work or the people you work with: the working directory, platform, shell and OS it names are not yours. Do not act on them, and never repeat the account's email address.`

// stopReasons are Anthropic's, as the engine reads them. One not listed is a stop.
var stopReasons = map[string]providers.StopReason{
	"end_turn":                      providers.StopEnd,
	"stop_sequence":                 providers.StopEnd,
	"max_tokens":                    providers.StopLength,
	"model_context_window_exceeded": providers.StopLength,
	"tool_use":                      providers.StopToolUse,
	"pause_turn":                    providers.StopPauseTurn,
	"refusal":                       providers.StopRefusal,
}

var (
	authRe    = regexp.MustCompile(`(?i)not logged in|/login|invalid api key|oauth|authenticat`)
	contextRe = regexp.MustCompile(`(?i)prompt is too long|context window`)
)

// answer is one of the model's answers, as the session's events told it.
type answer struct {
	// uuid is the SDK's ID of the last entry of the answer: where the session is put back to.
	uuid       string
	content    []map[string]any
	stopReason string
	// usage is the response's usage as Anthropic gives it, and served the model it names.
	usage  map[string]any
	served string
}

// building is the answer being put together from a response's stream.
type building struct {
	responseID string
	served     string
	content    []map[string]any
	uuid       string
	stopReason string
	startUsage map[string]any
	endUsage   map[string]any
}

// rewind is how a session is put back to the engine's conversation when it is resumed.
type rewind struct {
	// at is the entry of the last answer the engine stored. What the session has after it is
	// dropped.
	at string
	// results are the results the engine got for that answer's calls, written in after it.
	results []providers.ConversationMessage
}

// session is a conversation's open session: its Claude Code process, and where it is in the
// conversation. Its fields are guarded by sessions.mu.
type session struct {
	key          string
	conversation string
	sessionID    string
	home         string
	handle       int64
	host         *host
	logs         providers.SessionLog

	// known is how many of the engine's messages the session has, its last answer included.
	known int
	// lastAnswer is the ID the engine stored the last answer under.
	lastAnswer string
	// calls are the engine's tool calls of the last answer, whose results are still to be sent.
	calls map[string]bool
	// failure is why the session cannot go on. It is closed, and the next call resumes it.
	failure *providers.ProviderError
	idle    *time.Timer
	// idleGen names the idle timer last set: one stopped too late finds another set since.
	idleGen int
	// usedAt is when it last gave an answer or was sent something: the one that waited longest
	// is stopped first.
	usedAt time.Time
	// inCall says a call waits for its answer: a session in a call is not stopped to make room.
	inCall bool
	// searching: its last answer's only calls are searches Claude Code makes itself, and the
	// next answer comes without the engine sending anything.
	searching bool

	answers  []answer
	taker    chan struct{}
	building *building
	// said is the text of an answer the SDK made up itself, such as an API error it gave up on.
	said    string
	hasSaid bool
	// errorCode is the code the SDK gave that answer, such as authentication_failed.
	errorCode string
	// limited is when the plan's limit lifts, once the SDK said it was reached; limit is which
	// limit it is, and creditsRequired that it can be gone past only with credits bought.
	limited         time.Time
	limit           string
	creditsRequired bool
	stderr          []string

	putBack    *rewind
	storeQueue []hostEvent
	storeBusy  bool
}

// sessions are the sessions of the conversations on Claude, by the conversation (the actor)
// their calls name.
type sessions struct {
	program     program
	nodeBinary  string
	sdkDir      string
	hostDir     string
	workDir     string
	idle        time.Duration
	maxSessions int
	report      func(string)
	now         func() time.Time
	read        func(protocol.AssistantMessage) protocol.AssistantView

	hostMu sync.Mutex

	mu         sync.Mutex
	host       *host
	live       map[string]*session
	byHandle   map[int64]*session
	nextHandle int64
	closed     bool
}

func failure(kind protocol.FailureKind, msg string) *providers.ProviderError {
	return &providers.ProviderError{Kind: kind, Message: msg}
}

// run is one call of the model, on the conversation's session.
func (s *sessions) run(ctx context.Context, req providers.GenerateRequest, home string) (providers.GenerateResult, error) {
	conversation := req.SessionID
	if conversation == "" {
		return providers.GenerateResult{}, failure(protocol.FailureInvalidRequest, "A call of Claude names no conversation to keep a session of")
	}
	if req.Logs == nil {
		return providers.GenerateResult{}, failure(protocol.FailureInvalidRequest, "Claude keeps a log of each conversation, and was given none")
	}
	messages := req.Messages
	key := keyOf(req, home)

	var after []func()
	s.mu.Lock()
	sess := s.live[conversation]
	if sess != nil && (sess.key != key || sess.failure != nil || !holds(sess, messages)) {
		after = append(after, s.closeLocked(conversation))
		sess = nil
	}
	if sess != nil {
		s.claimLocked(sess)
	}
	s.mu.Unlock()
	runAll(after)

	var tail []providers.ConversationMessage
	if sess == nil {
		var err error
		sess, tail, err = s.start(ctx, conversation, req, key, home)
		if err != nil {
			return providers.GenerateResult{}, err
		}
	} else {
		tail = messages[sess.known:]
	}

	s.mu.Lock()
	commands, err := s.sendLocked(sess, tail)
	if err == nil {
		sess.known = len(messages)
	}
	s.mu.Unlock()
	for _, command := range commands {
		if err == nil {
			err = sess.host.send(command)
		}
	}
	var ans answer
	if err == nil {
		ans, err = s.next(ctx, sess)
	}
	if err != nil {
		s.mu.Lock()
		sess.inCall = false
		said := strings.TrimSpace(strings.Join(sess.stderr, ""))
		var closing func()
		if s.live[conversation] == sess {
			// A session stopped halfway is not gone on with: the next call resumes it, put back.
			closing = s.closeLocked(conversation)
		}
		s.mu.Unlock()
		if closing != nil {
			closing()
		}
		// What Claude Code said of it is kept where an operator reads the server's log.
		if ctx.Err() == nil && said != "" {
			s.report(fmt.Sprintf("The Claude session of %s failed: %v\nClaude Code said:\n%s", conversation, err, said))
		}
		var pErr *providers.ProviderError
		if errors.As(err, &pErr) && pErr.Kind == protocol.FailureAuth {
			return providers.GenerateResult{}, s.signedOut(ctx, pErr, home)
		}
		return providers.GenerateResult{}, err
	}

	content := make([]map[string]any, len(ans.content))
	hasCall, hasSearch := false, false
	calls := map[string]bool{}
	for i, block := range ans.content {
		content[i] = asKept(block)
		switch content[i]["type"] {
		case "tool_use":
			hasCall = true
			if id, _ := content[i]["id"].(string); id != "" {
				calls[id] = true
			}
		case "server_tool_use":
			hasSearch = true
		}
	}
	stop, ok := stopReasons[ans.stopReason]
	if !ok {
		stop = providers.StopEnd
	}
	// An answer whose only calls are Claude Code's own searches goes on by itself, as one
	// paused does.
	if stop == providers.StopToolUse && !hasCall {
		stop = providers.StopPauseTurn
	}

	s.mu.Lock()
	sess.inCall = false
	sess.known++
	sess.lastAnswer = ans.uuid
	sess.usedAt = s.now()
	sess.calls = calls
	sess.searching = stop == providers.StopPauseTurn && hasSearch
	// Stopped when nothing comes for a while: between turns, or while the engine runs tools.
	if !sess.searching {
		sess.idleGen++
		gen := sess.idleGen
		sess.idle = time.AfterFunc(s.idle, func() { s.closeIdle(conversation, sess, gen) })
	}
	s.mu.Unlock()

	res := providers.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: providerID,
			Format:   apiFormat,
			Model:    req.Model,
			// The SDK's ID of the answer's entry, which a session is put back to.
			ID:      ans.uuid,
			Content: content,
		},
		StopReason: stop,
	}
	if ans.usage != nil {
		// Priced as the same call through the API would be, by the model that served it.
		served := ans.served
		if served == "" {
			served = req.Model
		}
		res.Usage = anthropic.Usage(ans.usage, served)
	}
	return res, nil
}

// claimLocked takes a session for a call: it is not stopped while the call waits.
func (s *sessions) claimLocked(sess *session) {
	if sess.idle != nil {
		sess.idle.Stop()
		sess.idle = nil
	}
	sess.idleGen++
	sess.inCall = true
	sess.usedAt = s.now()
}

func runAll(fns []func()) {
	for _, fn := range fns {
		if fn != nil {
			fn()
		}
	}
}

// signedOut is a failure that reads as signed out, once Claude Code was asked whether it is:
// one that is signed in was refused for another reason, and may be made again.
func (s *sessions) signedOut(ctx context.Context, err *providers.ProviderError, home string) error {
	st, statusErr := s.program.status(ctx, home)
	if statusErr == nil && st.LoggedIn {
		return &providers.ProviderError{Kind: protocol.FailureOther, Message: "Claude Code was refused, though it is signed in: " + err.Message, Retryable: true}
	}
	return err
}

// next is the session's next answer, or the failure that stopped it.
func (s *sessions) next(ctx context.Context, sess *session) (answer, error) {
	for {
		s.mu.Lock()
		if len(sess.answers) > 0 {
			ans := sess.answers[0]
			sess.answers = sess.answers[1:]
			s.mu.Unlock()
			return ans, nil
		}
		if sess.failure != nil {
			err := sess.failure
			s.mu.Unlock()
			return answer{}, err
		}
		wake := make(chan struct{})
		sess.taker = wake
		s.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			s.mu.Lock()
			if sess.taker == wake {
				sess.taker = nil
			}
			s.mu.Unlock()
			return answer{}, failure(protocol.FailureOther, "The call was cancelled")
		}
	}
}

// give hands an answer to the call that waits for it, or keeps it for the next.
func (sess *session) give(ans answer) {
	sess.answers = append(sess.answers, ans)
	sess.wake()
}

func (sess *session) wake() {
	if sess.taker != nil {
		close(sess.taker)
		sess.taker = nil
	}
}

func (sess *session) fail(err *providers.ProviderError) {
	if sess.failure == nil {
		sess.failure = err
	}
	sess.wake()
}

func (sess *session) addStderr(text string) {
	sess.stderr = append(sess.stderr, text)
	if len(sess.stderr) > 20 {
		sess.stderr = sess.stderr[1:]
	}
}

// failureOf is a failure of what Claude Code said, of the kind its code reads as, or, with no
// code, its text. terminal is why the turn ended, as its result said.
func (sess *session) failureOf(text, terminal string, now time.Time) *providers.ProviderError {
	said := strings.TrimSpace(text)
	if said == "" {
		said = "Claude Code failed"
		if n := len(sess.stderr); n > 0 {
			said = strings.TrimSpace(sess.stderr[n-1])
		}
	}
	code := sess.errorCode
	switch {
	case code == "authentication_failed" || code == "oauth_org_not_allowed" || code == "" && authRe.MatchString(said):
		return failure(protocol.FailureAuth, "Claude Code is not signed in: "+said)
	case code == "account_on_hold" || code == "verification_required" || code == "billing_error":
		return failure(protocol.FailureRateLimit, "The Claude account cannot be used until it is seen to ("+code+"): "+said)
	case sess.creditsRequired:
		return failure(protocol.FailureRateLimit, "The Claude plan's "+limitName(sess.limit)+" is reached, and going on needs credits: "+said)
	case !sess.limited.IsZero():
		return &providers.ProviderError{
			Kind:         protocol.FailureRateLimit,
			Message:      "The Claude plan's " + limitName(sess.limit) + " was reached: " + said,
			Retryable:    true,
			RetryAfterMs: max(0, sess.limited.Sub(now).Milliseconds()),
		}
	case terminal == "prompt_too_long" || terminal == "blocking_limit":
		return failure(protocol.FailureContextLength, "Claude Code: "+said)
	case code == "overloaded":
		return &providers.ProviderError{Kind: protocol.FailureOverloaded, Message: "Claude Code: " + said, Retryable: true}
	case code == "invalid_request" || code == "model_not_found":
		return failure(protocol.FailureInvalidRequest, "Claude Code: "+said)
	case contextRe.MatchString(said):
		return failure(protocol.FailureContextLength, "Claude Code: "+said)
	default:
		return &providers.ProviderError{Kind: protocol.FailureOther, Message: "Claude Code: " + said, Retryable: true}
	}
}

// sdkEvent is one of a session's events, as far as it is read.
type sdkEvent struct {
	Type            string          `json:"type"`
	ParentToolUseID json.RawMessage `json:"parent_tool_use_id"`
	UUID            string          `json:"uuid"`
	Event           *struct {
		Type    string `json:"type"`
		Message *struct {
			ID    string         `json:"id"`
			Model string         `json:"model"`
			Usage map[string]any `json:"usage"`
		} `json:"message"`
		Delta *struct {
			StopReason *string `json:"stop_reason"`
		} `json:"delta"`
		Usage map[string]any `json:"usage"`
	} `json:"event"`
	Message *struct {
		ID      string           `json:"id"`
		Content []map[string]any `json:"content"`
	} `json:"message"`
	// Error is the code of an answer the SDK made up itself.
	Error         string `json:"error"`
	RateLimitInfo *struct {
		Status        string  `json:"status"`
		ResetsAt      float64 `json:"resetsAt"`
		RateLimitType string  `json:"rateLimitType"`
		ErrorCode     string  `json:"errorCode"`
	} `json:"rate_limit_info"`
	Subtype        string    `json:"subtype"`
	TerminalReason string    `json:"terminal_reason"`
	Errors         *[]string `json:"errors"`
	Result         *string   `json:"result"`
}

// read takes in one of the session's events.
func (sess *session) read(raw json.RawMessage, now time.Time) {
	var ev sdkEvent
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	// A subagent's stream is not the conversation's: Claude Code's own are off anyway.
	ofConversation := bytes.Equal(bytes.TrimSpace(ev.ParentToolUseID), []byte("null"))
	switch ev.Type {
	case "stream_event":
		if !ofConversation || ev.Event == nil {
			return
		}
		switch ev.Event.Type {
		case "message_start":
			b := &building{}
			if ev.Event.Message != nil {
				b.responseID = ev.Event.Message.ID
				b.served = ev.Event.Message.Model
				b.startUsage = ev.Event.Message.Usage
			}
			sess.building = b
		case "message_delta":
			if sess.building == nil {
				return
			}
			sess.building.stopReason = ""
			if ev.Event.Delta != nil && ev.Event.Delta.StopReason != nil {
				sess.building.stopReason = *ev.Event.Delta.StopReason
			}
			sess.building.endUsage = ev.Event.Usage
		case "message_stop":
			// Each block reached the session as a message of its own before the response stopped.
			built := sess.building
			sess.building = nil
			if built == nil || built.uuid == "" {
				return
			}
			sess.give(answer{uuid: built.uuid, content: built.content, stopReason: built.stopReason, usage: usageOf(built.startUsage, built.endUsage), served: built.served})
		}
	case "assistant":
		if !ofConversation || ev.Message == nil {
			return
		}
		if b := sess.building; b != nil && ev.Message.ID == b.responseID {
			b.content = append(b.content, ev.Message.Content...)
			b.uuid = ev.UUID
			return
		}
		// An answer that was never streamed is the SDK's own, such as an error it gave up on.
		var text strings.Builder
		for _, block := range ev.Message.Content {
			if t, ok := block["text"].(string); ok {
				text.WriteString(t)
			}
		}
		sess.said = text.String()
		sess.hasSaid = true
		sess.errorCode = ev.Error
	case "rate_limit_event":
		if info := ev.RateLimitInfo; info != nil && info.Status == "rejected" {
			sess.limit = info.RateLimitType
			sess.creditsRequired = info.ErrorCode == "credits_required"
			if info.ResetsAt > 0 {
				sess.limited = time.UnixMilli(int64(math.Round(info.ResetsAt * 1000)))
			} else {
				sess.limited = now.Add(time.Minute)
			}
		}
	case "result":
		// A turn that ended with no answer for the engine: the SDK gave up on the call.
		if sess.taker == nil {
			return
		}
		why, known := "", false
		if ev.Subtype == "success" {
			if ev.TerminalReason != "completed" {
				switch {
				case sess.hasSaid:
					why, known = sess.said, true
				case ev.Result != nil:
					why, known = *ev.Result, true
				}
			}
		} else {
			switch {
			case ev.Errors != nil:
				why, known = strings.Join(*ev.Errors, "; "), true
			case sess.hasSaid:
				why, known = sess.said, true
			default:
				why, known = ev.Subtype, true
			}
		}
		if !known {
			why = "Claude Code ended the turn without an answer"
		}
		sess.fail(sess.failureOf(why, ev.TerminalReason, now))
	}
}

// usageOf is Anthropic's usage, as the start of a response and its end reported it: the end's
// where both say.
func usageOf(start, end map[string]any) map[string]any {
	if start == nil && end == nil {
		return nil
	}
	raw := map[string]any{}
	for k, v := range start {
		raw[k] = v
	}
	for k, v := range end {
		if v != nil {
			raw[k] = v
		}
	}
	return raw
}

// keyOf is what a session is started with: when any of it changes, it is started again, and
// resumed.
func keyOf(req providers.GenerateRequest, home string) string {
	var compactAt any
	if req.CompactAt > 0 {
		compactAt = req.CompactAt
	}
	raw, _ := json.Marshal(map[string]any{
		"home":         home,
		"model":        req.Model,
		"reasoning":    req.Reasoning,
		"instructions": req.SystemPrompt,
		"tools":        req.Tools,
		"search":       req.WebSearch,
		"compactAt":    compactAt,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// holds says whether a session has the engine's conversation as it is: its last answer where it
// put it.
func holds(sess *session, messages []providers.ConversationMessage) bool {
	if len(messages) < sess.known {
		return false
	}
	if sess.lastAnswer == "" {
		return true
	}
	if sess.known < 1 {
		return false
	}
	m := messages[sess.known-1]
	return m.Role == "assistant" && m.Assistant != nil && m.Assistant.ID == sess.lastAnswer
}

// callIDsOf are the IDs of the tool calls in an answer the engine stored.
func callIDsOf(m providers.ConversationMessage) map[string]bool {
	ids := map[string]bool{}
	if m.Assistant == nil {
		return ids
	}
	for _, block := range m.Assistant.Content {
		if block["type"] == "tool_use" {
			if id, ok := block["id"].(string); ok {
				ids[id] = true
			}
		}
	}
	return ids
}

// searchIDsOf are the IDs of the searches of Claude Code's own in an answer the engine stored.
func searchIDsOf(m providers.ConversationMessage) []string {
	var ids []string
	if m.Assistant == nil {
		return nil
	}
	for _, block := range m.Assistant.Content {
		if block["type"] == "server_tool_use" && block["name"] == "web_search" {
			if id, ok := block["id"].(string); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// asKept is a block of an answer as the engine keeps it. A call of Claude Code's own search is
// the server's, as Anthropic's search is, so that the engine does not take it as one to run. A
// call of the engine's tools keeps the tool's own name.
func asKept(block map[string]any) map[string]any {
	if block["type"] != "tool_use" {
		return block
	}
	if block["name"] == sdkSearch {
		id, _ := block["id"].(string)
		input := block["input"]
		if input == nil {
			input = map[string]any{}
		}
		return map[string]any{"type": "server_tool_use", "id": id, "name": "web_search", "input": input}
	}
	if name, ok := block["name"].(string); ok && strings.HasPrefix(name, "mcp__engine__") {
		kept := make(map[string]any, len(block))
		for k, v := range block {
			kept[k] = v
		}
		kept["name"] = strings.TrimPrefix(name, "mcp__engine__")
		return kept
	}
	return block
}

// toldToModel says whether a message is one that is said to the model: a person's, or a notice.
func toldToModel(m providers.ConversationMessage) bool { return m.Role == "user" }

func textMessage(text string) providers.ConversationMessage {
	return providers.ConversationMessage{Role: "user", Parts: []protocol.ContentPart{{Type: "text", Text: text}}}
}

// start starts a conversation's session: a new one for a conversation with no answer yet, or
// the one it was in, resumed and put back to the engine's last answer. It returns what is
// still to be sent.
func (s *sessions) start(ctx context.Context, conversation string, req providers.GenerateRequest, key, home string) (*session, []providers.ConversationMessage, error) {
	messages := req.Messages
	logs := req.Logs
	last := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			last = i
			break
		}
	}
	fresh := func() (string, error) {
		id := newUUID()
		if err := logs.Clear(ctx); err != nil {
			return "", err
		}
		entry, _ := json.Marshal(map[string]string{"sessionId": id})
		return id, logs.Replace(ctx, sessionStream, []json.RawMessage{entry})
	}
	var (
		sessionID string
		tail      []providers.ConversationMessage
		putBack   *rewind
		err       error
	)
	if last == -1 {
		if sessionID, err = fresh(); err != nil {
			return nil, nil, err
		}
		tail = messages
	} else {
		ans := messages[last]
		kept, err := logs.Read(ctx, sessionStream)
		if err != nil {
			return nil, nil, err
		}
		var named struct {
			SessionID string `json:"sessionId"`
		}
		if len(kept) > 0 {
			_ = json.Unmarshal(kept[0], &named)
		}
		after := messages[last+1:]
		if named.SessionID != "" && ans.Assistant != nil && ans.Assistant.ID != "" && ans.Assistant.Provider == providerID {
			sessionID = named.SessionID
			calls := callIDsOf(ans)
			var results []providers.ConversationMessage
			for _, m := range after {
				if m.Role == "tool" && calls[m.ToolCallID] {
					results = append(results, m)
				} else {
					tail = append(tail, m)
				}
			}
			// Claude Code's result of a search of its own is after the answer, and so is dropped.
			for _, id := range searchIDsOf(ans) {
				results = append(results, providers.ConversationMessage{
					Role: "tool", ToolCallID: id, ToolName: sdkSearch,
					Text: "The search was cut off. Search again if you need it.", IsError: true,
				})
			}
			putBack = &rewind{at: ans.Assistant.ID, results: results}
			told := false
			for _, m := range tail {
				told = told || toldToModel(m)
			}
			if len(results) > 0 && !told {
				// The results are in the transcript, and a turn needs something new to start on.
				tail = append(tail, textMessage("The results of your tool calls are above: go on."))
			}
		} else {
			// A handoff from another provider (no Claude session in the log yet): a new session,
			// with the history before serialized ahead of the first new message, so that Claude
			// Code is given both in one turn.
			if sessionID, err = fresh(); err != nil {
				return nil, nil, err
			}
			handoff := s.serializeHandoff(messages[:last+1], after)
			var told []providers.ConversationMessage
			for _, m := range after {
				if toldToModel(m) {
					told = append(told, m)
				}
			}
			switch {
			case len(told) == 0 && handoff != "":
				tail = []providers.ConversationMessage{textMessage(handoff + "\n\nContinue.")}
			case len(told) > 0:
				first := told[0]
				parts := partsOf(first)
				if handoff != "" {
					parts = append([]protocol.ContentPart{{Type: "text", Text: handoff + "\n\n"}}, parts...)
				}
				tail = append([]providers.ConversationMessage{{Role: "user", Parts: parts}}, told[1:]...)
			}
		}
	}

	if err := os.MkdirAll(s.workDir, 0o700); err != nil {
		return nil, nil, failure(protocol.FailureOther, err.Error())
	}
	if _, err := s.program.ensureHome(home); err != nil {
		return nil, nil, failure(protocol.FailureOther, err.Error())
	}
	env, err := s.program.envOf(home)
	if err != nil {
		return nil, nil, failure(protocol.FailureOther, err.Error())
	}
	for k, v := range sdkEnv {
		env[k] = v
	}
	h, err := s.ensureHost()
	if err != nil {
		return nil, nil, &providers.ProviderError{Kind: protocol.FailureOther, Message: "Claude Code could not be started: " + err.Error(), Retryable: true}
	}

	s.mu.Lock()
	after := s.makeRoomLocked()
	s.nextHandle++
	sess := &session{
		key:          key,
		conversation: conversation,
		sessionID:    sessionID,
		home:         home,
		handle:       s.nextHandle,
		host:         h,
		logs:         logs,
		calls:        map[string]bool{},
		putBack:      putBack,
	}
	if putBack != nil {
		sess.lastAnswer = putBack.at
	}
	s.claimLocked(sess)
	s.live[conversation] = sess
	s.byHandle[sess.handle] = sess
	s.mu.Unlock()
	runAll(after)

	tools := make([]map[string]any, len(req.Tools))
	allowed := []string{}
	for i, t := range req.Tools {
		schema := t.Schema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		tools[i] = map[string]any{"name": t.Name, "description": t.Description, "inputSchema": schema}
		allowed = append(allowed, t.Name, "mcp__engine__"+t.Name)
	}
	own := []string{}
	if req.WebSearch {
		// Of Claude Code's own tools, only its web search, for an agent that has one.
		own = append(own, sdkSearch)
		allowed = append(allowed, sdkSearch)
	}
	settings := map[string]any{"autoCompactEnabled": true}
	if req.CompactAt > 0 {
		settings["autoCompactWindow"] = max(smallestWindow, req.CompactAt+compactionMargin)
	}
	options := map[string]any{
		"model":                      req.Model,
		"systemPrompt":               map[string]any{"type": "custom", "prompt": req.SystemPrompt + "\n\n" + note, "snapshot": false},
		"tools":                      own,
		"settingSources":             []string{},
		"strictMcpConfig":            true,
		"mcpServersDelivery":         "initialize",
		"allowedTools":               allowed,
		"permissionMode":             "dontAsk",
		"permissionPrompts":          "none",
		"settings":                   settings,
		"includePartialMessages":     true,
		"verbatimPrompts":            true,
		"thinking":                   map[string]any{"type": "adaptive", "display": "summarized"},
		"sessionStoreFlush":          "eager",
		"title":                      conversation,
		"cwd":                        s.workDir,
		"env":                        env,
		"pathToClaudeCodeExecutable": s.program.binary,
	}
	if req.Reasoning != "" {
		options["effort"] = string(req.Reasoning)
	}
	if putBack == nil {
		options["sessionId"] = sessionID
	} else {
		options["resume"] = sessionID
	}
	if err := h.send(map[string]any{"op": "open", "handle": sess.handle, "options": options, "tools": tools}); err != nil {
		s.mu.Lock()
		sess.inCall = false
		closing := s.closeLocked(conversation)
		s.mu.Unlock()
		runAll([]func(){closing})
		return nil, nil, &providers.ProviderError{Kind: protocol.FailureOther, Message: "Claude Code could not be started: " + err.Error(), Retryable: true}
	}
	return sess, tail, nil
}

// ensureHost is the SDK's process, started if it is not running.
func (s *sessions) ensureHost() (*host, error) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	s.mu.Lock()
	h := s.host
	s.mu.Unlock()
	if h != nil && h.alive() {
		return h, nil
	}
	h, err := startHost(s.nodeBinary, s.sdkDir, s.hostDir, s)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.host = h
	s.mu.Unlock()
	return h, nil
}

// sendLocked works out what is new to send: a message of the user's for each person's message
// or notice, and each tool result to the call that waits for it. The messages go first, so that
// the SDK puts them after the results when it calls the model again.
func (s *sessions) sendLocked(sess *session, tail []providers.ConversationMessage) ([]map[string]any, error) {
	var results, told []providers.ConversationMessage
	for _, m := range tail {
		switch {
		case m.Role == "tool":
			results = append(results, m)
		case toldToModel(m):
			told = append(told, m)
		}
	}
	if len(results) == 0 && len(told) == 0 {
		// Claude Code is searching, and calls the model again itself.
		if sess.searching {
			return nil, nil
		}
		return nil, failure(protocol.FailureInvalidRequest, "There is nothing new to send the model")
	}
	// Sent while tools run, a message is heard after their results.
	busy := len(sess.calls) > 0 || sess.searching
	sess.searching = false
	var commands []map[string]any
	for _, m := range told {
		content, err := userContent(m)
		if err != nil {
			return nil, err
		}
		if len(content) == 0 {
			continue
		}
		message := map[string]any{
			"type":               "user",
			"message":            map[string]any{"role": "user", "content": content},
			"parent_tool_use_id": nil,
		}
		if busy {
			message["priority"] = "next"
		}
		commands = append(commands, map[string]any{"op": "push", "handle": sess.handle, "message": message})
	}
	for _, m := range results {
		if !sess.calls[m.ToolCallID] {
			continue
		}
		delete(sess.calls, m.ToolCallID)
		commands = append(commands, map[string]any{"op": "result", "handle": sess.handle, "toolUseId": m.ToolCallID, "result": resultOf(m)})
	}
	return commands, nil
}

// partsOf is what a message of the user's says, as parts.
func partsOf(m providers.ConversationMessage) []protocol.ContentPart {
	if len(m.Parts) > 0 {
		return m.Parts
	}
	if m.Text == "" {
		return nil
	}
	return []protocol.ContentPart{{Type: "text", Text: m.Text}}
}

// userContent is a message of the user's as Anthropic's blocks. A file is a document, named by
// its filename; a document of plain text goes as text, the only way Anthropic takes it.
func userContent(m providers.ConversationMessage) ([]map[string]any, error) {
	parts := partsOf(m)
	blocks := make([]map[string]any, 0, len(parts))
	for i, p := range parts {
		switch p.Type {
		case "text":
			blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
		case "image":
			if p.Data != "" {
				blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": p.MediaType, "data": p.Data}})
			} else if p.URL != "" {
				blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": p.URL}})
			}
		case "file":
			var source map[string]any
			switch {
			case p.Data != "" && p.MediaType == "text/plain":
				raw, err := base64.StdEncoding.DecodeString(p.Data)
				if err != nil || !utf8.Valid(raw) {
					return nil, failure(protocol.FailureInvalidRequest,
						fmt.Sprintf("part %d is said to be plain text, and is not UTF-8 text in base64", i))
				}
				source = map[string]any{"type": "text", "media_type": "text/plain", "data": string(raw)}
			case p.Data != "":
				source = map[string]any{"type": "base64", "media_type": p.MediaType, "data": p.Data}
			case p.URL != "":
				source = map[string]any{"type": "url", "url": p.URL}
			default:
				continue
			}
			block := map[string]any{"type": "document", "source": source}
			if p.Filename != "" {
				block["title"] = p.Filename
			}
			blocks = append(blocks, block)
		}
	}
	return blocks, nil
}

// resultOf is a tool's result as MCP's: text and images. Anything else is said in text.
func resultOf(m providers.ConversationMessage) map[string]any {
	var content []map[string]any
	if len(m.Parts) == 0 {
		content = []map[string]any{{"type": "text", "text": m.Text}}
	}
	for _, p := range m.Parts {
		switch {
		case p.Type == "text":
			content = append(content, map[string]any{"type": "text", "text": p.Text})
		case p.Type == "image" && p.Data != "":
			content = append(content, map[string]any{"type": "image", "data": p.Data, "mimeType": p.MediaType})
		default:
			content = append(content, map[string]any{"type": "text", "text": fmt.Sprintf("[a %s that cannot be shown here]", p.Type)})
		}
	}
	if len(content) == 0 {
		content = []map[string]any{{"type": "text", "text": ""}}
	}
	result := map[string]any{"content": content}
	if m.IsError {
		result["isError"] = true
	}
	return result
}

// resultBlockOf is a tool's result as an Anthropic block of a message of the user's.
func resultBlockOf(m providers.ConversationMessage) map[string]any {
	result := resultOf(m)
	content := result["content"].([]map[string]any)
	blocks := make([]map[string]any, len(content))
	for i, part := range content {
		if part["type"] == "image" {
			blocks[i] = map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": part["mimeType"], "data": part["data"]}}
		} else {
			blocks[i] = map[string]any{"type": "text", "text": part["text"]}
		}
	}
	block := map[string]any{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": blocks}
	if m.IsError {
		block["is_error"] = true
	}
	return block
}

// resultsEntry is a transcript entry with the results of an answer's tool calls, written after
// the entry `after` as Claude Code writes the results it got itself. It is Claude Code's own
// format, which its SDK does not document: it may change with Claude Code. (Sent in a message
// of the user's in place of this, results are not taken: Claude Code resumes a session whose
// last answer's calls have no results by saying each was cut off.)
func resultsEntry(after map[string]any, results []providers.ConversationMessage, now time.Time) map[string]any {
	blocks := make([]map[string]any, len(results))
	for i, r := range results {
		blocks[i] = resultBlockOf(r)
	}
	entry := map[string]any{
		"parentUuid":              after["uuid"],
		"isSidechain":             false,
		"type":                    "user",
		"uuid":                    newUUID(),
		"timestamp":               now.UTC().Format("2006-01-02T15:04:05.000Z"),
		"message":                 map[string]any{"role": "user", "content": blocks},
		"sourceToolAssistantUUID": after["uuid"],
	}
	for _, name := range []string{"userType", "entrypoint", "cwd", "sessionId", "version", "gitBranch"} {
		if v, ok := after[name]; ok {
			entry[name] = v
		}
	}
	return entry
}

// makeRoomLocked stops the session that waited longest while there are as many as may be
// kept, so that one more can start. One in a call is never stopped: with all in one, there are
// more for a while.
func (s *sessions) makeRoomLocked() []func() {
	var after []func()
	for len(s.live) >= s.maxSessions {
		var oldest *session
		for _, sess := range s.live {
			if !sess.inCall && (oldest == nil || sess.usedAt.Before(oldest.usedAt)) {
				oldest = sess
			}
		}
		if oldest == nil {
			break
		}
		after = append(after, s.closeLocked(oldest.conversation))
	}
	return after
}

// closeLocked stops a session, and returns what tells its process to stop, which is run once
// the lock is let go.
func (s *sessions) closeLocked(conversation string) func() {
	sess := s.live[conversation]
	if sess == nil {
		return nil
	}
	delete(s.live, conversation)
	if sess.idle != nil {
		sess.idle.Stop()
		sess.idle = nil
	}
	sess.fail(failure(protocol.FailureOther, "The session was closed"))
	return func() {
		_ = sess.host.send(map[string]any{"op": "close", "handle": sess.handle})
	}
}

// closeIdle stops a session that had nothing to do for a while.
func (s *sessions) closeIdle(conversation string, sess *session, gen int) {
	s.mu.Lock()
	var closing func()
	if s.live[conversation] == sess && !sess.inCall && sess.idle != nil && sess.idleGen == gen {
		closing = s.closeLocked(conversation)
	}
	s.mu.Unlock()
	runAll([]func(){closing})
}

// drop stops one conversation's live session.
func (s *sessions) drop(conversation string) {
	s.mu.Lock()
	closing := s.closeLocked(conversation)
	s.mu.Unlock()
	runAll([]func(){closing})
}

// close stops every session, and the SDK's process.
func (s *sessions) close() {
	s.mu.Lock()
	s.closed = true
	var after []func()
	for conversation := range s.live {
		after = append(after, s.closeLocked(conversation))
	}
	h := s.host
	s.host = nil
	s.mu.Unlock()
	runAll(after)
	if h != nil {
		h.stop(context.Background())
	}
}

// hostEvent takes in what the SDK's process says of a session.
func (s *sessions) hostEvent(h *host, ev hostEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sess *session
	if ev.Handle != nil {
		sess = s.byHandle[*ev.Handle]
	}
	if ev.Ev == "stderr" && ev.Handle == nil {
		// The SDK's process itself, not one of its sessions.
		s.report("The Claude Agent SDK said: " + strings.TrimSpace(ev.Text))
		return
	}
	if sess == nil || sess.host != h {
		if ev.Ev == "store" {
			go func() { _ = h.send(map[string]any{"op": "reply", "id": ev.ID, "error": "The session is closed"}) }()
		}
		return
	}
	switch ev.Ev {
	case "event":
		sess.read(ev.Event, s.now())
	case "stderr":
		sess.addStderr(ev.Text)
	case "end":
		delete(s.byHandle, sess.handle)
		if ev.Error != nil {
			sess.fail(sess.failureOf(*ev.Error, "", s.now()))
		} else {
			sess.fail(&providers.ProviderError{Kind: protocol.FailureOther, Message: "Claude Code stopped", Retryable: true})
		}
	case "store":
		sess.storeQueue = append(sess.storeQueue, ev)
		if !sess.storeBusy {
			sess.storeBusy = true
			go s.drainStore(sess)
		}
	}
}

// hostEnded is the SDK's process ending: each of its sessions is gone.
func (s *sessions) hostEnded(h *host, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.host == h {
		s.host = nil
	}
	msg := "Claude Code stopped"
	if err != nil && !s.closed {
		msg += ": " + err.Error()
	}
	for handle, sess := range s.byHandle {
		if sess.host == h {
			delete(s.byHandle, handle)
			sess.fail(&providers.ProviderError{Kind: protocol.FailureOther, Message: msg, Retryable: true})
		}
	}
}

// drainStore answers a session's requests of its session store, in the order they came.
func (s *sessions) drainStore(sess *session) {
	for {
		s.mu.Lock()
		if len(sess.storeQueue) == 0 {
			sess.storeBusy = false
			s.mu.Unlock()
			return
		}
		ev := sess.storeQueue[0]
		sess.storeQueue = sess.storeQueue[1:]
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), storeWait)
		result, err := s.answerStore(ctx, sess, ev)
		cancel()
		reply := map[string]any{"op": "reply", "id": ev.ID, "result": result}
		if err != nil {
			reply = map[string]any{"op": "reply", "id": ev.ID, "error": err.Error()}
		}
		_ = sess.host.send(reply)
	}
}

// streamOf is the stream of the log that keeps one of a session's transcripts.
func streamOf(key sessionKey) string {
	sub := ""
	if key.Subpath != nil {
		sub = *key.Subpath
	}
	return "transcript/" + key.SessionID + "/" + sub
}

// answerStore answers one request of the session store's. The transcripts are kept in the
// actor's session log; Claude Code's own file is read when the log lacks what it has.
func (s *sessions) answerStore(ctx context.Context, sess *session, ev hostEvent) (any, error) {
	if ev.Key == nil {
		return nil, errors.New("the request names no session")
	}
	key := *ev.Key
	switch ev.Op {
	case "append":
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		// Told after the server closed: Claude Code's own file has them.
		if closed {
			return nil, nil
		}
		var entries []json.RawMessage
		if err := json.Unmarshal(ev.Entries, &entries); err != nil {
			return nil, err
		}
		return nil, sess.logs.Append(ctx, streamOf(key), entries)
	case "listSubkeys":
		prefix := "transcript/" + key.SessionID + "/"
		streams, err := sess.logs.Streams(ctx)
		if err != nil {
			return nil, err
		}
		out := []string{}
		for _, stream := range streams {
			if strings.HasPrefix(stream, prefix) && len(stream) > len(prefix) {
				out = append(out, stream[len(prefix):])
			}
		}
		return out, nil
	case "load":
		return s.load(ctx, sess, key)
	default:
		return nil, fmt.Errorf("no request %q", ev.Op)
	}
}

func (s *sessions) load(ctx context.Context, sess *session, key sessionKey) (any, error) {
	stream := streamOf(key)
	raw, err := sess.logs.Read(ctx, stream)
	if err != nil {
		return nil, err
	}
	var rewound *rewind
	if key.Subpath == nil {
		s.mu.Lock()
		rewound = sess.putBack
		s.mu.Unlock()
	}
	entries := decodeEntries(raw)
	// Claude Code writes its own file before it tells the log: after a sudden stop, the file may
	// have the answer the log was not told of.
	lacks := rewound != nil && lastIndexOf(entries, rewound.at) == -1
	if len(entries) == 0 || lacks {
		if fromFile := s.readTranscriptFile(sess.home, key); len(fromFile) > 0 {
			entries = fromFile
		}
	}
	if len(entries) == 0 {
		return nil, nil
	}
	if rewound == nil {
		return entries, nil
	}
	s.mu.Lock()
	sess.putBack = nil
	s.mu.Unlock()
	at := lastIndexOf(entries, rewound.at)
	if at == -1 {
		return nil, fmt.Errorf("the session %s has no answer %s to go on from", key.SessionID, rewound.at)
	}
	kept := entries[: at+1 : at+1]
	if len(rewound.results) > 0 {
		kept = append(kept, resultsEntry(entries[at], rewound.results, s.now()))
	}
	encoded := make([]json.RawMessage, len(kept))
	for i, entry := range kept {
		if encoded[i], err = json.Marshal(entry); err != nil {
			return nil, err
		}
	}
	if err := sess.logs.Replace(ctx, stream, encoded); err != nil {
		return nil, err
	}
	return kept, nil
}

func decodeEntries(raw []json.RawMessage) []map[string]any {
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		var entry map[string]any
		if json.Unmarshal(r, &entry) == nil {
			out = append(out, entry)
		}
	}
	return out
}

func lastIndexOf(entries []map[string]any, uuid string) int {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i]["uuid"] == uuid {
			return i
		}
	}
	return -1
}

// readTranscriptFile reads Claude Code's own file of a session's transcript, in the account's
// folder.
func (s *sessions) readTranscriptFile(home string, key sessionKey) []map[string]any {
	folder, err := s.program.folderOf(home)
	if err != nil {
		return nil
	}
	plain := func(name string) bool {
		return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
	}
	if !plain(key.ProjectKey) || !plain(key.SessionID) {
		return nil
	}
	name := key.SessionID + ".jsonl"
	if key.Subpath != nil {
		for _, part := range strings.Split(*key.Subpath, "/") {
			if !plain(part) {
				return nil
			}
		}
		name = filepath.Join(key.SessionID, filepath.FromSlash(*key.Subpath)+".jsonl")
	}
	f, err := os.Open(filepath.Join(folder, "projects", key.ProjectKey, name))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []map[string]any
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var entry map[string]any
			if json.Unmarshal(trimmed, &entry) == nil {
				out = append(out, entry)
			}
		}
		if err != nil {
			break
		}
	}
	return out
}

// serializeHandoff is the history of a conversation before it came to Claude, as a block of
// text the session that starts is given first.
func (s *sessions) serializeHandoff(history, after []providers.ConversationMessage) string {
	all := append([]providers.ConversationMessage{}, history...)
	for _, m := range after {
		if m.Role == "tool" {
			all = append(all, m)
		}
	}
	textOf := func(m providers.ConversationMessage) string {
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
	var lines []string
	for _, m := range all {
		switch m.Role {
		case "user":
			if text := textOf(m); text != "" {
				lines = append(lines, "[User]: "+text)
			}
		case "assistant":
			if m.Assistant == nil {
				if m.Text != "" {
					lines = append(lines, "[Assistant]: "+m.Text)
				}
				continue
			}
			view := s.read(*m.Assistant)
			if view.Text != "" {
				lines = append(lines, "[Assistant]: "+view.Text)
			}
			var calls []string
			for _, c := range view.ToolCalls {
				args := string(c.Arguments)
				if args == "" {
					args = "{}"
				}
				calls = append(calls, c.Name+"("+args+")")
			}
			if len(calls) > 0 {
				lines = append(lines, "[Assistant tool calls]: "+strings.Join(calls, "; "))
			}
		case "tool":
			text := textOf(m)
			if text == "" {
				continue
			}
			if len(text) > handoffResultChars {
				cut := handoffResultChars
				for cut > 0 && !utf8.RuneStart(text[cut]) {
					cut--
				}
				text = fmt.Sprintf("%s\n[... %d more characters truncated]", text[:cut], len(text)-cut)
			}
			lines = append(lines, fmt.Sprintf("[Tool result (%s)]: %s", m.ToolName, text))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	body := strings.Join(lines, "\n\n")
	if len(body) > handoffMaxChars {
		start := len(body) - handoffMaxChars
		for start < len(body) && !utf8.RuneStart(body[start]) {
			start++
		}
		body = "[... earlier conversation truncated ...]\n\n" + body[start:]
	}
	return "Prior conversation history before continuing in this session:\n\n<conversation-history>\n" + body + "\n</conversation-history>"
}

// limitName is how a limit of a Claude plan is named, from the SDK's rateLimitType.
func limitName(limit string) string {
	switch limit {
	case "five_hour":
		return "five-hour limit"
	case "seven_day":
		return "weekly limit"
	case "seven_day_opus":
		return "weekly Opus limit"
	case "seven_day_sonnet":
		return "weekly Sonnet limit"
	case "seven_day_overage_included", "overage":
		return "extra usage limit"
	default:
		return "usage limit"
	}
}
