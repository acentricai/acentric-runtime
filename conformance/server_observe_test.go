package conformance_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

var requestIDShape = regexp.MustCompile(`^[0-9a-f]{16}$`)

// Every answer says its request's ID, and a failure's body says the same one.
func TestEveryAnswerSaysItsRequest(t *testing.T) {
	harness.Spec(t, "SRV-038")
	harness.Spec(t, "PROTO-002")
	rt := harness.Start(t)

	seen := map[string]bool{}
	for _, path := range []string{"/v1/health", "/v1/me", "/v1/no-such-route", "/health/live"} {
		resp, body := rt.GetRaw(t, rt.NewClient(t), path, "")
		id := resp.Header.Get("X-Request-Id")
		if !requestIDShape.MatchString(id) {
			t.Fatalf("%s: X-Request-Id is %q, not 16 hex characters", path, id)
		}
		if seen[id] {
			t.Fatalf("%s: X-Request-Id %s was another request's", path, id)
		}
		seen[id] = true
		if resp.StatusCode < 400 {
			continue
		}
		var failed protocol.ErrorEnvelope
		if err := json.Unmarshal(body, &failed); err != nil {
			t.Fatalf("%s: %v in %s", path, err, body)
		}
		if failed.Error.RequestID != id {
			t.Fatalf("%s: the body says requestId %q, the header %q", path, failed.Error.RequestID, id)
		}
	}
}

// Signing in as an email that failed five times is refused for a while, whatever is given, and
// the refusal says for how long.
func TestSigningInThatFailsTooOftenWaits(t *testing.T) {
	harness.Spec(t, "SRV-038")
	rt := harness.Start(t)

	signIn := func(email, password string) (*http.Response, protocol.ErrorEnvelope) {
		var failed protocol.ErrorEnvelope
		resp := rt.DoJSON(t, rt.NewClient(t), http.MethodPost, "/v1/sign-in", protocol.SignInRequest{Email: email, Password: password}, "", &failed)
		return resp, failed
	}
	refused := func(wait string) {
		t.Helper()
		resp, failed := signIn("owner@example.com", "strong-password-1")
		if resp.StatusCode != http.StatusTooManyRequests || failed.Error.Code != protocol.ErrRateLimited {
			t.Fatalf("expected 429 rate_limited, got %d %+v", resp.StatusCode, failed.Error)
		}
		if got := resp.Header.Get("Retry-After"); got != wait {
			t.Fatalf("expected Retry-After %s, got %q", wait, got)
		}
		if !strings.Contains(failed.Error.Message, "try again in "+wait+" seconds") {
			t.Fatalf("the refusal does not say how long: %q", failed.Error.Message)
		}
	}
	fail := func(times int) {
		t.Helper()
		for range times {
			if resp, _ := signIn("owner@example.com", "wrong-password"); resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("a wrong password: expected 401, got %d", resp.StatusCode)
			}
		}
	}
	works := func() {
		t.Helper()
		if resp, failed := signIn("owner@example.com", "strong-password-1"); resp.StatusCode != http.StatusOK {
			t.Fatalf("expected the sign-in to work, got %d %+v", resp.StatusCode, failed.Error)
		}
	}

	// Before there is an owner, failures count as well.
	for range 5 {
		if resp, _ := signIn("early@example.com", "wrong-password"); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("no owner yet: expected 401, got %d", resp.StatusCode)
		}
	}
	if resp, _ := signIn("early@example.com", "wrong-password"); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("no owner yet: expected the sixth try to be refused, got %d", resp.StatusCode)
	}
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")

	// Four failures are let be.
	fail(4)
	works()
	// The count starts again after a sign-in that works: the fifth failure after it waits 30 s.
	fail(5)
	refused("30")
	rt.Advance(29*time.Second + 500*time.Millisecond)
	refused("1")
	rt.Advance(time.Second)
	// Each failure after the fifth doubles the wait.
	fail(1)
	refused("60")
	rt.Advance(time.Minute)
	fail(1)
	refused("120")
	// Other emails are not held up by it.
	if resp, _ := signIn("someone@example.com", "wrong-password"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("another email: expected 401, got %d", resp.StatusCode)
	}
	// At most 15 minutes.
	for range 6 {
		rt.Advance(16 * time.Minute)
		fail(1)
	}
	refused("900")
	// A day without failures, and the count starts again.
	rt.Advance(25 * time.Hour)
	fail(4)
	works()
}

