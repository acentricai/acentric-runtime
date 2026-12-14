package antigravity

// The CLI's conversations, one for each actor, on which an actor's model calls are made while
// the engine runs it as it runs every other.
//
// The CLI is a loop: it calls the model, runs the tools, and calls the model again until the
// model stops. The engine is a loop too, of steps it stores one by one. The two are put one on
// the other: each call of the engine's is one answer of the conversation.
//
//   - The conversation's tools are the engine's, served by the provider over MCP. A call waits
//     there until the engine has run it its own way, and its result reaches the CLI with the
//     next step. The CLI calls an answer's tools one at a time; when the first comes, the whole
//     answer is read from the CLI's record, and the engine is given all of its calls at once.
//   - What else is new at the end of the conversation (a person's message, a notice) is sent
//     as a prompt; sent while calls wait, it goes at the end of their last result.
//   - A call the CLI would give up on (after three minutes), and the calls of a conversation
//     that was stopped while they waited, have their results sent as a prompt of their own.
//   - The engine compacts by a summary; a conversation whose history the engine changed is
//     started again, sent its history as text.
//
// Each conversation is a process of the CLI's, which holds a few hundred megabytes. One that
// has nothing to do for a while is stopped, and only so many are kept at once.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

const (
	// sessionStream is the log's stream that names the conversation, and the last answer of it
	// the engine was given.
	sessionStream = "session"
	serverName    = "engine"
	toolPrefix    = "mcp_" + serverName + "_"
	summaryArg    = "toolSummary"
	agentName     = "acentric"
	searchAgent   = "acentric-search"
	// A result longer than resultMax is cut to its first resultHead and last resultTail
	// characters: the CLI shows the model only about 10,000.
	resultMax  = 9_000
	resultHead = 6_000
	resultTail = 3_000
	// handoffMaxChars is how much of the history a new conversation is sent as text;
	// handoffResultChars, of each tool result in it.
	handoffMaxChars    = 200_000
	handoffResultChars = 4_000
	// recordWait is how long the record is waited for to hold an answer whose call came.
	recordWait = 3 * time.Second
	logWait    = 30 * time.Second
)

// agentFile is the main agent each conversation runs: none of the CLI's own instructions,
// tools, rules, skills or subagents. The engine's instructions are sent as systemPrompt.append.
const agentFile = `---
name: %s
description: An actor of the Acentric harness.
mainAgent: true
subagent: false
excludeDefaultComponents: true
tools: %s
---
You are an actor of the Acentric harness. Your instructions follow.
`

// note is what the model is told after its instructions, of what the CLI adds and does
// (specs/providers/antigravity.md#the-note).
const note = "# Additional instructions\n\n" +
	"- Your tools are named `mcp_engine_<name>`: `mcp_engine_bash` is the `bash` tool, and so on. Their descriptions start \"This is a tool from the engine MCP server.\"\n" +
	"- Do not call `manage_task`, `list_resources` or `read_resource`: they are not part of your work.\n" +
	"- Each message is wrapped in `<USER_REQUEST>` tags, followed by `<ADDITIONAL_METADATA>` with a local time. That time is the server's, not that of the person you work with.\n" +
	"- The calls of one answer run at the same time. When a call needs another's result, make it in a later answer.\n" +
	"- A result longer than 9,000 characters is cut in the middle, with a line saying how much was cut. When you need what was cut, ask for less at a time: a narrower command, or the output in parts.\n" +
	"- A call that runs longer than three minutes is shown to you as cancelled. Its result comes after, in a message headed \"Results of your tool calls\". The same happens to calls cut off by a restart.\n" +
	"- A call shown as cancelled may still have run. Before you make a call with an effect again (one that writes, sends, deploys or pays), check whether the first took effect.\n" +
	"- A message that came while your tools ran is at the end of their last result, after \"Sent while your tools ran:\"."

const searchNote = "\n- Your web search is `search_web`."

// whileTools heads a message put at the end of the last result of calls that waited.
const whileTools = "Sent while your tools ran:"

// lateResults heads the results of calls the CLI no longer waits for.
const lateResults = "Results of your tool calls"

var (
	quotaRe        = regexp.MustCompile(`(?i)resource_exhausted|quota|rate limit|too many requests|\b429\b`)
	subscriptionRe = regexp.MustCompile(`(?i)subscription_required|account (is )?restricted|not eligible`)
	authRe         = regexp.MustCompile(`(?i)authentication required|not signed in|sign in again|unauthenticated|invalid_grant`)
)

// answer is one of the model's answers, ready for the engine.
type answer struct {
	step    int
	served  string
	content []map[string]any
	stop    providers.StopReason
	usage   protocol.Usage
}

// call is one of the engine's calls of an answer the engine was given.
type call struct {
	id     string
	name   string
	args   map[string]any
	result map[string]any
	ready  chan struct{}
	given  bool // the CLI was given its result
	called bool // the CLI made it
}

// logEntry is what the session log keeps of a conversation.
type logEntry struct {
	Conversation string `json:"conversation"`
	Home         string `json:"home"`
	Search       bool   `json:"search"`
	// Step is the record's step of the last answer the engine was given, and At where that
	// answer is in the engine's conversation; Answer is its ID.
	Step   int    `json:"step"`
	At     int    `json:"at"`
	Answer string `json:"answer"`
}

// session is an actor's open conversation: its CLI process, and where it is in the
// conversation. Its fields are guarded by sessions.mu.
type session struct {
	conversation string // the actor
	key          string
	home         string
	folder       string
	dir          string
	path         string
	token        string
	search       bool
	sid          string // the CLI's conversation
	proc         *acpProcess
	logs         providers.SessionLog
	tools        []providers.ToolSpec
	model, level string
	// offered are the models the account's plan has, as the CLI said when the conversation
	// started: none when it did not say.
	offered []string

	known      int
	lastAnswer string
	lastStep   int

	prompting  bool
	cancelling bool
	chunks     strings.Builder
	batch      []*call
	late       bool
	// queued is the prompt of late results, sent once the cancelled turn has ended.
	queued []map[string]any
	told   []providers.ConversationMessage

	answers []answer
	taker   chan struct{}
	failure *providers.ProviderError
	gone    chan struct{}

	idle    *time.Timer
	idleGen int
	usedAt  time.Time
	inCall  bool

	owner *sessions
}

