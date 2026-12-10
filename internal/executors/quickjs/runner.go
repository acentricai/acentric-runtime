// Package quickjs implements executors.CodeRunner on QuickJS (modernc.org/quickjs, pure Go): each
// script runs in a VM of its own, on a goroutine of its own, with nothing but ECMAScript and the
// calls the engine gives it. No filesystem, network, timers, or module loader exist in the VM.
package quickjs

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	qjs "modernc.org/quickjs"

	"github.com/acentricai/acentric-runtime/internal/executors"
)

//go:embed prelude.js
var preludeSource string

// preludePrefix is precomputed once to avoid allocating 100 KB of newlines and
// re-stripping prelude.js comments on every script invocation.
var preludePrefix = "(function (b) { delete globalThis." + bridgeName + "; const api = " +
	strings.Repeat("\n", preludeLine-1) +
	strings.TrimSpace(stripLeadingComments(preludeSource)) +
	"(b, "

const (
	// DefaultMemoryLimit is how much memory a script's VM may use.
	DefaultMemoryLimit = 64 << 20
	// preludeLine is the line the prelude starts at in its eval: frames at or after it are the
	// prelude's, and are left out of what a script is told of its errors.
	preludeLine = 100000
	bridgeName  = "__acentric_bridge"
)

// Runner runs scripts in QuickJS.
type Runner struct {
	MemoryLimit uintptr
}

var _ executors.CodeRunner = (*Runner)(nil)

// New returns a Runner with a 64 MiB memory limit per script.
func New() *Runner { return &Runner{MemoryLimit: DefaultMemoryLimit} }

type delivery struct {
	at      int64
	id      int
	outcome executors.CodeOutcome
}

type run struct {
	req    executors.CodeStart
	limit  uintptr
	onCall func(executors.CodeCall)

	mu       sync.Mutex
	inbox    map[int]delivery
	nextSeq  int // the next seq to apply
	vm       *qjs.VM
	wake     chan struct{}
	stopOnce sync.Once
	stopped  chan struct{}
	done     chan struct{}
	end      executors.CodeEnd

	// Owned by the VM goroutine.
	finished bool
	result   executors.CodeEnd
	output   []executors.CodeOutput
}

// Start starts a script on a VM of its own.
func (r *Runner) Start(ctx context.Context, req executors.CodeStart, onCall func(executors.CodeCall)) (executors.CodeRun, error) {
	limit := r.MemoryLimit
	if limit == 0 {
		limit = DefaultMemoryLimit
	}
	if onCall == nil {
		return nil, errors.New("quickjs: onCall is required")
	}
	x := &run{
		req:     req,
		limit:   limit,
		onCall:  onCall,
		inbox:   map[int]delivery{},
		nextSeq: 1,
		wake:    make(chan struct{}, 1),
		stopped: make(chan struct{}),
		done:    make(chan struct{}),
	}
	go x.loop(ctx)
	return x, nil
}

func (x *run) Deliver(seq int, at int64, id int, outcome executors.CodeOutcome) error {
	select {
	case <-x.done:
		return nil
	default:
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if _, dup := x.inbox[seq]; dup || seq < x.nextSeq {
		return fmt.Errorf("result %d has sequence number %d, expected %d or later, once", id, seq, x.nextSeq)
	}
	x.inbox[seq] = delivery{at: at, id: id, outcome: outcome}
	select {
	case x.wake <- struct{}{}:
	default:
	}
	return nil
}

func (x *run) Stop() {
	x.stopOnce.Do(func() {
		close(x.stopped)
		// An interrupt requested just before the VM is entered is cleared by the entry, so it is
		// requested again until the script has ended.
		go func() {
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				x.mu.Lock()
				if x.vm != nil {
					x.vm.Interrupt()
				}
				x.mu.Unlock()
				select {
				case <-x.done:
					return
				case <-tick.C:
				}
			}
		}()
	})
}

func (x *run) Done() <-chan struct{} { return x.done }

func (x *run) End() executors.CodeEnd {
	<-x.done
	return x.end
}

func (x *run) isStopped() bool {
	select {
	case <-x.stopped:
		return true
	default:
		return false
	}
}

func (x *run) loop(ctx context.Context) {
	defer close(x.done)
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				x.Stop()
			case <-x.done:
			}
		}()
	}
	deadline := time.Now().Add(x.req.Timeout)
	if x.req.Timeout <= 0 {
		deadline = time.Now().Add(time.Hour)
	}
	end := x.execute(ctx, deadline)
	end.Output = x.output
	x.end = end
}

