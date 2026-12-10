package engine

// `code`: a script the model wrote, run in the executors.CodeRunner's isolated VM ([HAR-008], [HAR-025]).
//
// The VM runs a script the same way every time: its clock and its random numbers are given to it,
// and it only moves when it is handed the result of a call. So a script survives an engine restart
// ([HAR-026]):
//
//   - what a script is run with (start time, seed, the tools it can call) is stored before it
//     first runs;
//   - every call it makes is stored before the call is made, and the result is stored with its
//     place among the script's results;
//   - after a restart the script runs again from the top and is handed the stored results in that
//     order. It makes the calls it made before, which are not made again, and goes on from where
//     it was.
//
// A call that was under way when the engine stopped is made again when that is safe (engine
// functions, and tools marked retrySafe). When it is not, the script is told the call failed, and
// that it may or may not have run.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/mcp"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	// codeMaxCalls is how many calls one script may make.
	codeMaxCalls = 10_000
	// codeAtOnce is how many calls of one script are under way at once. More wait their turn.
	codeAtOnce = 16
	// codeDefaultTimeout is how long a script may run when its call does not say.
	codeDefaultTimeout = 60 * time.Second
	// codeShownChars is the most of a script's ending shown to the model.
	codeShownChars = 30_000
	// codeMaxImages and codeImageBytes bound the images a script shows with image().
	codeMaxImages  = 5
	codeImageBytes = 5 << 20
)

// Engine functions a script can call besides its tools.
const (
	codeSearchTools  = "searchTools"
	codeDescribeTool = "describeTool"
	codeSleep        = "sleep"
	codeResultOf     = "resultOf"
	codeLogsOf       = "logsOf"
	codeListServers  = "listServers"
	codeStoreGet     = "store.get"
	codeStoreSet     = "store.set"
	codeStoreDelete  = "store.delete"
	codeStoreList    = "store.list"
)

// codeCatalogTool is one tool a script can call, as it was when the script started.
type codeCatalogTool struct {
	JS          string         `json:"js"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema,omitempty"`
	RetrySafe   bool           `json:"retrySafe,omitempty"`
	Server      string         `json:"server,omitempty"` // for an MCP server's tool
	Tool        string         `json:"tool,omitempty"`   // the server's own name for it
}

type codeDownServer struct {
	Server string `json:"server"`
	Reason string `json:"reason"`
}

// codeCatalog is what there is for a script to call, as it was when the script started.
type codeCatalog struct {
	Tools   []codeCatalogTool `json:"tools"`
	Servers []mcp.ServerInfo  `json:"servers,omitempty"`
	Down    []codeDownServer  `json:"down,omitempty"`
	MCP     bool              `json:"mcp,omitempty"`

	indexOnce sync.Once
	byName    map[string]*codeCatalogTool
}

func (c *codeCatalog) buildIndex() {
	c.byName = make(map[string]*codeCatalogTool, len(c.Tools)*2)
	for i := range c.Tools {
		t := &c.Tools[i]
		if _, exists := c.byName[t.Name]; !exists {
			c.byName[t.Name] = t
		}
		if _, exists := c.byName[t.JS]; !exists {
			c.byName[t.JS] = t
		}
	}
}

func (c *codeCatalog) find(name string) *codeCatalogTool {
	c.indexOnce.Do(c.buildIndex)
	return c.byName[strings.TrimPrefix(name, "tools.")]
}

func (c *codeCatalog) globals() []executors.CodeGlobal {
	g := []executors.CodeGlobal{
		{Name: codeSearchTools, Spread: true},
		{Name: codeDescribeTool},
		{Name: codeSleep},
		{Name: codeResultOf},
		{Name: codeLogsOf},
		{Name: codeStoreGet},
		{Name: codeStoreSet, Spread: true},
		{Name: codeStoreDelete},
		{Name: codeStoreList},
	}
	if c.MCP {
		g = append(g, executors.CodeGlobal{Name: codeListServers})
	}
	return g
}

func isCodeGlobal(name string) bool {
	switch name {
	case codeSearchTools, codeDescribeTool, codeSleep, codeResultOf, codeLogsOf, codeListServers,
		codeStoreGet, codeStoreSet, codeStoreDelete, codeStoreList:
		return true
	}
	return false
}

// codeIdentifier makes a tool name a JavaScript identifier.
func codeIdentifier(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == '_' || r == '$' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	if s == "" || (s[0] >= '0' && s[0] <= '9') {
		s = "_" + s
	}
	return s
}

func codeSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// buildCodeCatalog lists what a script of actor can call: all of the agent's tools, then the tools
// of the actor's MCP servers, asked for now.
func (h *Harness) buildCodeCatalog(ctx context.Context, actor *ActorRecord, dep *agents.DeploymentRecord) *codeCatalog {
	cat := &codeCatalog{MCP: dep.Definition.MCP}
	taken := map[string]bool{}
	unique := func(wanted string) string {
		js := wanted
		for n := 2; taken[js]; n++ {
			js = fmt.Sprintf("%s_%d", wanted, n)
		}
		taken[js] = true
		return js
	}
	for _, t := range dep.Definition.Tools {
		cat.Tools = append(cat.Tools, codeCatalogTool{
			JS: unique(codeIdentifier(t.Name)), Name: t.Name, Description: t.Description, Schema: t.Schema, RetrySafe: t.RetrySafe,
		})
	}
	if !dep.Definition.MCP {
		return cat
	}
	mcps, err := h.store.ListActorMCPs(ctx, actor.ID)
	if err != nil {
		return cat
	}
	host := &actorCodeHost{h: h, actor: actor, dep: dep}
	type mcpListRes struct {
		tools []mcp.Tool
		err   error
	}
	results := make([]mcpListRes, len(mcps))
	if h.mcp != nil && len(mcps) > 0 {
		var wg sync.WaitGroup
		for i, m := range mcps {
			wg.Add(1)
			go func(idx int, rec ActorMCPRecord) {
				defer wg.Done()
				tools, lErr := h.mcp.ListTools(ctx, rec.URL, host.unsealHeaders(rec.SealedHeaders))
				results[idx] = mcpListRes{tools: tools, err: lErr}
			}(i, m)
		}
		wg.Wait()
	}
	for i, m := range mcps {
		cat.Servers = append(cat.Servers, mcp.ServerInfo{Name: m.Name, Description: derefStr(m.Description)})
		if h.mcp == nil {
			cat.Down = append(cat.Down, codeDownServer{Server: m.Name, Reason: "MCP client unavailable"})
			continue
		}
		if results[i].err != nil {
			cat.Down = append(cat.Down, codeDownServer{Server: m.Name, Reason: results[i].err.Error()})
			continue
		}
		for _, mt := range results[i].tools {
			js := unique("mcp__" + codeSafe(m.Name) + "__" + codeSafe(mt.Name))
			cat.Tools = append(cat.Tools, codeCatalogTool{
				JS: js, Name: js, Description: mt.Description, Schema: mt.Schema, Server: m.Name, Tool: mt.Name,
			})
		}
	}
	return cat
}

// codeEnded is how a script ended, as the engine reports and keeps it.
type codeEnded struct {
	end      executors.CodeEnd
	notes    []string
	diverged string // why the script could not be continued after a restart
	lost     bool   // the engine is going away: the script is run again by the next one
	calls    int    // tool calls it made
	finished int    // of which finished
}

// codeScriptJob is one script to run (or run again) for actor.
type codeScriptJob struct {
	actor   *ActorRecord
	agent   *agents.AgentRecord
	dep     *agents.DeploymentRecord
	bundle  string
	key     string // task ID, or "<schedule>/r<run>"
	callID  string // the model's tool call that started it, if any
	script  string
	timeout time.Duration
}

type codeDelivery struct {
	id      int
	at      int64
	outcome executors.CodeOutcome
}

