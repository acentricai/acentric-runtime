package ops

// The server's metrics, in Prometheus' text format, on an internal listener of their own
// ([SRV-028], [SRV-038]): counts and times of requests, turns, calls of models and tools, what
// retention removed and backups that failed, and gauges read when they are asked for.

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Buckets for what answers quickly, and for what may take minutes.
var (
	quick = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}
	slow  = []float64{0.1, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800}
)

// series is a metric's values by their labels' values, joined.
type series struct {
	name   string
	help   string
	kind   string // counter or histogram
	labels []string
	bounds []float64
	values map[string]*value
}

type value struct {
	labels []string
	sum    float64
	count  uint64
	counts []uint64
}

func (s *series) at(labels []string) *value {
	key := strings.Join(labels, "\x00")
	v, ok := s.values[key]
	if !ok {
		v = &value{labels: labels}
		if s.kind == "histogram" {
			v.counts = make([]uint64, len(s.bounds))
		}
		s.values[key] = v
	}
	return v
}

// Metrics collects Prometheus counters, histograms, and live gauges for an isolated internal
// /metrics listener ([SRV-028]).
type Metrics struct {
	mu      sync.Mutex
	all     []*series
	statsFn func(ctx context.Context) (protocol.EngineStats, error)
	started time.Time

	requests, requestSeconds        *series
	turnsStarted, turnsEnded        *series
	turnSeconds                     *series
	modelCalls, modelSeconds        *series
	modelTokens, modelCost          *series
	toolCalls, toolSeconds          *series
	retentionRemoved, backupFailure *series
}

// NewMetrics constructs a Prometheus Metrics registry backed by an optional live EngineStats provider.
func NewMetrics(statsFn func(ctx context.Context) (protocol.EngineStats, error)) *Metrics {
	m := &Metrics{statsFn: statsFn, started: time.Now()}
	m.requests = m.counter("acentric_http_requests_total", "Requests answered, by route, method and status.", "route", "method", "status")
	m.requestSeconds = m.histogram("acentric_http_request_duration_seconds", "How long requests took to answer, by route.", quick, "route")
	m.turnsStarted = m.counter("acentric_turns_started_total", "Turns that started: an actor went from idle to working.")
	m.turnsEnded = m.counter("acentric_turns_ended_total", "Turns that ended, by how: ok, failed, refused or interrupted.", "end")
	m.turnSeconds = m.histogram("acentric_turn_duration_seconds", "How long turns took, by how they ended.", slow, "end")
	m.modelCalls = m.counter("acentric_model_calls_total", "Calls of models, by provider, model, kind (turn or compaction) and outcome (ok, or the failure).", "provider", "model", "kind", "outcome")
	m.modelSeconds = m.histogram("acentric_model_call_duration_seconds", "How long calls of models took, by provider.", quick, "provider")
	m.modelTokens = m.counter("acentric_model_tokens_total", "Tokens of calls of models, by provider, model and what they were: input, output, cache_read or cache_write.", "provider", "model", "type")
	m.modelCost = m.counter("acentric_model_cost_dollars_total", "What calls of models cost, in US dollars, by provider and model.", "provider", "model")
	m.toolCalls = m.counter("acentric_tool_calls_total", "Tool calls answered, by kind (agent: the agent's code; engine: the engine's own; task) and outcome.", "kind", "outcome")
	m.toolSeconds = m.histogram("acentric_tool_call_duration_seconds", "How long tool calls took, by kind.", slow, "kind")
	m.retentionRemoved = m.counter("acentric_retention_removed_total", "What was removed as it had its day: sessions that expired, and actors, audit events and usage past how long they are kept.", "what")
	m.backupFailure = m.counter("acentric_backup_failures_total", "Backups of the server that failed.")
	return m
}

func (m *Metrics) counter(name, help string, labels ...string) *series {
	s := &series{name: name, help: help, kind: "counter", labels: labels, values: map[string]*value{}}
	m.all = append(m.all, s)
	return s
}