// sessions are the actors' conversations on Antigravity.
type sessions struct {
	program     program
	workDir     string
	idle        time.Duration
	callLimit   time.Duration
	maxSessions int
	report      func(string)
	now         func() time.Time
	read        func(protocol.AssistantMessage) protocol.AssistantView
	mcp         *mcpServer

	mu     sync.Mutex
	live   map[string]*session
	byPath map[string]*session
	closed bool
}

func failure(kind protocol.FailureKind, msg string) *providers.ProviderError {
	return &providers.ProviderError{Kind: kind, Message: msg}
}

// find is the conversation an MCP path names, and its key.
func (s *sessions) find(path string) (*session, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.byPath[path]
	if sess == nil {
		return nil, ""
	}
	return sess, sess.token
}

// keyOf is what a conversation's process is started with: when any of it changes, the process
// is started again, and the conversation loaded.
func keyOf(req providers.GenerateRequest, home string) string {
	raw, _ := json.Marshal(map[string]any{
		"home":         home,
		"instructions": req.SystemPrompt,
		"tools":        req.Tools,
		"search":       req.WebSearch,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// run is one call of the model, on the actor's conversation.
func (s *sessions) run(ctx context.Context, req providers.GenerateRequest, home string) (providers.GenerateResult, error) {
	if req.SessionID == "" {
		return s.oneOff(ctx, req, home)
	}
	if req.Logs == nil {
		return providers.GenerateResult{}, failure(protocol.FailureInvalidRequest, "Antigravity keeps a log of each conversation, and was given none")
	}
	conversation := req.SessionID
	messages := req.Messages
	key := keyOf(req, home)

	s.mu.Lock()
	sess := s.live[conversation]
	var after []func()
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
		if sess, tail, err = s.start(ctx, conversation, req, key, home); err != nil {
			return providers.GenerateResult{}, err
		}
	} else {
		tail = messages[sess.known:]
	}

	err := s.use(ctx, sess, req.Model, req.Reasoning)
	if err == nil {
		err = s.deliver(sess, tail)
	}
	var ans answer
	if err == nil {
		s.mu.Lock()
		sess.known = len(messages)
		s.mu.Unlock()
		ans, err = s.next(ctx, sess)
	}
	if err != nil {
		s.mu.Lock()
		sess.inCall = false
		said := ""
		if sess.proc != nil {
			said = sess.proc.said()
		}
		var closing func()
		if s.live[conversation] == sess {
			// A conversation stopped halfway is not gone on with: the next call loads it.
			closing = s.closeLocked(conversation)
		}
		s.mu.Unlock()
		runAll([]func(){closing})
		if ctx.Err() == nil && said != "" {
			s.report(fmt.Sprintf("The Antigravity conversation of %s failed: %v\nThe CLI said:\n%s", conversation, err, said))
		}
		var pErr *providers.ProviderError
		if errors.As(err, &pErr) && pErr.Kind == protocol.FailureAuth {
			return providers.GenerateResult{}, s.signedOut(ctx, pErr, home)
		}
		return providers.GenerateResult{}, err
	}

	id := sess.sid + ":" + fmt.Sprint(ans.step)
	s.mu.Lock()
	sess.inCall = false
	sess.known++
	sess.lastAnswer = id
	sess.usedAt = s.now()
	entry := logEntry{Conversation: sess.sid, Home: home, Search: sess.search, Step: ans.step, At: sess.known - 1, Answer: id}
	// Stopped when nothing comes for a while: between turns, or once the turn was cancelled.
	sess.idleGen++
	gen := sess.idleGen
	sess.idle = time.AfterFunc(s.idle, func() { s.closeIdle(conversation, sess, gen) })
	s.mu.Unlock()
	if err := writeEntry(ctx, sess.logs, entry); err != nil {
		return providers.GenerateResult{}, err
	}
	return providers.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: providerID,
			Format:   apiFormat,
			Model:    req.Model,
			ID:       id,
			Content:  ans.content,
		},
		StopReason: ans.stop,
		Usage:      ans.usage,
	}, nil
}

func writeEntry(ctx context.Context, logs providers.SessionLog, entry logEntry) error {
	raw, _ := json.Marshal(entry)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logWait)
	defer cancel()
	return logs.Replace(wctx, sessionStream, []json.RawMessage{raw})
}

func readEntry(ctx context.Context, logs providers.SessionLog) logEntry {
	var entry logEntry
	if kept, err := logs.Read(ctx, sessionStream); err == nil && len(kept) > 0 {
		_ = json.Unmarshal(kept[0], &entry)
	}
	return entry
}

// claimLocked takes a conversation for a call: it is not stopped while the call waits.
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

// signedOut is a failure that reads as signed out, once the CLI was asked whether it is: one
// that is signed in was refused for another reason, and may be made again.
func (s *sessions) signedOut(ctx context.Context, err *providers.ProviderError, home string) error {
	if in, checkErr := s.program.signedIn(ctx, home); checkErr == nil && in {
		return &providers.ProviderError{Kind: protocol.FailureOther, Message: "The Antigravity CLI was refused, though it is signed in: " + err.Message, Retryable: true}
	}
	return err
}

// holds says whether a conversation has the engine's as it is: its last answer where it put it.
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