// runCodeScript runs a script to its end, journaling every call so that it can be replayed after
// a restart. ctx ends the script: as stopped, or as lost when the engine is closing.
func (h *Harness) runCodeScript(ctx context.Context, job codeScriptJob) codeEnded {
	if h.code == nil {
		return codeEnded{end: executors.CodeEnd{ErrKind: executors.CodeErrSandbox, ErrMessage: "code runner unavailable"}}
	}
	actorID := job.actor.ID
	closing := func() bool { return ctx.Err() != nil && h.isClosing() }

	rec, err := h.store.GetCodeScript(ctx, actorID, job.key)
	if errors.Is(err, kit.ErrNotFound) {
		cat := h.buildCodeCatalog(ctx, job.actor, job.dep)
		raw, _ := json.Marshal(cat)
		var seed [4]byte
		_, _ = rand.Read(seed[:])
		fresh := CodeScriptRecord{
			ActorID: actorID, Key: job.key, CallID: job.callID,
			StartedAt: h.now().UnixMilli(), Seed: binary.LittleEndian.Uint32(seed[:]), Catalog: raw,
		}
		if err = h.store.StartCodeScript(ctx, fresh); err == nil {
			rec, err = h.store.GetCodeScript(ctx, actorID, job.key)
		}
	}
	if err != nil {
		if closing() {
			return codeEnded{lost: true}
		}
		return codeEnded{end: executors.CodeEnd{ErrKind: executors.CodeErrSandbox, ErrMessage: "the script could not be stored: " + err.Error()}}
	}
	var cat codeCatalog
	_ = json.Unmarshal(rec.Catalog, &cat)

	stored, err := h.store.ListCodeCalls(ctx, actorID, job.key)
	if err != nil {
		if closing() {
			return codeEnded{lost: true}
		}
		return codeEnded{end: executors.CodeEnd{ErrKind: executors.CodeErrSandbox, ErrMessage: err.Error()}}
	}

	host := &actorCodeHost{h: h, actor: job.actor, agent: job.agent, dep: job.dep, bundle: job.bundle}
	mcpCache := map[string]cachedMCPServer{}
	if cat.MCP && h.mcp != nil {
		if mcps, mErr := h.store.ListActorMCPs(ctx, actorID); mErr == nil {
			for _, m := range mcps {
				mcpCache[m.Name] = cachedMCPServer{url: m.URL, headers: host.unsealHeaders(m.SealedHeaders)}
			}
		}
	}

	d := &codeDriver{
		h: h, job: job, cat: &cat, rec: rec, host: host, mcpCache: mcpCache,
		rows:    map[int]*CodeCallRecord{},
		waiting: map[int]codeDelivery{},
		issued:  map[int]bool{},
		nextSeq: 1,
		sem:     make(chan struct{}, codeAtOnce),
		wake:    make(chan struct{}, 1),
	}
	for i := range stored {
		row := stored[i]
		d.rows[row.ID] = &row
		if row.DoneSeq > 0 {
			var out executors.CodeOutcome
			_ = json.Unmarshal(row.Outcome, &out)
			d.waiting[row.DoneSeq] = codeDelivery{id: row.ID, at: row.DoneAt, outcome: out}
			if row.DoneSeq > d.lastSeq {
				d.lastSeq = row.DoneSeq
			}
		}
	}

	// Its time counts from when it first started, whatever happened to the engine since.
	timeout := job.timeout
	if timeout <= 0 {
		timeout = codeDefaultTimeout
	}
	left := remainingDuration(rec.StartedAt, timeout, h.now().UnixMilli())
	if left < time.Millisecond {
		left = time.Millisecond
	}

	tools := make([]executors.CodeTool, 0, len(cat.Tools))
	for _, t := range cat.Tools {
		tools = append(tools, executors.CodeTool{Name: t.Name, JS: t.JS, Description: t.Description})
	}
	var abortCtx context.Context
	abortCtx, d.abort = context.WithCancel(ctx)
	defer d.abort()

	run, err := h.code.Start(abortCtx, executors.CodeStart{
		Script: job.script, StartedAt: rec.StartedAt, Seed: rec.Seed,
		Tools: tools, Globals: cat.globals(), Timeout: left,
	}, func(c executors.CodeCall) {
		// Not from inside the VM's own step, and after what was stored before it.
		d.enqueue(func() { d.called(abortCtx, c) })
	})
	if err != nil {
		return codeEnded{end: executors.CodeEnd{ErrKind: executors.CodeErrSandbox, ErrMessage: err.Error()}}
	}
	// What the script asks for before this is queued, and handled once the journal runs.
	d.run = run
	go d.journalLoop()

	select {
	case <-run.Done():
	case <-ctx.Done():
		run.Stop()
		<-run.Done()
	}
	end := run.End()
	// Calls it left under way are not waited for; everything it did is stored before it is said
	// to have ended.
	d.abort()
	d.stopJournal()

	if closing() {
		return codeEnded{lost: true}
	}
	out := codeEnded{end: end, diverged: d.diverged}
	for _, row := range d.rows {
		if isCodeGlobal(row.Name) {
			continue
		}
		out.calls++
		if row.DoneSeq > 0 {
			out.finished++
		}
	}
	if !end.OK && (end.ErrKind == executors.CodeErrAborted || end.ErrKind == executors.CodeErrTimeout) && out.calls > 0 {
		under := out.calls - out.finished
		note := fmt.Sprintf("[stopped part way: %d of its %d calls had finished", out.finished, out.calls)
		if under > 0 {
			note += fmt.Sprintf(", and %d were under way and may still be done", under)
		}
		out.notes = append(out.notes, note+"]")
	}
	if !end.OK && end.ErrKind == executors.CodeErrScript {
		// It may have failed for a tool of a server that was away when it started.
		for _, down := range cat.Down {
			if strings.Contains(end.ErrMessage, "mcp__"+codeSafe(down.Server)+"__") {
				out.notes = append(out.notes, fmt.Sprintf("Note: the MCP server %s could not be reached when the script started, so its tools were not there (%s).", down.Server, down.Reason))
			}
		}
	}
	return out
}

type cachedMCPServer struct {
	url     string
	headers map[string]string
}