func (m *Metrics) histogram(name, help string, bounds []float64, labels ...string) *series {
	s := &series{name: name, help: help, kind: "histogram", labels: labels, bounds: bounds, values: map[string]*value{}}
	m.all = append(m.all, s)
	return s
}

func (m *Metrics) inc(s *series, by float64, labels ...string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	v := s.at(labels)
	v.sum += by
}

func (m *Metrics) observe(s *series, seconds float64, labels ...string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	v := s.at(labels)
	for i, bound := range s.bounds {
		if seconds <= bound {
			v.counts[i]++
		}
	}
	v.sum += seconds
	v.count++
}

// ObserveHTTPRequest records one completed HTTP API request.
func (m *Metrics) ObserveHTTPRequest(method, route string, status int, dur time.Duration) {
	m.inc(m.requests, 1, route, method, strconv.Itoa(status))
	m.observe(m.requestSeconds, dur.Seconds(), route)
}

// ObserveModelCall records one call of a model: its outcome, how long it took, its tokens and
// what it cost.
func (m *Metrics) ObserveModelCall(rec core.UsageCallRecord) {
	outcome := "ok"
	if rec.Failed {
		outcome = "failed"
		if rec.Failure != nil && *rec.Failure != "" {
			outcome = string(*rec.Failure)
		}
	}
	kind := rec.Kind
	if kind == "" {
		kind = "turn"
	}
	m.inc(m.modelCalls, 1, rec.Provider, rec.Model, kind, outcome)
	m.observe(m.modelSeconds, float64(rec.DurationMs)/1000, rec.Provider)
	if rec.Failed {
		return
	}
	for _, t := range []struct {
		name string
		n    int64
	}{{"input", rec.Input}, {"output", rec.Output}, {"cache_read", rec.CachedInput}, {"cache_write", rec.CacheWrite}} {
		m.inc(m.modelTokens, float64(t.n), rec.Provider, rec.Model, t.name)
	}
	if rec.Cost != nil {
		m.inc(m.modelCost, *rec.Cost, rec.Provider, rec.Model)
	}
}

// TurnStarted records a turn that started.
func (m *Metrics) TurnStarted() { m.inc(m.turnsStarted, 1) }

// TurnEnded records a turn that ended, and how long it took when that is known (dur >= 0).
func (m *Metrics) TurnEnded(end string, dur time.Duration) {
	m.inc(m.turnsEnded, 1, end)
	if dur >= 0 {
		m.observe(m.turnSeconds, dur.Seconds(), end)
	}
}

// ToolCalled records a tool call that was answered.
func (m *Metrics) ToolCalled(kind string, isError bool, dur time.Duration) {
	outcome := "ok"
	if isError {
		outcome = "error"
	}
	m.inc(m.toolCalls, 1, kind, outcome)
	m.observe(m.toolSeconds, dur.Seconds(), kind)
}

// RetentionRemoved records what one pass of retention removed.
func (m *Metrics) RetentionRemoved(res core.RetentionResult) {
	for _, r := range []struct {
		what string
		n    int
	}{{"sessions", res.ExpiredSessions}, {"actors", res.ArchivedActors}, {"auditEvents", res.AuditEvents}, {"usage", res.UsageCalls}} {
		if r.n > 0 {
			m.inc(m.retentionRemoved, float64(r.n), r.what)
		}
	}
}

// BackupFailed records a backup that failed.
func (m *Metrics) BackupFailed() { m.inc(m.backupFailure, 1) }

// Handler returns an isolated http.Handler serving ONLY GET /metrics in Prometheus text exposition format.
func (m *Metrics) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(m.Render(r.Context())))
	})
	return mux
}