// use sets the conversation's model and level, where they are not those it has.
func (s *sessions) use(ctx context.Context, sess *session, model string, level protocol.Reasoning) error {
	m, _ := description.Model(model)
	want := ""
	if level != "" {
		want = m.Levels[level]
	}
	s.mu.Lock()
	haveModel, haveLevel, proc, sid, offered := sess.model, sess.level, sess.proc, sess.sid, sess.offered
	s.mu.Unlock()
	if len(offered) > 0 && !slices.Contains(offered, model) {
		return notOffered(model, offered)
	}
	set := func(id, value string) error {
		cctx, cancel := context.WithTimeout(ctx, answerWait)
		defer cancel()
		if err := proc.call(cctx, "session/set_config_option", map[string]any{"sessionId": sid, "configId": id, "value": value}, nil); err != nil {
			var rpcErr *rpcError
			if id == "model" && errors.As(err, &rpcErr) && rpcErr.Code == codeInvalidParams && strings.Contains(rpcErr.Message, "Unknown model ID") {
				return notOffered(model, nil)
			}
			return mapError(err)
		}
		return nil
	}
	if haveModel != model {
		if err := set("model", model); err != nil {
			return err
		}
		haveLevel = ""
	}
	if want != "" && haveLevel != want {
		if err := set("thought_level", want); err != nil {
			return err
		}
		haveLevel = want
	}
	s.mu.Lock()
	sess.model, sess.level = model, haveLevel
	s.mu.Unlock()
	return nil
}