// codeDriver is the engine's side of one running script. Its state is touched only from the
// journal goroutine, one thing at a time, in the order things happened.
type codeDriver struct {
	h        *Harness
	job      codeScriptJob
	cat      *codeCatalog
	rec      *CodeScriptRecord
	host     *actorCodeHost
	mcpCache map[string]cachedMCPServer
	run      executors.CodeRun
	abort    context.CancelFunc
	sem      chan struct{}

	qmu   sync.Mutex
	queue []func()
	wake  chan struct{}
	quit  bool

	rows     map[int]*CodeCallRecord
	waiting  map[int]codeDelivery // stored results the VM has not been handed yet, by seq
	issued   map[int]bool
	nextSeq  int
	lastSeq  int
	diverged string
	stopped  bool
}

func (d *codeDriver) enqueue(fn func()) {
	d.qmu.Lock()
	if d.quit {
		d.qmu.Unlock()
		return
	}
	d.queue = append(d.queue, fn)
	d.qmu.Unlock()
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *codeDriver) journalLoop() {
	for {
		d.qmu.Lock()
		batch := d.queue
		d.queue = nil
		quit := d.quit
		d.qmu.Unlock()
		for _, fn := range batch {
			fn()
		}
		if quit && len(batch) == 0 {
			return
		}
		if len(batch) == 0 {
			<-d.wake
		}
	}
}