// ended is how the script ended when the VM stopped it, or when the VM failed.
func (x *run) ended(ctx context.Context, deadline time.Time, err error) executors.CodeEnd {
	switch {
	case x.isStopped() || ctx.Err() != nil:
		return executors.CodeEnd{ErrKind: executors.CodeErrAborted, ErrMessage: "The script was stopped"}
	case !time.Now().Before(deadline):
		return executors.CodeEnd{ErrKind: executors.CodeErrTimeout, ErrMessage: "The script ran out of time"}
	}
	msg := "the VM failed"
	if err != nil {
		msg = err.Error()
	}
	return executors.CodeEnd{ErrKind: executors.CodeErrSandbox, ErrMessage: msg}
}

func (x *run) execute(ctx context.Context, deadline time.Time) (end executors.CodeEnd) {
	vm, err := qjs.NewVM()
	if err != nil {
		return executors.CodeEnd{ErrKind: executors.CodeErrSandbox, ErrMessage: err.Error()}
	}
	defer func() {
		if p := recover(); p != nil {
			end = executors.CodeEnd{ErrKind: executors.CodeErrSandbox, ErrMessage: fmt.Sprintf("the VM failed: %v", p)}
		}
		// Hold x.mu while clearing x.vm and closing so Stop()'s Interrupt() can never race Close().
		x.mu.Lock()
		x.vm = nil
		_ = vm.Close()
		x.mu.Unlock()
	}()
	vm.SetMemoryLimit(x.limit)
	vm.SetCanBlock(false)
	x.mu.Lock()
	x.vm = vm
	if x.isStopped() {
		vm.Interrupt()
	}
	x.mu.Unlock()

	// arm bounds the next entry into the VM by what is left of the script's time.
	arm := func() bool {
		left := time.Until(deadline)
		if left <= 0 || x.isStopped() || ctx.Err() != nil {
			return false
		}
		_ = vm.SetEvalTimeout(left)
		return true
	}

	if err := vm.RegisterHostFunc(bridgeName, x.bridge); err != nil {
		return executors.CodeEnd{ErrKind: executors.CodeErrSandbox, ErrMessage: err.Error()}
	}
	tools, _ := json.Marshal(nonNil(x.req.Tools))
	globals, _ := json.Marshal(nonNilGlobals(x.req.Globals))
	config, _ := json.Marshal(map[string]any{"startedAt": x.req.StartedAt, "seed": x.req.Seed, "preludeLine": preludeLine})
	var src strings.Builder
	src.Grow(len(preludePrefix) + len(tools) + len(globals) + len(config) + 128)
	src.WriteString(preludePrefix)
	src.WriteString(jsString(string(tools)))
	src.WriteString(", ")
	src.WriteString(jsString(string(globals)))
	src.WriteString(", ")
	src.WriteString(jsString(string(config)))
	src.WriteString("); return api; })(globalThis." + bridgeName + ")")

	if !arm() {
		return x.ended(ctx, deadline, nil)
	}
	api, err := vm.EvalValue(src.String(), qjs.EvalGlobal)
	if err != nil {
		return x.ended(ctx, deadline, fmt.Errorf("the sandbox could not start: %w", err))
	}
	defer api.Free()
	method := func(name string) (qjs.Value, error) {
		atom, err := vm.NewAtom(name)
		if err != nil {
			return qjs.Value{}, err
		}
		return api.GetPropertyValue(atom)
	}
	settle, err := method("settle")
	if err != nil {
		return x.ended(ctx, deadline, err)
	}
	defer settle.Free()
	runFn, err := method("run")
	if err != nil {
		return x.ended(ctx, deadline, err)
	}
	defer runFn.Free()
	stalled, err := method("stalled")
	if err != nil {
		return x.ended(ctx, deadline, err)
	}
	defer stalled.Free()

	// drain runs the promise jobs the last entry queued, then fails a script that waits on
	// nothing that can resume it.
	drain := func() error {
		for !x.finished {
			if !arm() {
				return errors.New("stopped")
			}
			n, err := vm.ExecutePendingJobs()
			if err != nil {
				return err
			}
			if n == 0 {
				break
			}
		}
		if x.finished {
			return nil
		}
		if !arm() {
			return errors.New("stopped")
		}
		_, err := stalled.Call(api)
		return err
	}

	// The script shares its first line with the wrapper, so its line numbers are its own.
	if !arm() {
		return x.ended(ctx, deadline, nil)
	}
	fn, err := vm.EvalValue("(async () => {"+x.req.Script+"\n})", qjs.EvalGlobal)
	if err != nil {
		var jsErr *qjs.Error
		if errors.As(err, &jsErr) && !x.isStopped() && time.Now().Before(deadline) {
			return scriptError(jsErr.Name, jsErr.Message, jsErr.Name+": "+jsErr.Message+lineSuffix(jsErr.LineNumber))
		}
		return x.ended(ctx, deadline, err)
	}
	if !arm() {
		fn.Free()
		return x.ended(ctx, deadline, nil)
	}
	_, err = runFn.Call(api, fn)
	fn.Free()
	if err == nil {
		err = drain()
	}
	if err != nil && !x.finished {
		return x.ended(ctx, deadline, err)
	}

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for !x.finished {
		select {
		case <-x.wake:
		case <-x.stopped:
			return x.ended(ctx, deadline, nil)
		case <-ctx.Done():
			return x.ended(ctx, deadline, nil)
		case <-timer.C:
			return x.ended(ctx, deadline, nil)
		}
		for !x.finished {
			x.mu.Lock()
			d, ok := x.inbox[x.nextSeq]
			if ok {
				delete(x.inbox, x.nextSeq)
				x.nextSeq++
			}
			x.mu.Unlock()
			if !ok {
				break
			}
			if !arm() {
				return x.ended(ctx, deadline, nil)
			}
			payload, has := "", false
			if d.outcome.OK {
				if d.outcome.Value != nil {
					payload, has = string(d.outcome.Value), true
				}
			} else {
				payload = d.outcome.Message
			}
			_, err := settle.Call(api, d.id, d.outcome.OK, payload, has, float64(d.at))
			if err == nil {
				err = drain()
			}
			if err != nil && !x.finished {
				return x.ended(ctx, deadline, err)
			}
		}
	}
	return x.result
}

