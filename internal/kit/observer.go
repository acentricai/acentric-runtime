package kit

// What the engine tells of what its actors do, as they do it: for the server's log and its
// metrics ([SRV-038]). Nothing here changes what happens, and an observer that panics is not
// heard from on that call: the engine goes on.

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

// Tell calls fn with what, isolating any panic so observability hooks never disrupt callers.
func Tell[T any](fn func(T), what T) {
	if fn == nil {
		return
	}
	defer func() { _ = recover() }()
	fn(what)
}

// Observing tracks active turn start times and safely dispatches Observer callbacks.
type Observing struct {
	mu    sync.Mutex
	of    Observer
	turns map[string]time.Time
}

// Set replaces the active Observer callbacks.
func (o *Observing) Set(obs Observer) {
	o.mu.Lock()
	o.of = obs
	o.mu.Unlock()
}

// Get returns a snapshot of the active Observer callbacks.
func (o *Observing) Get() Observer {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.of
}

// Started records the start time of an actor's turn and notifies TurnStarted.
func (o *Observing) Started(actor, agent string, at time.Time) {
	o.mu.Lock()
	if o.turns == nil {
		o.turns = map[string]time.Time{}
	}
	o.turns[actor] = at
	fn := o.of.TurnStarted
	o.mu.Unlock()
	Tell(fn, TurnStarted{Actor: actor, Agent: agent})
}

// Ended computes the turn duration (or negative if this process didn't start it) and notifies TurnEnded.
func (o *Observing) Ended(actor, agent, end, reason string, at time.Time) {
	o.mu.Lock()
	dur := time.Duration(-1)
	if began, ok := o.turns[actor]; ok {
		dur = at.Sub(began)
		delete(o.turns, actor)
	}
	fn := o.of.TurnEnded
	o.mu.Unlock()
	Tell(fn, TurnEnded{Actor: actor, Agent: agent, End: end, Reason: reason, Duration: dur})
}