// The log tells of each request and each turn that ended, and of each call of a model that
// failed; the metrics count them, with their times, tokens and cost.
func TestLogAndMetricsTellWhatTheServerDid(t *testing.T) {
	harness.Spec(t, "SRV-038")
	harness.Spec(t, "SRV-028")
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{
		Provider: "fake", Name: "fake-acc", APIKey: "valid-key",
	}, "", nil)
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Observed."},
		Tools:        []protocol.AgentToolDef{{Name: "lookup", Description: "Looks up.", Schema: map[string]any{"type": "object"}}},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// observed", def, func(_ string, args json.RawMessage, _ func(string) (string, bool, error)) protocol.CallOutcome {
		if strings.Contains(string(args), "missing") {
			return protocol.CallOutcome{OK: false, Kind: "error", Error: &protocol.CallError{Name: "Error", Message: "not found"}}
		}
		b, _ := json.Marshal("found")
		return protocol.CallOutcome{OK: true, Value: b}
	}, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "obs", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.1.0"}, Code: "// observed",
	}, "", nil)
	var made protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/obs/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &made)
	actor := made.Actor.ID

	// A turn that calls a tool and ends well: its second call uses what the fake provider says
	// without being told (20 in, 10 out).
	rt.EnqueueFakeReplyWithUsage("fake", "", protocol.Usage{Input: 120, Output: 30, CacheRead: 7}, protocol.ToolCall{ID: "call_1", Name: "lookup", Arguments: json.RawMessage(`{}`)},
		protocol.ToolCall{ID: "call_2", Name: "lookup", Arguments: json.RawMessage(`{"what":"missing"}`)})
	rt.EnqueueFakeReply("fake", "done")
	send := func() {
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+actor+"/inputs", protocol.SendInputRequest{Type: "msg", Payload: json.RawMessage(`{}`)}, "", nil)
		if resp.StatusCode >= 300 {
			t.Fatalf("send: %d", resp.StatusCode)
		}
		rt.WaitActorIdle(t, actor)
	}
	send()
	// A turn whose model call fails.
	rt.EnqueueFakeError("fake", protocol.FailureAuth, false, "the key was refused")
	send()

	rt.GetRaw(t, rt.NewClient(t), "/v1/me", "")
	rt.GetRaw(t, rt.NewClient(t), "/v1/no-such-route", "")
	rt.GetRaw(t, rt.NewClient(t), "/health/live", "")
	var key protocol.CreateKeyResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{
		Name: "observer", Scope: protocol.KeyScope{Kind: protocol.ScopeEngine}, Permissions: []protocol.Permission{protocol.PermActorsRead},
	}, "", &key)
	if resp, _ := rt.GetRaw(t, rt.NewClient(t), "/v1/actors/"+actor, key.Token); resp.StatusCode != http.StatusOK {
		t.Fatalf("read the actor with a key: %d", resp.StatusCode)
	}

	log := rt.Log()
	lines := strings.Split(log, "\n")
	has := func(what string, fields ...string) string {
		t.Helper()
		for _, line := range lines {
			if !strings.Contains(line, what) {
				continue
			}
			all := true
			for _, f := range fields {
				all = all && strings.Contains(line, f)
			}
			if all {
				return line
			}
		}
		t.Fatalf("no line %s with %v in the log:\n%s", what, fields, log)
		return ""
	}
	if line := has(`level=INFO msg=request`, "method=POST", `route="POST /v1/actors/{actor}/inputs"`, "status=202", "requestId=", "ms="); !strings.HasSuffix(line, " by=owner") {
		t.Fatalf("expected a request of the owner's to say by=owner: %s", line)
	}
	if line := has(`level=INFO msg=request`, `route="GET /v1/actors/{actor}"`, "status=200"); !strings.HasSuffix(line, " by="+key.Key.ID) {
		t.Fatalf("expected a request with a key to say its ID: %s", line)
	}
	has(`level=DEBUG msg=request`, "route=other", "status=404")
	has(`level=DEBUG msg=request`, "route=health", "status=200")
	has(`level=DEBUG msg="tool called"`, "actor="+actor, "tool=lookup", "kind=agent", "outcome=error")
	has(`level=INFO msg=request`, `route="GET /v1/me"`, "status=401")
	has(`level=DEBUG msg="turn started"`, "actor="+actor, "agent=")
	has(`level=INFO msg="turn ended"`, "actor="+actor, "end=ok", "ms=")
	has(`level=WARN msg="turn ended"`, "actor="+actor, "end=failed", "reason=")
	has(`level=DEBUG msg="model called"`, "actor="+actor, "kind=turn", "provider=fake", "model=fake-default")
	has(`level=WARN msg="model call failed"`, "actor="+actor, "provider=fake", "failure=auth")
	has(`level=DEBUG msg="tool called"`, "actor="+actor, "tool=lookup", "kind=agent", "outcome=ok")
	for _, line := range lines {
		if strings.Contains(line, "valid-key") || strings.Contains(line, "strong-password-1") {
			t.Fatalf("a secret is in the log: %s", line)
		}
	}

	resp, err := http.Get(rt.MetricsURL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	metrics := string(raw)
	for _, want := range []string{
		"acentric_turns_started_total 2",
		`acentric_turns_ended_total{end="ok"} 1`,
		`acentric_turns_ended_total{end="failed"} 1`,
		`acentric_turn_duration_seconds_count{end="ok"} 1`,
		`acentric_model_calls_total{provider="fake",model="fake-default",kind="turn",outcome="ok"} 2`,
		`acentric_model_calls_total{provider="fake",model="fake-default",kind="turn",outcome="auth"} 1`,
		`acentric_model_call_duration_seconds_count{provider="fake"} 3`,
		`acentric_model_tokens_total{provider="fake",model="fake-default",type="input"} 140`,
		`acentric_model_tokens_total{provider="fake",model="fake-default",type="output"} 40`,
		`acentric_model_cost_dollars_total{provider="fake",model="fake-default"} `,
		`acentric_model_tokens_total{provider="fake",model="fake-default",type="cache_read"} 7`,
		`acentric_tool_calls_total{kind="agent",outcome="ok"} 1`,
		`acentric_tool_calls_total{kind="agent",outcome="error"} 1`,
		`acentric_tool_call_duration_seconds_count{kind="agent"} 2`,
		`acentric_http_requests_total{route="POST /v1/actors/{actor}/inputs",method="POST",status="202"} 2`,
		`acentric_build_info{version="` + protocol.Version + `"`,
		"acentric_process_start_time_seconds ",
		"acentric_process_heap_used_bytes ",
		"# TYPE acentric_backup_failures_total counter",
		"# TYPE acentric_retention_removed_total counter",
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("missing %q in /metrics:\n%s", want, metrics)
		}
	}
}