// stopJournal runs what is queued, then stops the journal: nothing after is stored.
func (d *codeDriver) stopJournal() {
	done := make(chan struct{})
	d.enqueue(func() {
		d.stopped = true
		close(done)
	})
	<-done
	d.qmu.Lock()
	d.quit = true
	d.qmu.Unlock()
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// fail ends the script: it cannot be continued.
func (d *codeDriver) fail(why string) {
	if d.diverged == "" {
		d.diverged = why
	}
	d.run.Stop()
}

// hand gives the VM every stored result it is ready for, in their order.
func (d *codeDriver) hand() {
	for {
		next, ok := d.waiting[d.nextSeq]
		if !ok || !d.issued[next.id] {
			return
		}
		delete(d.waiting, d.nextSeq)
		if err := d.run.Deliver(d.nextSeq, next.at, next.id, next.outcome); err != nil {
			d.fail("it could not be handed a result it had before: " + err.Error())
			return
		}
		d.nextSeq++
	}
}

// finish stores a call's result with its place, and hands it on.
func (d *codeDriver) finish(id int, outcome executors.CodeOutcome) {
	if d.stopped || d.diverged != "" {
		return
	}
	at := d.h.now().UnixMilli()
	seq := d.lastSeq + 1
	raw, _ := json.Marshal(outcome)
	if err := d.h.store.FinishCodeCall(context.Background(), d.job.actor.ID, d.job.key, id, seq, at, raw); err != nil {
		d.fail("the engine failed to store one of its results: " + err.Error())
		return
	}
	d.lastSeq = seq
	if row := d.rows[id]; row != nil {
		row.DoneSeq, row.DoneAt, row.Outcome = seq, at, raw
	}
	d.waiting[seq] = codeDelivery{id: id, at: at, outcome: outcome}
	d.hand()
}

// called is the script making a call: one it made before, or a new one.
func (d *codeDriver) called(ctx context.Context, c executors.CodeCall) {
	if d.stopped || d.diverged != "" {
		return
	}
	d.issued[c.ID] = true
	args := "null"
	if c.Args != nil {
		args = string(c.Args)
	}
	if before := d.rows[c.ID]; before != nil {
		if before.Name != c.Name || before.Args != args {
			d.fail(fmt.Sprintf("its call number %d was %s before, and is %s now", c.ID, before.Name, c.Name))
			return
		}
		if before.DoneSeq > 0 {
			d.hand()
			return
		}
		// It was under way when the engine stopped.
		if before.RetrySafe {
			d.make(ctx, c, before.StartedAt)
		} else {
			d.finish(c.ID, executors.CodeOutcome{Message: fmt.Sprintf("The call of %s was cut off when the engine stopped. It may or may not have run.", c.Name)})
		}
		return
	}
	if c.ID > codeMaxCalls {
		// Reject over-limit calls without persisting unbounded DB/memory rows.
		if c.ID > codeMaxCalls+100 {
			d.fail(fmt.Sprintf("A script may make %d calls, and this one kept calling after the limit", codeMaxCalls))
			return
		}
		at := d.h.now().UnixMilli()
		seq := d.lastSeq + 1
		d.lastSeq = seq
		d.waiting[seq] = codeDelivery{
			id:      c.ID,
			at:      at,
			outcome: executors.CodeOutcome{Message: fmt.Sprintf("A script may make %d calls, and this one has", codeMaxCalls)},
		}
		d.hand()
		return
	}
	retrySafe := c.Global
	if !c.Global {
		if t := d.cat.find(c.Name); t != nil {
			retrySafe = t.RetrySafe
		}
	}
	row := &CodeCallRecord{ID: c.ID, Name: c.Name, Args: args, RetrySafe: retrySafe, StartedAt: d.h.now().UnixMilli()}
	// Stored before it is made.
	if err := d.h.store.AddCodeCall(context.Background(), d.job.actor.ID, d.job.key, *row); err != nil {
		d.fail("the engine failed to store one of its calls: " + err.Error())
		return
	}
	d.rows[c.ID] = row
	d.make(ctx, c, row.StartedAt)
}

// make makes a call once fewer than codeAtOnce calls of the script are under way.
func (d *codeDriver) make(ctx context.Context, c executors.CodeCall, startedAt int64) {
	go func() {
		select {
		case d.sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		outcome := d.answer(ctx, c, startedAt)
		<-d.sem
		// A script that was stopped is told nothing more.
		if ctx.Err() != nil {
			return
		}
		d.enqueue(func() { d.finish(c.ID, outcome) })
	}()
}

func codeOK(v any) executors.CodeOutcome {
	raw, err := json.Marshal(v)
	if err != nil {
		return executors.CodeOutcome{Message: err.Error()}
	}
	return executors.CodeOutcome{OK: true, Value: raw}
}

func codeFail(format string, args ...any) executors.CodeOutcome {
	return executors.CodeOutcome{Message: fmt.Sprintf(format, args...)}
}

// answer makes a call, and returns what the script is told of it.
func (d *codeDriver) answer(ctx context.Context, c executors.CodeCall, startedAt int64) executors.CodeOutcome {
	h := d.h
	host := d.host
	if host == nil {
		host = &actorCodeHost{h: h, actor: d.job.actor, agent: d.job.agent, dep: d.job.dep, bundle: d.job.bundle}
	}
	if c.Global {
		switch c.Name {
		case codeSearchTools:
			var args []json.RawMessage
			_ = json.Unmarshal(c.Args, &args)
			var query string
			if len(args) == 0 || json.Unmarshal(args[0], &query) != nil {
				return codeFail("searchTools takes a query, as text")
			}
			var opts struct {
				Limit  int    `json:"limit"`
				Server string `json:"server"`
			}
			if len(args) > 1 {
				_ = json.Unmarshal(args[1], &opts)
			}
			return codeOK(searchCatalog(d.cat, query, opts.Server, opts.Limit))
		case codeDescribeTool:
			var name string
			_ = json.Unmarshal(c.Args, &name)
			t := d.cat.find(name)
			if t == nil {
				return executors.CodeOutcome{OK: true, Value: json.RawMessage("null")}
			}
			return codeOK(t.described())
		case codeListServers:
			servers := d.cat.Servers
			if servers == nil {
				servers = []mcp.ServerInfo{}
			}
			return codeOK(servers)
		case codeSleep:
			var seconds float64
			if json.Unmarshal(c.Args, &seconds) != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
				return codeFail("sleep takes a number of seconds, 0 or more")
			}
			// Guard against int64 time.Duration overflow (max ~292 years; cap at 1 year per sleep).
			const maxSleepSeconds = 365 * 24 * 3600
			if seconds > maxSleepSeconds {
				seconds = maxSleepSeconds
			}
			// Counted from when it was first asked for, which may have been before a restart.
			left := remainingDuration(startedAt, time.Duration(seconds*float64(time.Second)), h.now().UnixMilli())
			if left > 0 {
				timer := time.NewTimer(left)
				select {
				case <-timer.C:
				case <-ctx.Done():
				}
				timer.Stop()
			}
			return executors.CodeOutcome{OK: true, Value: json.RawMessage("null")}
		case codeResultOf, codeLogsOf:
			var id string
			_ = json.Unmarshal(c.Args, &id)
			return d.readScript(ctx, c.Name, id)
		case codeStoreGet:
			var key string
			if json.Unmarshal(c.Args, &key) != nil {
				return codeFail("store.get takes a key, as text")
			}
			val, ok, err := host.StoreGet(ctx, key)
			if err != nil {
				return codeFail("%s", err.Error())
			}
			if !ok {
				return executors.CodeOutcome{OK: true}
			}
			return executors.CodeOutcome{OK: true, Value: val}
		case codeStoreSet:
			var args []json.RawMessage
			_ = json.Unmarshal(c.Args, &args)
			var key string
			if len(args) == 0 || json.Unmarshal(args[0], &key) != nil {
				return codeFail("store.set takes a key, as text, and a value")
			}
			if len(args) < 2 {
				return codeFail("store.set(%q) takes a value that is JSON", key)
			}
			if err := host.StoreSet(ctx, key, args[1]); err != nil {
				return codeFail("%s", err.Error())
			}
			return executors.CodeOutcome{OK: true}
		case codeStoreDelete:
			var key string
			if json.Unmarshal(c.Args, &key) != nil {
				return codeFail("store.delete takes a key, as text")
			}
			if err := host.StoreDelete(ctx, key); err != nil {
				return codeFail("%s", err.Error())
			}
			return executors.CodeOutcome{OK: true}
		case codeStoreList:
			keys, err := host.StoreList(ctx)
			if err != nil {
				return codeFail("%s", err.Error())
			}
			if keys == nil {
				keys = []string{}
			}
			return codeOK(keys)
		}
		return codeFail("There is no %s", c.Name)
	}

	tool := d.cat.find(c.Name)
	if tool == nil {
		return codeFail("There is no tool %s", c.Name)
	}
	args := c.Args
	if args == nil {
		args = json.RawMessage("{}")
	}
	if tool.Server != "" {
		if h.mcp == nil {
			return codeFail("The call of %s did not go through: MCP client unavailable", tool.JS)
		}
		if srv, ok := d.mcpCache[tool.Server]; ok {
			raw, err := h.mcp.CallTool(ctx, srv.url, srv.headers, tool.Tool, args)
			if err != nil {
				return codeFail("The call of %s did not go through: %s", tool.JS, err.Error())
			}
			return valueOfMCP(raw)
		}
		return codeFail("The actor no longer has the MCP server %s", tool.Server)
	}
	outcome, err := h.callBundleTool(ctx, d.job.actor, d.job.agent, d.job.dep, d.job.bundle, tool.Name, args)
	if err != nil {
		return codeFail("The call of %s was lost: %s. It may or may not have run.", tool.JS, err.Error())
	}
	if !outcome.OK {
		if outcome.Error != nil {
			return codeFail("%s", outcome.Error.Message)
		}
		if len(outcome.Issues) > 0 {
			return codeFail("The arguments of %s are not valid: %s", tool.JS, outcome.Issues[0].Message)
		}
		return codeFail("%s failed", tool.JS)
	}
	return executors.CodeOutcome{OK: true, Value: valueOfTool(outcome.Value)}
}

// readScript is resultOf / logsOf: what an earlier script of this actor came to, once it has
// ended, so that what is read is what it is for good.
func (d *codeDriver) readScript(ctx context.Context, what, id string) executors.CodeOutcome {
	if id == "" {
		return codeFail("%s takes the ID of a script, such as \"s3\"", what)
	}
	if id == d.job.key {
		return codeFail("%s is this script", id)
	}
	other, err := d.h.store.GetTask(ctx, d.job.actor.ID, id)
	if err != nil {
		return codeFail("You have no script %s", id)
	}
	if other.Kind != protocol.TaskCode {
		return codeFail("%s is not a script: it is a %s task", id, other.Kind)
	}
	if other.Status == protocol.TaskRunning {
		return codeFail("The script %s is still running: it can be read once it has ended", id)
	}
	if what == codeLogsOf {
		return codeOK(other.Logs)
	}
	if other.Status == protocol.TaskDone && other.Error == "" {
		if len(other.ResultJSON) == 0 {
			return executors.CodeOutcome{OK: true, Value: json.RawMessage("null")}
		}
		return executors.CodeOutcome{OK: true, Value: other.ResultJSON}
	}
	how := "failed"
	if other.Status == protocol.TaskDone && other.Error != "" {
		how = "timed out"
	} else if other.Status != protocol.TaskFailed {
		how = "was stopped"
	}
	return codeFail("The script %s %s, so it returned nothing. What it printed, and how it ended: %s(%q)", id, how, codeLogsOf, id)
}

// remainingDuration computes dur - elapsed(startedAtMs -> nowMs) without multiplying epoch
// timestamps into int64 nanoseconds (avoiding int64 overflow on large durations).
func remainingDuration(startedAtMs int64, dur time.Duration, nowMs int64) time.Duration {
	elapsedMs := nowMs - startedAtMs
	if elapsedMs <= 0 {
		return dur
	}
	const maxMs = math.MaxInt64 / int64(time.Millisecond)
	if elapsedMs >= maxMs {
		return 0
	}
	return dur - time.Duration(elapsedMs)*time.Millisecond
}

// codeFound is what searchTools and describeTool answer with for one tool.
type codeFound struct {
	Name        string         `json:"name"`
	Server      string         `json:"server,omitempty"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema,omitempty"`
}

func (t *codeCatalogTool) described() codeFound {
	return codeFound{Name: t.JS, Server: t.Server, Description: t.Description, Schema: t.Schema}
}

// searchCatalog finds the tools whose name or description has the query in it; an exact name
// comes first. Without a query it lists them by name.
func searchCatalog(cat *codeCatalog, query, server string, limit int) []codeFound {
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	q := strings.ToLower(strings.TrimSpace(query))
	type hit struct {
		t     *codeCatalogTool
		exact bool
	}
	var hits []hit
	for i := range cat.Tools {
		t := &cat.Tools[i]
		if server != "" && t.Server != server {
			continue
		}
		exact := q != "" && (strings.ToLower(t.JS) == q || strings.ToLower(t.Name) == q)
		if q == "" || exact || strings.Contains(strings.ToLower(t.Name), q) || strings.Contains(strings.ToLower(t.Description), q) {
			hits = append(hits, hit{t, exact})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].exact != hits[j].exact {
			return hits[i].exact
		}
		if q == "" {
			return hits[i].t.JS < hits[j].t.JS
		}
		return false
	})
	out := []codeFound{}
	for _, x := range hits {
		if len(out) >= limit {
			break
		}
		out = append(out, x.t.described())
	}
	return out
}

