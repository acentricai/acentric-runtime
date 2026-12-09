package machines_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// world is a server with its owner signed in and a key of each kind a route of machines tells
// apart: one that may keep machines, one that may run on them, one that may keep the server, one
// of the whole server that may do none of these, and one of an agent.
type world struct {
	rt     *harness.Runtime
	manage string
	run    string
	ops    string
	other  string
	agent  string
}

func start(t *testing.T) *world {
	t.Helper()
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	w := &world{rt: rt}
	engine := protocol.KeyScope{Kind: protocol.ScopeEngine}
	w.manage = w.key(t, "manage", engine, protocol.PermMachinesManage)
	w.run = w.key(t, "run", engine, protocol.PermMachinesRun)
	w.ops = w.key(t, "ops", engine, protocol.PermOpsManage)
	w.other = w.key(t, "other", engine, protocol.PermActorsRead)
	w.agent = w.key(t, "agent", protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: "support"})
	return w
}

// withSandboxes is a world whose fake-cloud sandboxes boot a machine program of their own, and
// whose server hands out a Linux machine program for templates.
func withSandboxes(t *testing.T) *world {
	t.Helper()
	w := start(t)
	w.rt.EnableAutoSandboxDaemons(t)
	w.rt.HandOutLinuxProgram()
	return w
}

func (w *world) key(t *testing.T, name string, scope protocol.KeyScope, perms ...protocol.Permission) string {
	t.Helper()
	var res protocol.CreateKeyResponse
	resp := w.rt.DoJSON(t, w.rt.Client, http.MethodPost, "/v1/keys", protocol.CreateKeyRequest{Name: name, Scope: scope, Permissions: perms}, "", &res)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("making key %s: %d", name, resp.StatusCode)
	}
	return res.Token
}

// answer is what the server answered.
type answer struct {
	status int
	body   json.RawMessage
}

// call asks as the owner.
func (w *world) call(t *testing.T, method, path string, body any) answer {
	t.Helper()
	return w.do(t, w.rt.Client, "", method, path, body)
}

// as asks with a key, or with nothing when token is "".
func (w *world) as(t *testing.T, token, method, path string, body any) answer {
	t.Helper()
	return w.do(t, w.rt.NewClient(t), token, method, path, body)
}

// do asks, with a JSON body when body is not nil, and answers what came back as it came.
func (w *world) do(t *testing.T, client *http.Client, token, method, path string, body any) answer {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, w.rt.BaseURL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer{resp.StatusCode, raw}
}

func (a answer) code() protocol.ErrorCode {
	var env protocol.ErrorEnvelope
	_ = json.Unmarshal(a.body, &env)
	return env.Error.Code
}

func (a answer) message() string {
	var env protocol.ErrorEnvelope
	_ = json.Unmarshal(a.body, &env)
	return env.Error.Message
}

func (a answer) object(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(a.body, &m); err != nil {
		t.Fatalf("not an object: %s", a.body)
	}
	return m
}

func (a answer) into(t *testing.T, out any) {
	t.Helper()
	if err := json.Unmarshal(a.body, out); err != nil {
		t.Fatalf("decoding %s: %v", a.body, err)
	}
}

func want(t *testing.T, a answer, status int) {
	t.Helper()
	if a.status != status {
		t.Fatalf("want %d, got %d: %s", status, a.status, a.body)
	}
}

func wantError(t *testing.T, a answer, status int, code protocol.ErrorCode) {
	t.Helper()
	if a.status != status || a.code() != code {
		t.Fatalf("want %d %s, got %d: %s", status, code, a.status, a.body)
	}
}

// wantFields says an object has these fields and no others; a name ending in ? may be absent.
func wantFields(t *testing.T, obj map[string]any, fields ...string) {
	t.Helper()
	known := map[string]bool{}
	for _, f := range fields {
		name, optional := strings.CutSuffix(f, "?")
		known[name] = true
		if _, ok := obj[name]; !ok && !optional {
			t.Errorf("no field %q in %v", name, keys(obj))
		}
	}
	for k := range obj {
		if !known[k] {
			t.Errorf("a field the spec does not have: %q", k)
		}
	}
}