// A stream of an actor's events with nothing to say says it is there.
func TestEventStreamsSayTheyAreThere(t *testing.T) {
	harness.Spec(t, "SRV-038")
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{KeepAlive: 50 * time.Millisecond})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Quiet."},
		Inputs:       []protocol.AgentInputDef{{Type: "msg", Schema: map[string]any{"type": "object"}}},
	}
	rt.RegisterScriptedBundle("// quiet", def, nil, nil, nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "quiet", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.1.0"}, Code: "// quiet",
	}, "", nil)
	var made protocol.CreateActorResponse
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/quiet/actors", protocol.CreateActorRequest{
		Model: protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
	}, "", &made)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, rt.BaseURL+"/v1/actors/"+made.Actor.ID+"/events", nil)
	resp, err := rt.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events: %d", resp.StatusCode)
	}
	read := bufio.NewReader(resp.Body)
	alive := 0
	for alive < 2 {
		line, err := read.ReadString('\n')
		if err != nil {
			t.Fatalf("the stream ended before it said it is there twice: %v", err)
		}
		if line == ": alive\n" {
			alive++
		}
	}
}

// readiness is what a server run as a program says at path.
func readiness(t *testing.T, url string) (int, protocol.Readiness) {
	t.Helper()
	var said protocol.Readiness
	code := call(t, http.MethodGet, url, "", nil, &said)
	return code, said
}

// startServer runs the server as a program on a free port, with env, until it answers.
func startServer(t *testing.T, env ...string) *serverProcess {
	t.Helper()
	addr := freeAddr(t)
	host, port, _ := strings.Cut(addr, ":")
	data := t.TempDir()
	p := runServerAt(t, "http://"+addr, data, append([]string{
		"ACENTRIC_HOST=" + host, "ACENTRIC_PORT=" + port, "ACENTRIC_DATA=" + data, "ACENTRIC_UPDATE_CHECK=off",
	}, env...))
	p.healthy(t, 30*time.Second)
	return p
}

