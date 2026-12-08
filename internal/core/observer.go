package core

// What the engine tells of what its actors do, as they do it: for the server's log and its
// metrics ([SRV-038]). Nothing here changes what happens, and an observer that panics is not
// heard from on that call: the engine goes on. A model's calls are told through the usage hook
// (OpsService.SetModelUsageHook), which has all of each.

import (
	"sync"
	"time"
)

// Observer is what the engine tells of its turns and tool calls. A nil field is not told.
type Observer struct {
	// TurnStarted: an actor went from idle to working.
	TurnStarted func(TurnStarted)
	// TurnEnded: an actor's turn ended.
	TurnEnded func(TurnEnded)
	// ToolFinished: a tool call was answered.
	ToolFinished func(ToolFinished)
}

// TurnStarted is an actor that went from idle to working.
type TurnStarted struct {
	Actor string
	Agent string
}

// TurnEnded is a turn that ended, and how.
type TurnEnded struct {
	Actor  string
	Agent  string
	End    string
	Reason string
	// Duration is how long the turn took, or negative for one this process did not start.
	Duration time.Duration
}

// ToolFinished is a tool call that was answered.
type ToolFinished struct {
	Actor string
	Agent string
	Name  string
	// Kind is "agent" (the agent's code), "engine" (a tool of the engine's own that answers at
	// once) or "task" (one that starts a task, or stop).
	Kind     string
	IsError  bool
	Duration time.Duration
}

// observing is what an engine's services share of its observer: it, and when each turn this
// process started began.
type observing struct {
	mu    sync.Mutex
	of    Observer
	turns map[string]time.Time
}

func (o *observing) get() Observer {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.of
}

// tell calls fn with what, and keeps what it panics with from the engine.
func tell[T any](fn func(T), what T) {
	if fn == nil {
		return
	}
	defer func() { _ = recover() }()
	fn(what)
}

func (o *observing) started(actor, agent string, at time.Time) {
	o.mu.Lock()
	if o.turns == nil {
		o.turns = map[string]time.Time{}
	}
	o.turns[actor] = at
	fn := o.of.TurnStarted
	o.mu.Unlock()
	tell(fn, TurnStarted{Actor: actor, Agent: agent})
}

func (o *observing) ended(actor, agent, end, reason string, at time.Time) {
	o.mu.Lock()
	dur := time.Duration(-1)
	if began, ok := o.turns[actor]; ok {
		dur = at.Sub(began)
		delete(o.turns, actor)
	}
	fn := o.of.TurnEnded
	o.mu.Unlock()
	tell(fn, TurnEnded{Actor: actor, Agent: agent, End: end, Reason: reason, Duration: dur})
}

// SetObserver gives the engine what it tells of its turns and tool calls ([SRV-038]).
func (s *ActorService) SetObserver(o Observer) {
	s.observing.mu.Lock()
	s.observing.of = o
	s.observing.mu.Unlock()
}

// toolKind is which kind of tool a call of name is, for what is told of it.
func toolKind(name string) string {
	switch name {
	case "code", "bash", "stop":
		return "task"
	case "spawn_agent", "message_agent", "schedule", "web_search":
		return "engine"
	}
	return "agent"
}