func keys(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func child(t *testing.T, obj map[string]any, field string) map[string]any {
	t.Helper()
	m, ok := obj[field].(map[string]any)
	if !ok {
		t.Fatalf("%s is not an object: %v", field, obj[field])
	}
	return m
}

var (
	machineFields   = []string{"id", "name", "kind", "agents", "enrolled", "online", "os", "arch", "home", "hostname", "version", "current", "sandbox", "createdAt", "enrolledAt", "lastSeenAt"}
	detailFields    = []string{"account", "provider", "providerSandboxId", "template", "size", "idleTimeoutSeconds", "state"}
	tokenFields     = []string{"machine", "token", "expiresAt"}
	commandFields   = []string{"id", "machine", "command", "cwd", "timeout", "status", "exit", "stoppedBy?", "ranMs", "bytes", "lines", "tail", "log", "error?", "images?", "startedAt", "endedAt", "output?"}
	providerFields  = []string{"id", "name", "idle", "sizes", "defaultSize"}
	sizeFields      = []string{"id", "name", "vcpu", "memoryGB", "diskGB"}
	accountFields   = []string{"id", "provider", "name", "account", "config", "sandboxes", "createdAt"}
	templateFields  = []string{"id", "account", "name", "base", "providerTemplateId", "script", "status", "output", "error", "createdAt", "finishedAt"}
	upgradeFields   = []string{"machine", "name", "fromVersion?", "toVersion", "status", "error?"}
	listFields      = []string{"items"}
	writeFileFields = []string{"path", "size"}
)

// whoMay checks that each key of may is let through, and that the other keys of the world are
// refused as forbidden. A call each key is let through on must not change what the next asks.
func whoMay(t *testing.T, w *world, may []string, method, path string, body any) {
	t.Helper()
	for _, k := range may {
		if a := w.as(t, k, method, path, body); a.status == http.StatusForbidden || a.status == http.StatusUnauthorized {
			t.Fatalf("a key that may was refused: %d %s", a.status, a.body)
		}
	}
	othersRefused(t, w, may, method, path, body)
}

// othersRefused checks that the keys of the world not in may are refused as forbidden.
func othersRefused(t *testing.T, w *world, may []string, method, path string, body any) {
	t.Helper()
	for _, k := range []string{w.manage, w.run, w.ops, w.other, w.agent} {
		if !slices.Contains(may, k) {
			wantError(t, w.as(t, k, method, path, body), http.StatusForbidden, protocol.ErrForbidden)
		}
	}
}

// unauthorized checks that a call with no session or key is refused as unauthorized.
func unauthorized(t *testing.T, w *world, method, path string, body any) {
	t.Helper()
	wantError(t, w.as(t, "", method, path, body), http.StatusUnauthorized, protocol.ErrUnauthorized)
}

// machine adds a connected machine for every agent.
func (w *world) machine(t *testing.T, name string) protocol.MachineTokenResponse {
	t.Helper()
	a := w.call(t, http.MethodPost, "/v1/machines", map[string]any{"name": name, "agents": "*"})
	want(t, a, http.StatusCreated)
	var res protocol.MachineTokenResponse
	a.into(t, &res)
	return res
}

// online adds a connected machine and connects a machine program to it.
func (w *world) online(t *testing.T, name string) (protocol.MachineTokenResponse, *harness.LoopbackDaemon) {
	t.Helper()
	m := w.machine(t, name)
	d := w.rt.StartLoopbackDaemon(t, m.Machine.ID, m.Token)
	return m, d
}

func (w *world) get(t *testing.T, machine string) protocol.Machine {
	t.Helper()
	a := w.call(t, http.MethodGet, "/v1/machines/"+machine, nil)
	want(t, a, http.StatusOK)
	var m protocol.Machine
	a.into(t, &m)
	return m
}

// account adds a fake-cloud account, and waits for its base to be built.
func (w *world) account(t *testing.T, name string) protocol.SandboxAccount {
	t.Helper()
	a := w.call(t, http.MethodPost, "/v1/sandbox-accounts", map[string]any{"provider": "fake-cloud", "name": name, "apiKey": "sb-valid-key"})
	want(t, a, http.StatusCreated)
	var acc protocol.SandboxAccount
	a.into(t, &acc)
	w.rt.WaitSandboxTemplate(t, name, "base")
	return acc
}

// template builds a template of an account, and waits for it.
func (w *world) template(t *testing.T, account, name string) protocol.SandboxTemplate {
	t.Helper()
	a := w.call(t, http.MethodPost, "/v1/sandbox-accounts/"+account+"/templates", map[string]any{"name": name, "script": "echo setup"})
	want(t, a, http.StatusAccepted)
	return w.rt.WaitSandboxTemplate(t, account, name)
}

// sandbox makes a sandbox of an account, and waits for its machine program to connect.
func (w *world) sandbox(t *testing.T, account, name string) protocol.Machine {
	t.Helper()
	a := w.call(t, http.MethodPost, "/v1/sandboxes", map[string]any{"account": account, "name": name, "agents": "*", "wait": 10})
	want(t, a, http.StatusCreated)
	var m protocol.Machine
	a.into(t, &m)
	if !m.Online {
		t.Fatalf("sandbox %s is not online: %s", name, a.body)
	}
	return m
}

// run runs a command as the owner, and waits for it to end.
func (w *world) runCommand(t *testing.T, machine, command string) protocol.MachineCommand {
	t.Helper()
	a := w.call(t, http.MethodPost, "/v1/machines/"+machine+"/commands", map[string]any{"command": command, "wait": 20})
	want(t, a, http.StatusOK)
	var c protocol.MachineCommand
	a.into(t, &c)
	return c
}

// publicKey is a new Ed25519 public key, in base64, and its private key.
func publicKey(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(pub), priv
}
