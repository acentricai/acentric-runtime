package ops

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

var httpBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

type httpReqKey struct {
	method string
	route  string
	status int
}

type modelCallKey struct {
	provider string
	model    string
	kind     string
	outcome  string
}

type histData struct {
	counts []uint64
	sum    float64
	count  uint64
}

// Metrics collects Prometheus counters, histograms, and live gauges for an isolated internal /metrics listener ([SRV-028]).
type Metrics struct {
	mu          sync.Mutex
	httpCounts  map[httpReqKey]uint64
	httpDurs    map[string]*histData
	modelCounts map[modelCallKey]uint64
	statsFn     func(ctx context.Context) (protocol.EngineStats, error)
}

// NewMetrics constructs a Prometheus Metrics registry backed by an optional live EngineStats provider.
func NewMetrics(statsFn func(ctx context.Context) (protocol.EngineStats, error)) *Metrics {
	return &Metrics{
		httpCounts:  make(map[httpReqKey]uint64),
		httpDurs:    make(map[string]*histData),
		modelCounts: make(map[modelCallKey]uint64),
		statsFn:     statsFn,
	}
}

// ObserveHTTPRequest records one completed HTTP API request for Prometheus counters & duration histograms.
func (m *Metrics) ObserveHTTPRequest(method, route string, status int, dur time.Duration) {
	if m == nil {
		return
	}
	sec := dur.Seconds()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.httpCounts[httpReqKey{method: method, route: route, status: status}]++
	h, ok := m.httpDurs[route]
	if !ok {
		h = &histData{counts: make([]uint64, len(httpBuckets))}
		m.httpDurs[route] = h
	}
	for i, bound := range httpBuckets {
		if sec <= bound {
			h.counts[i]++
		}
	}
	h.sum += sec
	h.count++
}

// ObserveModelCall records one model call from OpsService's usage hook.
func (m *Metrics) ObserveModelCall(rec core.UsageCallRecord) {
	if m == nil {
		return
	}
	outcome := "ok"
	if rec.Failed {
		if rec.Failure != nil && *rec.Failure != "" {
			outcome = string(*rec.Failure)
		} else {
			outcome = "failed"
		}
	}
	m.mu.Lock()
	m.modelCounts[modelCallKey{provider: rec.Provider, model: rec.Model, kind: rec.Kind, outcome: outcome}]++
	m.mu.Unlock()
}

// Handler returns an isolated http.Handler serving ONLY GET /metrics in Prometheus text exposition format.
func (m *Metrics) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(m.Render(r.Context())))
	})
	return mux
}