// bridge is the prelude's only way out of the VM.
func (x *run) bridge(args []any) (any, error) {
	arg := func(i int) any {
		if i < len(args) {
			return args[i]
		}
		return nil
	}
	str := func(i int) (string, bool) {
		s, ok := arg(i).(string)
		return s, ok
	}
	kind, _ := str(0)
	switch kind {
	case "call", "global":
		name, _ := str(2)
		var raw json.RawMessage
		if s, ok := str(3); ok {
			raw = json.RawMessage(s)
		}
		x.onCall(executors.CodeCall{ID: toInt(arg(1)), Global: kind == "global", Name: name, Args: raw})
	case "output":
		what, _ := str(1)
		data, _ := str(2)
		switch what {
		case "image":
			mime, _ := str(3)
			x.output = append(x.output, executors.CodeOutput{Type: "image", Data: data, MimeType: mime})
		case "console":
			x.output = append(x.output, executors.CodeOutput{Type: "text", Text: data, Console: true})
		default:
			x.output = append(x.output, executors.CodeOutput{Type: "text", Text: data})
		}
	case "done":
		if x.finished {
			return nil, nil
		}
		x.finished = true
		ok, _ := arg(1).(bool)
		payload, has := str(2)
		if ok {
			x.result = executors.CodeEnd{OK: true}
			if has {
				x.result.Value = json.RawMessage(payload)
			}
			return nil, nil
		}
		var e struct {
			Name    string `json:"name"`
			Message string `json:"message"`
			Stack   string `json:"stack"`
		}
		_ = json.Unmarshal([]byte(payload), &e)
		x.result = scriptError(e.Name, e.Message, e.Stack)
	}
	return nil, nil
}

func scriptError(name, message, stack string) executors.CodeEnd {
	return executors.CodeEnd{ErrKind: executors.CodeErrScript, ErrName: name, ErrMessage: message, ErrStack: stack}
}

func lineSuffix(line int) string {
	if line <= 0 {
		return ""
	}
	return fmt.Sprintf(", on line %d", line)
}

func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

func jsString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func nonNil(t []executors.CodeTool) []executors.CodeTool {
	if t == nil {
		return []executors.CodeTool{}
	}
	return t
}

func nonNilGlobals(g []executors.CodeGlobal) []executors.CodeGlobal {
	if g == nil {
		return []executors.CodeGlobal{}
	}
	return g
}

// stripLeadingComments drops the file's header comment, so the prelude is one expression.
func stripLeadingComments(s string) string {
	lines := strings.Split(s, "\n")
	i := 0
	for i < len(lines) && (strings.HasPrefix(strings.TrimSpace(lines[i]), "//") || strings.TrimSpace(lines[i]) == "") {
		i++
	}
	return strings.Join(lines[i:], "\n")
}
