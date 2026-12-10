package core

import (
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

// Observer types are re-exported from internal/kit during modular extraction.
type (
	Observer     = kit.Observer
	TurnStarted  = kit.TurnStarted
	TurnEnded    = kit.TurnEnded
	ToolFinished = kit.ToolFinished
)

// observing delegates to kit.Observing while keeping internal core call sites intact.
type observing struct {
	kit.Observing
}

func (o *observing) get() Observer { return o.Get() }

func (o *observing) started(actor, agent string, at time.Time) { o.Started(actor, agent, at) }

func (o *observing) ended(actor, agent, end, reason string, at time.Time) {
	o.Ended(actor, agent, end, reason, at)
}

func tell[T any](fn func(T), what T) { kit.Tell(fn, what) }

// SetObserver gives the engine what it tells of its turns and tool calls ([SRV-038]).
func (s *ActorService) SetObserver(o Observer) {
	s.observing.Set(o)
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