// valueOfText is what a tool's text is to a script: parsed when it is JSON, the text otherwise.
func valueOfText(text string) json.RawMessage {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(text)) {
		return json.RawMessage(text)
	}
	raw, _ := json.Marshal(text)
	return raw
}

// valueOfTool is what one of the agent's tools returned, as the script is given it: text parsed
// when it is JSON, and content parts part by part, an image in the shape image() takes.
func valueOfTool(value json.RawMessage) json.RawMessage {
	if len(value) == 0 {
		return json.RawMessage("null")
	}
	var text string
	if json.Unmarshal(value, &text) == nil {
		return valueOfText(text)
	}
	var parts []protocol.ContentPart
	if json.Unmarshal(value, &parts) != nil || len(parts) == 0 {
		return value
	}
	allText := true
	for _, p := range parts {
		switch p.Type {
		case "text":
		case "image", "file":
			allText = false
		default:
			return value // not content parts after all
		}
	}
	if allText {
		texts := make([]string, len(parts))
		for i, p := range parts {
			texts[i] = p.Text
		}
		return valueOfText(strings.Join(texts, "\n"))
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		if p.Type == "image" && p.Data != "" {
			out = append(out, map[string]any{"type": "image", "data": p.Data, "mimeType": p.MediaType})
			continue
		}
		out = append(out, p)
	}
	raw, _ := json.Marshal(out)
	return raw
}