// deliver sends what is new: each tool result to the call that waits for it, and the rest as a
// prompt, or with the results of calls that wait.
func (s *sessions) deliver(sess *session, tail []providers.ConversationMessage) error {
	var results, told []providers.ConversationMessage
	for _, m := range tail {
		switch m.Role {
		case "tool":
			results = append(results, m)
		case "user":
			told = append(told, m)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(sess.batch) > 0 {
		byID := map[string]providers.ConversationMessage{}
		for _, r := range results {
			byID[r.ToolCallID] = r
		}
		sess.told = append(sess.told, told...)
		for _, c := range sess.batch {
			if c.result != nil {
				continue
			}
			if r, ok := byID[c.id]; ok {
				c.result = resultOf(r)
			} else {
				c.result = textResult("The call has no result.", true)
			}
		}
		if sess.late {
			blocks, err := lateBlocks(sess.batch, sess.told)
			if err != nil {
				return err
			}
			sess.batch, sess.told, sess.late = nil, nil, false
			if sess.prompting {
				// The turn cancelled for a call past the limit has not ended yet.
				sess.queued = blocks
				return nil
			}
			return s.promptLocked(sess, blocks)
		}
		if len(sess.told) > 0 {
			last := sess.batch[len(sess.batch)-1]
			last.result = withTold(last.result, sess.told)
			sess.told = nil
		}
		for _, c := range sess.batch {
			if !c.given {
				c.given = true
				close(c.ready)
			}
		}
		return nil
	}
	if len(told) == 0 {
		if sess.prompting {
			return nil
		}
		return failure(protocol.FailureInvalidRequest, "There is nothing new to send the model")
	}
	var blocks []map[string]any
	for _, m := range told {
		b, err := promptBlocks(m)
		if err != nil {
			return err
		}
		blocks = append(blocks, b...)
	}
	if len(blocks) == 0 {
		blocks = []map[string]any{{"type": "text", "text": "Continue."}}
	}
	return s.promptLocked(sess, blocks)
}

// promptLocked starts a turn of the conversation's.
func (s *sessions) promptLocked(sess *session, blocks []map[string]any) error {
	if sess.prompting {
		return failure(protocol.FailureOther, "The conversation is in a turn already")
	}
	ch, err := sess.proc.start("session/prompt", map[string]any{"sessionId": sess.sid, "prompt": blocks})
	if err != nil {
		return mapError(err)
	}
	sess.prompting = true
	sess.chunks.Reset()
	proc := sess.proc
	go func() {
		var res struct {
			StopReason string `json:"stopReason"`
		}
		err := proc.wait(context.Background(), ch, &res)
		s.turnEnded(sess, res.StopReason, err)
	}()
	return nil
}

// turnEnded takes in the end of a turn: the answer it ended with, or why it did not.
func (s *sessions) turnEnded(sess *session, stop string, err error) {
	s.mu.Lock()
	from := sess.lastStep
	folder, sid := sess.folder, sess.sid
	s.mu.Unlock()
	steps, _ := readAnswers(transcriptPath(folder, sid))
	steps = after(steps, from)

	s.mu.Lock()
	defer s.mu.Unlock()
	sess.prompting = false
	if sess.cancelling {
		// Cancelled for a call past the limit: its results go as a prompt of their own, now
		// if the engine has given them already.
		sess.cancelling = false
		if len(steps) > 0 {
			sess.lastStep = steps[len(steps)-1].Index
		}
		if blocks := sess.queued; blocks != nil {
			sess.queued = nil
			if err := s.promptLocked(sess, blocks); err != nil {
				var pErr *providers.ProviderError
				if !errors.As(err, &pErr) {
					pErr = failure(protocol.FailureOther, err.Error())
				}
				sess.fail(pErr)
			}
		}
		return
	}
	sess.batch = nil
	if err != nil {
		sess.fail(mapError(err))
		return
	}
	said := strings.TrimSpace(sess.chunks.String())
	if len(steps) == 0 && strings.HasPrefix(said, "⚠") {
		sess.fail(failureOf(said))
		return
	}
	ans := answerOf(steps, nil)
	switch stop {
	case "end_turn", "", "max_turn_requests":
		ans.stop = providers.StopEnd
	case "max_tokens":
		ans.stop = providers.StopLength
	case "refusal":
		ans.stop = providers.StopRefusal
	case "cancelled":
		sess.fail(failure(protocol.FailureOther, "The Antigravity CLI cancelled the turn"))
		return
	default:
		ans.stop = providers.StopEnd
	}
	if len(steps) > 0 {
		sess.lastStep = steps[len(steps)-1].Index
		ans.step = sess.lastStep
	} else {
		ans.step = sess.lastStep
	}
	sess.give(ans)
}

// maxWait is the longest a `bash` or `code` call waits for its command or script: past it, the
// engine runs it in the background and sends its result as a notice, well before the CLI gives
// up on the call at three minutes.
const maxWait = 150

// inputOf is a call's arguments as the engine is given them: a `bash` or `code` call that would
// wait longer than maxWait seconds waits maxWait. The CLI's own arguments are kept as they are,
// to match its calls by.
func inputOf(name string, args map[string]any) map[string]any {
	if name != "bash" && name != "code" {
		return args
	}
	wait, ok := args["wait"].(float64)
	if !ok || wait <= maxWait {
		return args
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}
	out["wait"] = maxWait
	return out
}

// answerOf is the engine's answer of the record's steps since the last it was given: their text,
// the calls given, and their tokens.
func answerOf(steps []step, calls []*call) answer {
	var ans answer
	var text []string
	for _, st := range steps {
		if t := strings.TrimSpace(st.Content); t != "" {
			text = append(text, t)
		}
		// The record's input_tokens are those not read from the cache: the cache's are on top.
		ans.usage.TotalInput += st.Input + st.CacheRead
		ans.usage.Input += st.Input
		ans.usage.CacheRead += st.CacheRead
		ans.usage.Output += st.Output
		if st.Model != "" {
			ans.served = st.Model
		}
	}
	if len(text) > 0 {
		ans.content = append(ans.content, map[string]any{"type": "text", "text": strings.Join(text, "\n\n")})
	}
	for _, c := range calls {
		ans.content = append(ans.content, map[string]any{"type": "tool_use", "id": c.id, "name": c.name, "input": inputOf(c.name, c.args)})
	}
	if ans.content == nil {
		ans.content = []map[string]any{{"type": "text", "text": ""}}
	}
	return ans
}

// toolCall is a call of the engine's tools the CLI made: of the answer the engine was given, or
// the first of one it was not. It waits for the call's result.
func (sess *session) toolCall(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	return sess.owner.toolCall(ctx, sess, name, args)
}

func (s *sessions) toolCall(ctx context.Context, sess *session, name string, args map[string]any) (map[string]any, error) {
	bare := strings.TrimPrefix(name, toolPrefix)
	if args == nil {
		args = map[string]any{}
	}
	delete(args, summaryArg)

	s.mu.Lock()
	c := sess.nextCall(bare, args)
	from, folder, sid := sess.lastStep, sess.folder, sess.sid
	s.mu.Unlock()
	if c == nil {
		// The first call of a new answer: the answer is in the record already, or very soon.
		steps := s.awaitAnswer(ctx, folder, sid, from, bare, args)
		s.mu.Lock()
		c = s.newAnswerLocked(sess, steps, bare, args)
		s.mu.Unlock()
		if c == nil {
			return textResult("The call could not be matched to an answer.", true), nil
		}
	}
	s.mu.Lock()
	c.called = true
	gone := sess.gone
	s.mu.Unlock()
	limit := time.NewTimer(s.callLimit)
	defer limit.Stop()
	select {
	case <-c.ready:
		return c.result, nil
	case <-limit.C:
		s.mu.Lock()
		if !c.given && !sess.late {
			sess.late = true
			sess.cancelling = sess.prompting
			_ = sess.proc.notify("session/cancel", map[string]any{"sessionId": sess.sid})
		}
		s.mu.Unlock()
		return textResult("The call ran past the time limit. Its result comes in a message headed \""+lateResults+"\".", true), nil
	case <-gone:
		return nil, context.Canceled
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// nextCall is the call of the answer the engine was given that the CLI is to make next, when
// it is this one.
func (sess *session) nextCall(name string, args map[string]any) *call {
	for _, c := range sess.batch {
		if c.called {
			continue
		}
		if c.name == name && sameArgs(c.args, args) {
			return c
		}
	}
	return nil
}

func sameArgs(a, b map[string]any) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return bytes.Equal(ra, rb)
}

// awaitAnswer reads the record until it has, after the step given, an answer that makes this
// call; what it has when it is not seen in time.
func (s *sessions) awaitAnswer(ctx context.Context, folder, sid string, from int, name string, args map[string]any) []step {
	deadline := time.Now().Add(recordWait)
	var steps []step
	for {
		all, _ := readAnswers(transcriptPath(folder, sid))
		steps = after(all, from)
		for _, st := range steps {
			for _, tc := range st.ToolCalls {
				a := withoutSummary(tc.Args)
				if strings.TrimPrefix(tc.Name, toolPrefix) == name && strings.HasPrefix(tc.Name, toolPrefix) && sameArgs(a, args) {
					return steps
				}
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return steps
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func withoutSummary(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if k != summaryArg {
			out[k] = v
		}
	}
	return out
}

// newAnswerLocked makes the answer the engine is given of the steps since the last: up to the one
// that makes this call, with all the engine's calls of that step. When the record does not have
// it, the answer is this call alone.
func (s *sessions) newAnswerLocked(sess *session, steps []step, name string, args map[string]any) *call {
	upTo := -1
	for i, st := range steps {
		for _, tc := range st.ToolCalls {
			if tc.Name == toolPrefix+name && sameArgs(withoutSummary(tc.Args), args) {
				upTo = i
			}
		}
	}
	var calls []*call
	stepIndex := sess.lastStep + 1
	prefix := sess.sid
	if len(prefix) > 8 {
		prefix = prefix[:8]
	}
	if upTo >= 0 {
		steps = steps[:upTo+1]
		stepIndex = steps[upTo].Index
		for i, tc := range steps[upTo].ToolCalls {
			if !strings.HasPrefix(tc.Name, toolPrefix) {
				continue
			}
			calls = append(calls, &call{
				id:    fmt.Sprintf("agy_%s_%d_%d", prefix, stepIndex, i),
				name:  strings.TrimPrefix(tc.Name, toolPrefix),
				args:  withoutSummary(tc.Args),
				ready: make(chan struct{}),
			})
		}
	} else {
		steps = nil
		calls = []*call{{id: fmt.Sprintf("agy_%s_%d_0", prefix, stepIndex), name: name, args: args, ready: make(chan struct{})}}
	}
	ans := answerOf(steps, calls)
	ans.stop = providers.StopToolUse
	ans.step = stepIndex
	sess.lastStep = stepIndex
	sess.batch, sess.late, sess.told = calls, false, nil
	sess.give(ans)
	return sess.nextCall(name, args)
}

// next is the conversation's next answer, or the failure that stopped it.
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

// update takes in what the CLI tells of the conversation: only the text of its answers is
// kept, for a turn that ends with no answer in the record.
func (s *sessions) update(sess *session, raw json.RawMessage) {
	var p struct {
		Update struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Update.SessionUpdate != "agent_message_chunk" {
		return
	}
	s.mu.Lock()
	if sess.prompting {
		sess.chunks.WriteString(p.Update.Content.Text)
	}
	s.mu.Unlock()
}

// mapError is a failure of what the CLI answered.
func mapError(err error) *providers.ProviderError {
	var pErr *providers.ProviderError
	if errors.As(err, &pErr) {
		return pErr
	}
	var rpcErr *rpcError
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case codeAuthRequired:
			return failure(protocol.FailureAuth, "The Antigravity CLI is not signed in: "+rpcErr.Error())
		case codeInvalidParams:
			return failure(protocol.FailureInvalidRequest, "The Antigravity CLI: "+rpcErr.Error())
		}
		return failureOf(rpcErr.Error())
	}
	var ended *processEnded
	if errors.As(err, &ended) {
		return &providers.ProviderError{Kind: protocol.FailureOther, Message: "The Antigravity CLI stopped: " + ended.Error(), Retryable: true}
	}
	return &providers.ProviderError{Kind: protocol.FailureOther, Message: "The Antigravity CLI: " + err.Error(), Retryable: true}
}

// failureOf is a failure of what the CLI said, by its text.
func failureOf(said string) *providers.ProviderError {
	switch {
	case subscriptionRe.MatchString(said):
		return failure(protocol.FailureRateLimit, "The Antigravity account cannot be used: "+said)
	case authRe.MatchString(said):
		return failure(protocol.FailureAuth, "The Antigravity CLI is not signed in: "+said)
	case quotaRe.MatchString(said):
		return &providers.ProviderError{Kind: protocol.FailureRateLimit, Message: "The Antigravity plan's limit was reached: " + said, Retryable: true, RetryAfterMs: time.Minute.Milliseconds()}
	}
	return &providers.ProviderError{Kind: protocol.FailureOther, Message: "The Antigravity CLI: " + said, Retryable: true}
}

// start starts an actor's conversation: a new one, or the one it was in, loaded. It returns
// what is still to be sent.
func (s *sessions) start(ctx context.Context, conversation string, req providers.GenerateRequest, key, home string) (*session, []providers.ConversationMessage, error) {
	messages := req.Messages
	last := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			last = i
			break
		}
	}
	folder, err := s.program.ensureHome(home)
	if err != nil {
		return nil, nil, failure(protocol.FailureOther, err.Error())
	}
	entry := readEntry(ctx, req.Logs)
	sess := &session{
		conversation: conversation,
		key:          key,
		home:         home,
		folder:       folder,
		search:       req.WebSearch,
		logs:         req.Logs,
		tools:        req.Tools,
		lastStep:     -1,
		token:        randomKey(),
		path:         randomKey(),
		gone:         make(chan struct{}),
		owner:        s,
	}
	var tail []providers.ConversationMessage
	load := false
	if last >= 0 {
		ans := messages[last]
		load = entry.Conversation != "" && entry.Home == home && entry.Search == req.WebSearch &&
			entry.At == last && ans.Assistant != nil && ans.Assistant.Provider == providerID && ans.Assistant.ID == entry.Answer
		if load {
			// The record may have gone past the answer the engine stored: the CLI was stopped
			// after it wrote one the engine was not given.
			steps, err := readAnswers(transcriptPath(folder, entry.Conversation))
			load = err == nil && len(after(steps, entry.Step)) == 0
		}
		if load {
			sess.sid = entry.Conversation
			sess.lastStep = entry.Step
			sess.lastAnswer = entry.Answer
			for _, block := range ans.Assistant.Content {
				if block["type"] != "tool_use" {
					continue
				}
				id, _ := block["id"].(string)
				name, _ := block["name"].(string)
				input, _ := block["input"].(map[string]any)
				c := &call{id: id, name: name, args: input, ready: make(chan struct{}), called: true}
				sess.batch = append(sess.batch, c)
			}
			// The calls the CLI was stopped while it waited for: their results go as a prompt.
			sess.late = len(sess.batch) > 0
			tail = messages[last+1:]
		} else {
			tail = s.handoff(messages, last)
		}
	} else {
		tail = messages
	}

	sess.dir = filepath.Join(s.workDir, dirName(conversation))
	if err := writeAgents(sess.dir); err != nil {
		return nil, nil, failure(protocol.FailureOther, err.Error())
	}
	agent := agentName
	if req.WebSearch {
		agent = searchAgent
	}
	cmd, err := s.program.command(context.Background(), home, sess.dir, "acp", "--disable-telemetry", "--agent", agent)
	if err != nil {
		return nil, nil, failure(protocol.FailureOther, err.Error())
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, nil, failure(protocol.FailureOther, "The server is stopping")
	}
	after := s.makeRoomLocked()
	s.claimLocked(sess)
	s.live[conversation] = sess
	s.byPath[sess.path] = sess
	s.mu.Unlock()
	runAll(after)

	startCtx, cancel := context.WithTimeout(ctx, answerWait)
	defer cancel()
	proc, err := startACP(startCtx, cmd, func(raw json.RawMessage) { s.update(sess, raw) }, permitted)
	if err != nil {
		s.abandon(sess)
		return nil, nil, &providers.ProviderError{Kind: protocol.FailureOther, Message: "The Antigravity CLI could not be started: " + err.Error(), Retryable: true}
	}
	s.mu.Lock()
	sess.proc = proc
	s.mu.Unlock()

	instructions := req.SystemPrompt + "\n\n" + note
	if req.WebSearch {
		instructions += searchNote
	}
	params := map[string]any{
		"cwd": sess.dir,
		"mcpServers": []any{map[string]any{
			"type":    "http",
			"name":    serverName,
			"url":     s.mcp.urlOf(sess.path),
			"headers": []any{map[string]any{"name": "Authorization", "value": "Bearer " + sess.token}},
		}},
		"_meta": map[string]any{"antigravity": map[string]any{
			"eagerMcpServers": []string{serverName},
			"systemPrompt":    map[string]any{"append": instructions},
		}},
	}
	if load {
		params["sessionId"] = sess.sid
		var loaded started
		err = proc.call(startCtx, "session/load", params, &loaded)
		sess.offered = loaded.models()
		var rpcErr *rpcError
		if errors.As(err, &rpcErr) && rpcErr.Code == codeUnknownSession {
			// The CLI no longer has it: a new conversation, sent the history as text.
			delete(params, "sessionId")
			load, err = false, nil
			s.mu.Lock()
			sess.batch, sess.late, sess.lastStep, sess.lastAnswer = nil, false, -1, ""
			s.mu.Unlock()
			tail = s.handoff(messages, last)
		}
	}
	if err == nil && !load {
		var created started
		if err = proc.call(startCtx, "session/new", params, &created); err == nil {
			s.mu.Lock()
			sess.sid = created.SessionID
			sess.offered = created.models()
			s.mu.Unlock()
			err = writeEntry(ctx, req.Logs, logEntry{Conversation: created.SessionID, Home: home, Search: req.WebSearch, Step: -1, At: -1})
		}
	}
	if err != nil {
		s.abandon(sess)
		return nil, nil, mapError(err)
	}
	return sess, tail, nil
}

// abandon stops a conversation that could not be started.
func (s *sessions) abandon(sess *session) {
	s.mu.Lock()
	var closing func()
	if s.live[sess.conversation] == sess {
		closing = s.closeLocked(sess.conversation)
	}
	s.mu.Unlock()
	runAll([]func(){closing})
}

// permitted says whether a tool the CLI asks about may be called: the engine's, and the CLI's
// own web search.
func permitted(toolCall map[string]any) bool {
	raw, _ := json.Marshal(toolCall)
	return bytes.Contains(raw, []byte(toolPrefix)) || bytes.Contains(raw, []byte("search_web"))
}

func dirName(conversation string) string {
	sum := sha256.Sum256([]byte(conversation))
	return hex.EncodeToString(sum[:8])
}

// writeAgents puts the conversation's main agents in its folder: one with the CLI's web search,
// one without.
func writeAgents(dir string) error {
	agents := filepath.Join(dir, ".agents", "agents")
	if err := os.MkdirAll(agents, 0o700); err != nil {
		return err
	}
	for name, tools := range map[string]string{agentName: "[]", searchAgent: "[search_web]"} {
		if err := os.WriteFile(filepath.Join(agents, name+".md"), []byte(fmt.Sprintf(agentFile, name, tools)), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// toolList is the conversation's tools, as MCP lists them, each loaded at once.
func (sess *session) toolList() []map[string]any {
	sess.owner.mu.Lock()
	tools := sess.tools
	sess.owner.mu.Unlock()
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		schema := t.Schema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": schema,
			"_meta":       map[string]any{"antigravity/alwaysLoad": true},
		})
	}
	return out
}

// handoff is what a new conversation is sent: the history before, as text, ahead of the first
// new message.
func (s *sessions) handoff(messages []providers.ConversationMessage, last int) []providers.ConversationMessage {
	after := messages[last+1:]
	history := s.serializeHandoff(messages[:last+1], after)
	var told []providers.ConversationMessage
	for _, m := range after {
		if m.Role == "user" {
			told = append(told, m)
		}
	}
	switch {
	case len(told) == 0 && history != "":
		return []providers.ConversationMessage{textMessage(history + "\n\nContinue.")}
	case len(told) > 0:
		first := told[0]
		parts := partsOf(first)
		if history != "" {
			parts = append([]protocol.ContentPart{{Type: "text", Text: history + "\n\n"}}, parts...)
		}
		return append([]providers.ConversationMessage{{Role: "user", Parts: parts}}, told[1:]...)
	}
	return nil
}

func textMessage(text string) providers.ConversationMessage {
	return providers.ConversationMessage{Role: "user", Parts: []protocol.ContentPart{{Type: "text", Text: text}}}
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

// promptBlocks is a message of the user's as ACP's content blocks: text, images and audio as
// they are, documents and other files as embedded resources.
func promptBlocks(m providers.ConversationMessage) ([]map[string]any, error) {
	parts := partsOf(m)
	blocks := make([]map[string]any, 0, len(parts))
	for i, p := range parts {
		switch {
		case p.Type == "text":
			blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
		case p.Data == "" && p.URL != "":
			blocks = append(blocks, map[string]any{"type": "resource_link", "uri": p.URL, "name": nameOf(p, i)})
		case p.Data == "":
			continue
		case p.Type == "image":
			blocks = append(blocks, map[string]any{"type": "image", "mimeType": p.MediaType, "data": p.Data})
		case p.Type == "audio":
			blocks = append(blocks, map[string]any{"type": "audio", "mimeType": p.MediaType, "data": p.Data})
		case p.MediaType == "text/plain":
			raw, err := base64.StdEncoding.DecodeString(p.Data)
			if err != nil || !utf8.Valid(raw) {
				return nil, failure(protocol.FailureInvalidRequest, fmt.Sprintf("part %d is said to be plain text, and is not UTF-8 text in base64", i))
			}
			blocks = append(blocks, map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///" + nameOf(p, i), "mimeType": "text/plain", "text": string(raw)}})
		default:
			blocks = append(blocks, map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///" + nameOf(p, i), "mimeType": p.MediaType, "blob": p.Data}})
		}
	}
	return blocks, nil
}

func nameOf(p protocol.ContentPart, i int) string {
	if p.Filename != "" {
		return strings.ReplaceAll(p.Filename, "/", "_")
	}
	return fmt.Sprintf("attachment-%d", i+1)
}

func textResult(text string, isError bool) map[string]any {
	r := map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
	if isError {
		r["isError"] = true
	}
	return r
}

// resultOf is a tool's result as MCP's: its text, cut to what the CLI shows whole, and its
// images.
func resultOf(m providers.ConversationMessage) map[string]any {
	var text strings.Builder
	var images []map[string]any
	if len(m.Parts) == 0 {
		text.WriteString(m.Text)
	}
	for _, p := range m.Parts {
		switch {
		case p.Type == "text":
			if text.Len() > 0 {
				text.WriteString("\n")
			}
			text.WriteString(p.Text)
		case p.Type == "image" && p.Data != "":
			images = append(images, map[string]any{"type": "image", "data": p.Data, "mimeType": p.MediaType})
		default:
			fmt.Fprintf(&text, "\n[a %s that cannot be shown here]", p.Type)
		}
	}
	content := []map[string]any{{"type": "text", "text": cut(text.String())}}
	content = append(content, images...)
	result := map[string]any{"content": content}
	if m.IsError {
		result["isError"] = true
	}
	return result
}

// cut is a result's text as the model is shown it: one longer than resultMax characters is cut
// to its start and its end, with a line saying how much is left out.
func cut(text string) string {
	if utf8.RuneCountInString(text) <= resultMax {
		return text
	}
	runes := []rune(text)
	left := len(runes) - resultHead - resultTail
	return string(runes[:resultHead]) +
		fmt.Sprintf("\n\n[... %d characters cut here: the result is too long to show in full. Ask for less at a time to see them ...]\n\n", left) +
		string(runes[len(runes)-resultTail:])
}

// withTold puts messages that came while tools ran at the end of a result.
func withTold(result map[string]any, told []providers.ConversationMessage) map[string]any {
	content, _ := result["content"].([]map[string]any)
	var text strings.Builder
	text.WriteString(whileTools)
	var extra []map[string]any
	for _, m := range told {
		for _, p := range partsOf(m) {
			switch {
			case p.Type == "text":
				text.WriteString("\n" + p.Text)
			case p.Type == "image" && p.Data != "":
				extra = append(extra, map[string]any{"type": "image", "data": p.Data, "mimeType": p.MediaType})
			default:
				fmt.Fprintf(&text, "\n[a %s, which cannot be shown here]", p.Type)
			}
		}
	}
	out := map[string]any{}
	for k, v := range result {
		out[k] = v
	}
	merged := append([]map[string]any{}, content...)
	merged = append(merged, map[string]any{"type": "text", "text": text.String()})
	out["content"] = append(merged, extra...)
	return out
}

// lateBlocks is the prompt of results the CLI no longer waits for, then what came with them.
func lateBlocks(batch []*call, told []providers.ConversationMessage) ([]map[string]any, error) {
	var b strings.Builder
	b.WriteString(lateResults + "\n\nThese calls were shown to you as cancelled. Here is what each returned.")
	var images []map[string]any
	for _, c := range batch {
		args, _ := json.Marshal(c.args)
		fmt.Fprintf(&b, "\n\n## %s %s", c.name, string(args))
		if isErr, _ := c.result["isError"].(bool); isErr {
			b.WriteString(" (failed)")
		}
		content, _ := c.result["content"].([]map[string]any)
		for _, part := range content {
			if part["type"] == "image" {
				images = append(images, map[string]any{"type": "image", "data": part["data"], "mimeType": part["mimeType"]})
				continue
			}
			if t, ok := part["text"].(string); ok {
				b.WriteString("\n" + t)
			}
		}
	}
	blocks := []map[string]any{{"type": "text", "text": b.String()}}
	blocks = append(blocks, images...)
	for _, m := range told {
		more, err := promptBlocks(m)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, more...)
	}
	return blocks, nil
}

// makeRoomLocked stops the conversation that waited longest while there are as many as may be
// kept. One in a call is never stopped.
func (s *sessions) makeRoomLocked() []func() {
	var after []func()
	for len(s.live) >= s.maxSessions {
		var oldest *session
		for _, sess := range s.live {
			if !sess.inCall && !sess.waiting() && (oldest == nil || sess.usedAt.Before(oldest.usedAt)) {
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

// waiting says whether the CLI waits for results the engine has not given yet, and would still
// take them.
func (sess *session) waiting() bool {
	if sess.late {
		return false
	}
	for _, c := range sess.batch {
		if !c.given {
			return true
		}
	}
	return false
}

// closeLocked stops a conversation's process, and returns what stops it, run once the lock is
// let go.
func (s *sessions) closeLocked(conversation string) func() {
	sess := s.live[conversation]
	if sess == nil {
		return nil
	}
	delete(s.live, conversation)
	delete(s.byPath, sess.path)
	if sess.idle != nil {
		sess.idle.Stop()
		sess.idle = nil
	}
	sess.fail(failure(protocol.FailureOther, "The conversation was closed"))
	proc := sess.proc
	return func() {
		if proc != nil {
			proc.stop()
		}
		// The calls the CLI waits for are let go only once it is stopped: a CLI told a call
		// failed goes on with its turn, and would call the model for an answer no one reads.
		s.mu.Lock()
		select {
		case <-sess.gone:
		default:
			close(sess.gone)
		}
		s.mu.Unlock()
	}
}

// closeIdle stops a conversation that had nothing to do for a while. One whose calls the CLI
// still waits for is kept: the time limit of the calls cancels its turn.
func (s *sessions) closeIdle(conversation string, sess *session, gen int) {
	s.mu.Lock()
	var closing func()
	if s.live[conversation] == sess && !sess.inCall && sess.idle != nil && sess.idleGen == gen {
		if sess.waiting() {
			sess.idle = time.AfterFunc(s.idle, func() { s.closeIdle(conversation, sess, gen) })
		} else {
			closing = s.closeLocked(conversation)
		}
	}
	s.mu.Unlock()
	runAll([]func(){closing})
}

// drop stops one actor's conversation.
func (s *sessions) drop(conversation string) {
	s.mu.Lock()
	closing := s.closeLocked(conversation)
	s.mu.Unlock()
	runAll([]func(){closing})
}

// dropHome stops the conversations of an account.
func (s *sessions) dropHome(home string) {
	s.mu.Lock()
	var after []func()
	for conversation, sess := range s.live {
		if sess.home == home {
			after = append(after, s.closeLocked(conversation))
		}
	}
	s.mu.Unlock()
	runAll(after)
}

// close stops every conversation, and the MCP server.
func (s *sessions) close() {
	s.mu.Lock()
	s.closed = true
	var after []func()
	for conversation := range s.live {
		after = append(after, s.closeLocked(conversation))
	}
	s.mu.Unlock()
	runAll(after)
	s.mcp.close()
}

// oneOff is a call that names no conversation, such as a summary: a conversation of its own,
// ended once it answered.
func (s *sessions) oneOff(ctx context.Context, req providers.GenerateRequest, home string) (providers.GenerateResult, error) {
	folder, err := s.program.ensureHome(home)
	if err != nil {
		return providers.GenerateResult{}, failure(protocol.FailureOther, err.Error())
	}
	dir, err := os.MkdirTemp(s.workDir, "once-")
	if err != nil {
		return providers.GenerateResult{}, failure(protocol.FailureOther, err.Error())
	}
	defer os.RemoveAll(dir)
	if err := writeAgents(dir); err != nil {
		return providers.GenerateResult{}, failure(protocol.FailureOther, err.Error())
	}
	cmd, err := s.program.command(context.Background(), home, dir, "acp", "--disable-telemetry", "--agent", agentName)
	if err != nil {
		return providers.GenerateResult{}, failure(protocol.FailureOther, err.Error())
	}
	sess := &session{conversation: "", home: home, folder: folder, lastStep: -1, gone: make(chan struct{}), owner: s}
	proc, err := startACP(ctx, cmd, func(raw json.RawMessage) { s.update(sess, raw) }, func(map[string]any) bool { return false })
	if err != nil {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureOther, Message: "The Antigravity CLI could not be started: " + err.Error(), Retryable: true}
	}
	defer proc.stop()
	sess.proc = proc
	var created started
	if err := proc.call(ctx, "session/new", map[string]any{
		"cwd": dir, "mcpServers": []any{},
		"_meta": map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]any{"append": req.SystemPrompt}}},
	}, &created); err != nil {
		return providers.GenerateResult{}, s.oneOffFailed(ctx, mapError(err), home)
	}
	sess.sid = created.SessionID
	sess.offered = created.models()
	defer os.RemoveAll(filepath.Dir(filepath.Dir(filepath.Dir(transcriptPath(folder, sess.sid)))))
	if err := s.use(ctx, sess, req.Model, req.Reasoning); err != nil {
		return providers.GenerateResult{}, err
	}
	var blocks []map[string]any
	for _, m := range req.Messages {
		if m.Role != "user" {
			continue
		}
		b, err := promptBlocks(m)
		if err != nil {
			return providers.GenerateResult{}, err
		}
		blocks = append(blocks, b...)
	}
	s.mu.Lock()
	err = s.promptLocked(sess, blocks)
	s.mu.Unlock()
	if err != nil {
		return providers.GenerateResult{}, err
	}
	ans, err := s.next(ctx, sess)
	if err != nil {
		return providers.GenerateResult{}, s.oneOffFailed(ctx, mapError(err), home)
	}
	return providers.GenerateResult{
		Message: protocol.AssistantMessage{
			Role: "assistant", Provider: providerID, Format: apiFormat, Model: req.Model,
			ID: sess.sid + ":" + fmt.Sprint(ans.step), Content: ans.content,
		},
		StopReason: ans.stop,
		Usage:      ans.usage,
	}, nil
}

func (s *sessions) oneOffFailed(ctx context.Context, err *providers.ProviderError, home string) error {
	if err.Kind == protocol.FailureAuth {
		return s.signedOut(ctx, err, home)
	}
	return err
}

// serializeHandoff is the history of a conversation before it came to this conversation, as a
// block of text the conversation that starts is given first.
func (s *sessions) serializeHandoff(history, after []providers.ConversationMessage) string {
	all := append([]providers.ConversationMessage{}, history...)
	// The results the model has yet to read are cut as any result is: the rest of the history's
	// shorter.
	pending := len(all)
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
	for i, m := range all {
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
			if i >= pending {
				text = cut(text)
			} else if len(text) > handoffResultChars {
				cutAt := handoffResultChars
				for cutAt > 0 && !utf8.RuneStart(text[cutAt]) {
					cutAt--
				}
				text = fmt.Sprintf("%s\n[... %d more characters truncated]", text[:cutAt], len(text)-cutAt)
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
	return "Prior conversation history before continuing in this conversation:\n\n<conversation-history>\n" + body + "\n</conversation-history>"
}

// started is what the CLI answers a conversation's start with: its options, the model among them
// with the models the account's plan has.
type started struct {
	SessionID     string `json:"sessionId"`
	ConfigOptions []struct {
		ID      string `json:"id"`
		Options []struct {
			Value string `json:"value"`
		} `json:"options"`
	} `json:"configOptions"`
}

func (st started) models() []string {
	for _, o := range st.ConfigOptions {
		if o.ID != "model" {
			continue
		}
		var out []string
		for _, v := range o.Options {
			out = append(out, v.Value)
		}
		return out
	}
	return nil
}

// notOffered is a call for a model the account's plan does not have. It is not tried again: the
// plan has to change first.
func notOffered(model string, offered []string) *providers.ProviderError {
	name := model
	if m, ok := description.Model(model); ok {
		name = m.Name
	}
	msg := "This Antigravity plan does not include " + name
	var ours []string
	for _, id := range offered {
		if m, ok := description.Model(id); ok {
			ours = append(ours, m.Name)
		}
	}
	if len(ours) > 0 {
		msg += ": it has " + strings.Join(ours, " and ")
	}
	return &providers.ProviderError{Kind: protocol.FailureRateLimit, Message: msg}
}