func number(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e15 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func labelsOf(names, values []string, more ...string) string {
	parts := make([]string, 0, len(names)+1)
	for i, n := range names {
		parts = append(parts, fmt.Sprintf("%s=%q", n, values[i]))
	}
	parts = append(parts, more...)
	if len(parts) == 0 {
		return ""
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func (s *series) render(b *strings.Builder) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", s.name, s.help, s.name, s.kind)
	keys := make([]string, 0, len(s.values))
	for k := range s.values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := s.values[k]
		if s.kind == "counter" {
			fmt.Fprintf(b, "%s%s %s\n", s.name, labelsOf(s.labels, v.labels), number(v.sum))
			continue
		}
		for i, bound := range s.bounds {
			fmt.Fprintf(b, "%s_bucket%s %d\n", s.name, labelsOf(s.labels, v.labels, fmt.Sprintf("le=%q", number(bound))), v.counts[i])
		}
		fmt.Fprintf(b, "%s_bucket%s %d\n", s.name, labelsOf(s.labels, v.labels, `le="+Inf"`), v.count)
		fmt.Fprintf(b, "%s_sum%s %s\n", s.name, labelsOf(s.labels, v.labels), number(v.sum))
		fmt.Fprintf(b, "%s_count%s %d\n", s.name, labelsOf(s.labels, v.labels), v.count)
	}
}

func gauge(b *strings.Builder, name, help string, lines ...string) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
	for _, line := range lines {
		b.WriteString(name + line + "\n")
	}
}

// Render formats all metrics in standard Prometheus text exposition format.
func (m *Metrics) Render(ctx context.Context) string {
	var b strings.Builder
	m.mu.Lock()
	for _, s := range m.all {
		s.render(&b)
	}
	m.mu.Unlock()

	gauge(&b, "acentric_build_info", "The version of the server.", fmt.Sprintf("{version=%q,channel=%q} 1", protocol.Version, protocol.Channel))
	gauge(&b, "acentric_process_start_time_seconds", "When the server started, in seconds since 1970.", " "+number(float64(m.started.UnixMilli())/1000))
	if cpu, ok := cpuSeconds(); ok {
		gauge(&b, "acentric_process_cpu_seconds_total", "CPU the server has used since it started, its own and the system for it.", " "+number(cpu))
	}
	if rss, ok := residentBytes(); ok {
		gauge(&b, "acentric_process_resident_memory_bytes", "The server's resident memory.", " "+number(float64(rss)))
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	gauge(&b, "acentric_process_heap_used_bytes", "The server's Go heap in use.", " "+number(float64(mem.HeapAlloc)))
	gauge(&b, "acentric_go_goroutines", "Current Go goroutine count.", " "+strconv.Itoa(runtime.NumGoroutine()))

	if m.statsFn != nil {
		if st, err := m.statsFn(ctx); err == nil {
			gauge(&b, "acentric_actors", "Current actors by status.",
				fmt.Sprintf(`{status="working"} %d`, st.Actors.Working),
				fmt.Sprintf(`{status="idle"} %d`, st.Actors.Idle),
				fmt.Sprintf(`{status="archived"} %d`, st.Actors.Archived))
			gauge(&b, "acentric_tasks_running", "Currently running tasks by kind.",
				fmt.Sprintf(`{kind="bash"} %d`, st.Tasks.Bash),
				fmt.Sprintf(`{kind="code"} %d`, st.Tasks.Code),
				fmt.Sprintf(`{kind="schedule"} %d`, st.Tasks.Schedule))
			gauge(&b, "acentric_machines", "Current machines by kind and state.",
				fmt.Sprintf(`{kind="connected",state="online"} %d`, st.Machines.Connected.Online),
				fmt.Sprintf(`{kind="connected",state="total"} %d`, st.Machines.Connected.Total),
				fmt.Sprintf(`{kind="sandbox",state="online"} %d`, st.Machines.Sandbox.Online),
				fmt.Sprintf(`{kind="sandbox",state="total"} %d`, st.Machines.Sandbox.Total))
			gauge(&b, "acentric_uptime_seconds", "Server uptime in seconds.", " "+number(float64(st.UptimeMs)/1000))
		}
	}
	return b.String()
}

// residentBytes is the process's resident memory, where the system says it (Linux).
func residentBytes() (int64, bool) {
	raw, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return pages * int64(os.Getpagesize()), true
}