// valueOfMCP is what a server's answer is to the script that called it.
func valueOfMCP(raw json.RawMessage) executors.CodeOutcome {
	var res struct {
		Content *[]struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if json.Unmarshal(raw, &res) != nil || res.Content == nil {
		// Not a tool result: given as the server sent it.
		if len(raw) == 0 {
			return executors.CodeOutcome{OK: true, Value: json.RawMessage("null")}
		}
		return executors.CodeOutcome{OK: true, Value: raw}
	}
	var texts []string
	for _, b := range *res.Content {
		if b.Type == "text" {
			texts = append(texts, b.Text)
		}
	}
	if res.IsError {
		msg := strings.Join(texts, "\n")
		if msg == "" {
			msg = "The tool failed, and did not say why"
		}
		return executors.CodeOutcome{Message: msg}
	}
	if len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		return executors.CodeOutcome{OK: true, Value: res.StructuredContent}
	}
	if len(texts) == len(*res.Content) {
		return executors.CodeOutcome{OK: true, Value: valueOfText(strings.Join(texts, "\n"))}
	}
	var whole struct {
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(raw, &whole)
	return executors.CodeOutcome{OK: true, Value: whole.Content}
}

// --- How a script's ending reads ---

// cutMiddle keeps the first and the last of a text that is too long, and says what was left out.
func cutMiddle(text string, most int, how string) string {
	r := []rune(text)
	if len(r) <= most {
		return text
	}
	half := most / 2
	left := len(r) - 2*half
	if how == "" {
		how = "Return less to see all of it"
	}
	return fmt.Sprintf("%s\n[… %d characters left out of the middle. %s …]\n%s", string(r[:half]), left, how, string(r[len(r)-half:]))
}

func (e *codeEnded) failure() []string {
	if e.end.OK {
		return nil
	}
	switch e.end.ErrKind {
	case executors.CodeErrScript:
		head := e.end.ErrStack
		if head == "" {
			name := e.end.ErrName
			if name == "" {
				name = "Error"
			}
			head = name + ": " + e.end.ErrMessage
		}
		return []string{head, "[failed]"}
	case executors.CodeErrSandbox:
		return []string{"The script could not be run: " + e.end.ErrMessage, "[failed]"}
	case executors.CodeErrTimeout:
		return []string{"[timed out]"}
	case executors.CodeErrAborted:
		return []string{"[stopped]"}
	}
	return nil
}

// printed is what a script gave besides what it returned, and what it logged, in order. Images
// are named; render places them.
func (e *codeEnded) printed(image func(executors.CodeOutput) string) (given, logged []string) {
	for _, o := range e.end.Output {
		switch {
		case o.Type == "image":
			given = append(given, image(o))
		case o.Console:
			logged = append(logged, o.Text)
		default:
			given = append(given, o.Text)
		}
	}
	return given, logged
}

func (e *codeEnded) returned() bool { return e.end.OK && e.end.Value != nil }

func (e *codeEnded) valueText() string {
	var s string
	if json.Unmarshal(e.end.Value, &s) == nil {
		return s
	}
	var v any
	if json.Unmarshal(e.end.Value, &v) == nil {
		if pretty, err := json.MarshalIndent(v, "", "  "); err == nil {
			return string(pretty)
		}
	}
	return string(e.end.Value)
}

// render is how the script's ending reads to the model, with id so that one too long to show
// whole says how a later script reads all of it.
func (e *codeEnded) render(id string, image func(executors.CodeOutput) string) string {
	given, logged := e.printed(image)
	parts := append([]string{}, given...)
	returned := e.returned()
	if returned {
		parts = append(parts, e.valueText())
	}
	if len(logged) > 0 {
		parts = append(parts, "[console]\n"+strings.Join(logged, "\n"))
	}
	parts = append(parts, e.failure()...)
	parts = append(parts, e.notes...)
	if len(parts) == 0 {
		return "(nothing returned)"
	}
	rest := len(parts)-btoi(returned) > 0
	var ways []string
	if returned {
		w := fmt.Sprintf("%s(%q)", codeResultOf, id)
		if rest {
			w += " for what it returned"
		}
		ways = append(ways, w)
	}
	if rest {
		w := fmt.Sprintf("%s(%q)", codeLogsOf, id)
		if returned {
			w += " for the rest"
		}
		ways = append(ways, w)
	}
	return cutMiddle(strings.Join(parts, "\n"), codeShownChars, "A script can read all of it: "+strings.Join(ways, ", "))
}

// kept is all of what a script came to, as it is kept for a later script: what it returned, as
// JSON, and everything else, as text.
func (e *codeEnded) kept() (value json.RawMessage, logs string) {
	given, logged := e.printed(func(executors.CodeOutput) string { return "[image]" })
	lines := append(append(append(given, logged...), e.failure()...), e.notes...)
	if e.returned() {
		value = e.end.Value
	}
	return value, strings.Join(lines, "\n")
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// codeTaskOutcome turns how a script ended into its task's outcome: status, kept result, and what
// the model is shown, with the images it gave stored as actor blobs.
func (h *Harness) codeTaskOutcome(actorID, taskID string, e codeEnded) bgTaskOutcome {
	if e.diverged != "" {
		text := fmt.Sprintf("The script could not be continued after the engine restarted: %s. Some of its calls were made: check before running it again.\n[failed]", e.diverged)
		return bgTaskOutcome{status: protocol.TaskFailed, logs: text, errText: "could not be continued after a restart", text: text, isError: true}
	}
	var parts []protocol.ContentPart
	image := func(o executors.CodeOutput) string {
		raw, err := base64.StdEncoding.DecodeString(o.Data)
		switch {
		case err != nil:
			return "[an image left out: it is not valid base64]"
		case len(raw) > codeImageBytes:
			return fmt.Sprintf("[an image of %.1f MB left out: an image is at most %d MB]", float64(len(raw))/(1<<20), codeImageBytes>>20)
		case len(parts) >= codeMaxImages:
			return fmt.Sprintf("[an image left out: a script shows at most %d]", codeMaxImages)
		}
		digest, err := h.actors.PutActorBlob(context.Background(), actorID, o.MimeType, raw)
		if err != nil {
			return "[an image left out: it could not be stored]"
		}
		parts = append(parts, protocol.ContentPart{Type: "image", Blob: digest, MediaType: o.MimeType})
		return fmt.Sprintf("[image %d]", len(parts))
	}
	text := e.render(taskID, image)
	value, logs := e.kept()
	out := bgTaskOutcome{resultJSON: value, logs: logs, text: text, parts: parts}
	if len(parts) > 0 {
		out.parts = append([]protocol.ContentPart{{Type: "text", Text: text}}, parts...)
	}
	switch {
	case e.end.OK:
		out.status = protocol.TaskDone
	case e.end.ErrKind == executors.CodeErrTimeout:
		out.status = protocol.TaskDone
		out.errText = "timed out"
	case e.end.ErrKind == executors.CodeErrAborted:
		out.status = protocol.TaskStopped
		out.errText = "stopped"
	default:
		out.status = protocol.TaskFailed
		out.errText = e.end.ErrMessage
		if out.errText == "" {
			out.errText = "failed"
		}
		out.isError = true
	}
	return out
}