// Render formats all metrics in standard Prometheus text exposition format.
func (m *Metrics) Render(ctx context.Context) string {
	var b strings.Builder

	m.mu.Lock()
	httpCounts := make([]struct {
		k httpReqKey
		v uint64
	}, 0, len(m.httpCounts))
	for k, v := range m.httpCounts {
		httpCounts = append(httpCounts, struct {
			k httpReqKey
			v uint64
		}{k, v})
	}
	httpRoutes := make([]string, 0, len(m.httpDurs))
	httpDurs := make(map[string]histData, len(m.httpDurs))
	for r, h := range m.httpDurs {
		httpRoutes = append(httpRoutes, r)
		cp := make([]uint64, len(h.counts))
		copy(cp, h.counts)
		httpDurs[r] = histData{counts: cp, sum: h.sum, count: h.count}
	}
	modelCounts := make([]struct {
		k modelCallKey
		v uint64
	}, 0, len(m.modelCounts))
	for k, v := range m.modelCounts {
		modelCounts = append(modelCounts, struct {
			k modelCallKey
			v uint64
		}{k, v})
	}
	m.mu.Unlock()

	sort.Slice(httpCounts, func(i, j int) bool {
		if httpCounts[i].k.route != httpCounts[j].k.route {
			return httpCounts[i].k.route < httpCounts[j].k.route
		}
		if httpCounts[i].k.method != httpCounts[j].k.method {
			return httpCounts[i].k.method < httpCounts[j].k.method
		}
		return httpCounts[i].k.status < httpCounts[j].k.status
	})
	sort.Strings(httpRoutes)
	sort.Slice(modelCounts, func(i, j int) bool {
		return modelCounts[i].k.provider+modelCounts[i].k.model+modelCounts[i].k.outcome <
			modelCounts[j].k.provider+modelCounts[j].k.model+modelCounts[j].k.outcome
	})

	b.WriteString("# HELP acentric_http_requests_total HTTP API requests answered by route, method, and status.\n")
	b.WriteString("# TYPE acentric_http_requests_total counter\n")
	for _, e := range httpCounts {
		fmt.Fprintf(&b, "acentric_http_requests_total{method=%q,route=%q,status=%q} %d\n",
			e.k.method, e.k.route, strconv.Itoa(e.k.status), e.v)
	}

	b.WriteString("# HELP acentric_http_request_duration_seconds HTTP API request duration in seconds by route.\n")
	b.WriteString("# TYPE acentric_http_request_duration_seconds histogram\n")
	for _, route := range httpRoutes {
		h := httpDurs[route]
		for i, bound := range httpBuckets {
			fmt.Fprintf(&b, "acentric_http_request_duration_seconds_bucket{route=%q,le=\"%g\"} %d\n", route, bound, h.counts[i])
		}
		fmt.Fprintf(&b, "acentric_http_request_duration_seconds_bucket{route=%q,le=\"+Inf\"} %d\n", route, h.count)
		fmt.Fprintf(&b, "acentric_http_request_duration_seconds_sum{route=%q} %g\n", route, h.sum)
		fmt.Fprintf(&b, "acentric_http_request_duration_seconds_count{route=%q} %d\n", route, h.count)
	}

	b.WriteString("# HELP acentric_model_calls_total Model calls executed by provider, model, kind, and outcome.\n")
	b.WriteString("# TYPE acentric_model_calls_total counter\n")
	for _, e := range modelCounts {
		fmt.Fprintf(&b, "acentric_model_calls_total{provider=%q,model=%q,kind=%q,outcome=%q} %d\n",
			e.k.provider, e.k.model, e.k.kind, e.k.outcome, e.v)
	}

	if m.statsFn != nil {
		if st, err := m.statsFn(ctx); err == nil {
			b.WriteString("# HELP acentric_actors Current actors by status.\n")
			b.WriteString("# TYPE acentric_actors gauge\n")
			fmt.Fprintf(&b, "acentric_actors{status=\"working\"} %d\n", st.Actors.Working)
			fmt.Fprintf(&b, "acentric_actors{status=\"idle\"} %d\n", st.Actors.Idle)
			fmt.Fprintf(&b, "acentric_actors{status=\"archived\"} %d\n", st.Actors.Archived)

			b.WriteString("# HELP acentric_tasks_running Currently running tasks by kind.\n")
			b.WriteString("# TYPE acentric_tasks_running gauge\n")
			fmt.Fprintf(&b, "acentric_tasks_running{kind=\"bash\"} %d\n", st.Tasks.Bash)
			fmt.Fprintf(&b, "acentric_tasks_running{kind=\"code\"} %d\n", st.Tasks.Code)
			fmt.Fprintf(&b, "acentric_tasks_running{kind=\"schedule\"} %d\n", st.Tasks.Schedule)

			b.WriteString("# HELP acentric_machines Current machines by kind and state.\n")
			b.WriteString("# TYPE acentric_machines gauge\n")
			fmt.Fprintf(&b, "acentric_machines{kind=\"connected\",state=\"online\"} %d\n", st.Machines.Connected.Online)
			fmt.Fprintf(&b, "acentric_machines{kind=\"connected\",state=\"total\"} %d\n", st.Machines.Connected.Total)
			fmt.Fprintf(&b, "acentric_machines{kind=\"sandbox\",state=\"online\"} %d\n", st.Machines.Sandbox.Online)
			fmt.Fprintf(&b, "acentric_machines{kind=\"sandbox\",state=\"total\"} %d\n", st.Machines.Sandbox.Total)

			b.WriteString("# HELP acentric_uptime_seconds Server uptime in seconds.\n")
			b.WriteString("# TYPE acentric_uptime_seconds gauge\n")
			fmt.Fprintf(&b, "acentric_uptime_seconds %g\n", float64(st.UptimeMs)/1000.0)
		}
	}

	b.WriteString("# HELP acentric_go_goroutines Current Go goroutine count.\n")
	b.WriteString("# TYPE acentric_go_goroutines gauge\n")
	fmt.Fprintf(&b, "acentric_go_goroutines %d\n", runtime.NumGoroutine())

	return b.String()
}
