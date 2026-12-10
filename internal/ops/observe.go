package ops

// What the engine tells of what its actors do, and what the API answers, as lines of the log
// and as metrics ([SRV-038]): a line for each request and each turn that ended, and for each
// call of a model that failed; counts and times of all of them.
//
//   request method=GET route="GET /v1/actors" status=200 ms=12 requestId=9f2c… by=key_…
//   turn ended actor=act_… agent=agt_… end=ok ms=5210
//   warn: model call failed actor=act_… agent=agt_… kind=turn provider=anthropic … failure=rate_limit

import (
	"log/slog"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
)

// Observing is what tells the log and the metrics.
type Observing struct {
	logger  *slog.Logger
	metrics *Metrics
}

// NewObserving tells logger, and metrics when it is not nil.
func NewObserving(logger *slog.Logger, metrics *Metrics) *Observing {
	if logger == nil {
		logger = slog.Default()
	}
	return &Observing{logger: logger, metrics: metrics}
}

func ms(d time.Duration) int64 { return d.Milliseconds() }

// Observer is what the engine tells of its turns and tool calls.
func (o *Observing) Observer() kit.Observer {
	return kit.Observer{
		TurnStarted: func(t kit.TurnStarted) {
			o.metrics.TurnStarted()
			o.logger.Debug("turn started", "actor", t.Actor, "agent", t.Agent)
		},
		TurnEnded: func(t kit.TurnEnded) {
			o.metrics.TurnEnded(t.End, t.Duration)
			fields := []any{"actor", t.Actor, "agent", t.Agent, "end", t.End}
			if t.Reason != "" {
				fields = append(fields, "reason", t.Reason)
			}
			if t.Duration >= 0 {
				fields = append(fields, "ms", ms(t.Duration))
			}
			if t.End == "failed" {
				o.logger.Warn("turn ended", fields...)
			} else {
				o.logger.Info("turn ended", fields...)
			}
		},
		ToolFinished: func(t kit.ToolFinished) {
			o.metrics.ToolCalled(t.Kind, t.IsError, t.Duration)
			outcome := "ok"
			if t.IsError {
				outcome = "error"
			}
			o.logger.Debug("tool called", "actor", t.Actor, "agent", t.Agent, "tool", t.Name, "kind", t.Kind, "outcome", outcome, "ms", ms(t.Duration))
		},
	}
}

// ModelCalled is told of each call of a model, for a turn or a compaction.
func (o *Observing) ModelCalled(rec kit.UsageCallRecord) {
	o.metrics.ObserveModelCall(rec)
	kind := rec.Kind
	if kind == "" {
		kind = "turn"
	}
	fields := []any{"actor", rec.ActorID, "agent", rec.AgentID, "kind", kind, "provider", rec.Provider, "model", rec.Model, "ms", rec.DurationMs}
	if !rec.Failed {
		o.logger.Debug("model called", fields...)
		return
	}
	failure := "other"
	if rec.Failure != nil && *rec.Failure != "" {
		failure = string(*rec.Failure)
	}
	o.logger.Warn("model call failed", append(fields, "failure", failure)...)
}

// Answered is told of each request the API answered. Those of the API are told; what checks
// the server is up, and what is no route of the API's, only when debug is asked for.
func (o *Observing) Answered(method, route string, status int, dur time.Duration, requestID, by string) {
	o.metrics.ObserveHTTPRequest(method, route, status, dur)
	fields := []any{"method", method, "route", route, "status", status, "ms", ms(dur), "requestId", requestID}
	if by != "" {
		fields = append(fields, "by", by)
	}
	if route == "health" || route == "other" {
		o.logger.Debug("request", fields...)
	} else {
		o.logger.Info("request", fields...)
	}
}

// Failed is told of what the server itself failed at, in answering a request.
func (o *Observing) Failed(err error, requestID string) {
	o.logger.Error("a request failed", "requestId", requestID, "error", err)
}

// Removed is told of what one pass of retention removed.
func (o *Observing) Removed(res RetentionResult) {
	o.metrics.RetentionRemoved(res)
	if res.ArchivedActors+res.AuditEvents+res.UsageCalls > 0 {
		o.logger.Info("removed old data", "actors", res.ArchivedActors, "auditEvents", res.AuditEvents, "usage", res.UsageCalls)
	}
	if res.ExpiredSessions > 0 {
		o.logger.Debug("removed what expired", "sessions", res.ExpiredSessions)
	}
}