// A server says at /health whether it takes requests, and why not, and at /health/live that
// its process is there. Told to stop, it says so at /health for a while, answering still, and
// then stops well. Its log is a line of JSON for each request.
func TestServerSaysWhetherItTakesRequests(t *testing.T) {
	harness.Spec(t, "SRV-038")
	p := startServer(t, "ACENTRIC_WORKERD_BIN="+fakeWorkerd(t), "ACENTRIC_LOG_FORMAT=json")

	// Its workerd does not start: it answers, and says it is not ready.
	code, said := readiness(t, p.url+"/health")
	if code != http.StatusServiceUnavailable || said.OK || said.Version != protocol.Version || !contains(said.Problems, "no process runs agents' code") {
		t.Fatalf("expected 503 with no process running agents' code, got %d %+v", code, said)
	}
	if code, said := readiness(t, p.url+"/health/live"); code != http.StatusOK || !said.OK || said.Version != protocol.Version {
		t.Fatalf("expected /health/live 200, got %d %+v", code, said)
	}

	resp, err := http.Get(p.url + "/v1/me")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	id := resp.Header.Get("X-Request-Id")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(p.printed(), `"requestId":"`+id+`"`) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	var request, workerd map[string]any
	for _, line := range strings.Split(p.printed(), "\n") {
		var fields map[string]any
		if json.Unmarshal([]byte(line), &fields) != nil {
			continue
		}
		if fields["msg"] == "request" && fields["requestId"] == id {
			request = fields
		}
		if fields["msg"] == "workerd did not start" {
			workerd = fields
		}
	}
	if request == nil || request["level"] != "info" || request["method"] != "GET" || request["route"] != "GET /v1/me" || request["status"] != float64(401) || request["ms"] == nil {
		t.Fatalf("expected a request line for %s, got %v in:\n%s", id, request, p.printed())
	}
	if workerd == nil || workerd["level"] != "error" || workerd["error"] == nil {
		t.Fatalf("expected the server to say its workerd did not start:\n%s", p.printed())
	}

	told := time.Now()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	stopping := false
	for time.Since(told) < 2*time.Second && !stopping {
		code, said := readiness(t, p.url+"/health")
		stopping = code == http.StatusServiceUnavailable && contains(said.Problems, "it is stopping")
		if !stopping {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !stopping {
		t.Fatalf("expected /health to say the server is stopping:\n%s", p.printed())
	}
	if code, _ := readiness(t, p.url+"/health/live"); code != http.StatusOK {
		t.Fatalf("expected the server to answer while it drains, got %d", code)
	}
	select {
	case <-p.exited:
	case <-time.After(30 * time.Second):
		t.Fatalf("the server did not stop:\n%s", p.printed())
	}
	if took := time.Since(told); took < 2500*time.Millisecond {
		t.Fatalf("the server stopped %s after it was told: it did not drain", took)
	}
	if p.err != nil {
		t.Fatalf("expected the server to stop well, it ended %v:\n%s", p.err, p.printed())
	}
	if !strings.Contains(p.printed(), `"msg":"stopping"`) {
		t.Fatalf("expected the server to say it is stopping:\n%s", p.printed())
	}
}

// Agents' code runs in as many workerd processes as ACENTRIC_CODE_PROCESSES says, started with
// the server; when none runs, one is started again.
func TestServerRunsAgentsCodeInItsProcesses(t *testing.T) {
	harness.Spec(t, "SRV-038")
	workerd := harness.WorkerdBinary()
	if workerd == "" {
		t.Skip("no workerd on this machine (install it, or set ACENTRIC_WORKERD_BIN)")
	}
	p := startServer(t, "ACENTRIC_WORKERD_BIN="+workerd, "ACENTRIC_CODE_PROCESSES=3")
	ready := func() {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			code, said := readiness(t, p.url+"/health")
			if code == http.StatusOK && said.OK {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected /health 200, got %d %+v:\n%s", code, said, p.printed())
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	ready()
	children := func() []int {
		t.Helper()
		out, _ := exec.Command("pgrep", "-P", strconv.Itoa(p.cmd.Process.Pid)).Output()
		var pids []int
		for _, f := range strings.Fields(string(out)) {
			if pid, err := strconv.Atoi(f); err == nil {
				pids = append(pids, pid)
			}
		}
		return pids
	}
	if got := children(); len(got) != 3 {
		t.Fatalf("expected 3 workerd processes, got %d", len(got))
	}
	for _, pid := range children() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	time.Sleep(300 * time.Millisecond)
	ready()
	if got := children(); len(got) != 3 {
		t.Fatalf("expected 3 workerd processes once they were started again, got %d", len(got))
	}
}

func contains(all []string, one string) bool {
	for _, each := range all {
		if each == one {
			return true
		}
	}
	return false
}
