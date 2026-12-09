// Package providers_test proves specs/providers/. A test is named after what it proves: an
// endpoint (`POST /v1/accounts`), and within it `who may`, a response's status, an error
// (`409 name_taken`, or `400 invalid_request: <when>`), or a behaviour's title; or, at the top,
// a behaviour of a group of the API, or what a field of the types says, by its title.
package providers_test

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// world is a server with its owner signed in and three keys: one that may manage accounts, one
// of the whole server that may not, and one of an agent.
type world struct {
	rt     *harness.Runtime
	manage string
	other  string
	agent  string
}

func start(t *testing.T) *world {
	t.Helper()
	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	w := &world{rt: rt}
	w.manage = w.key(t, "manage", protocol.KeyScope{Kind: protocol.ScopeEngine}, protocol.PermAccountsManage)
	w.other = w.key(t, "other", protocol.KeyScope{Kind: protocol.ScopeEngine}, protocol.PermActorsRead)
	w.agent = w.key(t, "agent", protocol.KeyScope{Kind: protocol.ScopeAgent, Agent: "support"})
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
	var raw json.RawMessage
	resp := w.rt.DoJSON(t, w.rt.Client, method, path, body, "", &raw)
	return answer{resp.StatusCode, raw}
}

// as asks with a key, or with nothing when token is "".
func (w *world) as(t *testing.T, token, method, path string, body any) answer {
	t.Helper()
	var raw json.RawMessage
	resp := w.rt.DoJSON(t, w.rt.NewClient(t), method, path, body, token, &raw)
	return answer{resp.StatusCode, raw}
}

func (a answer) code() protocol.ErrorCode {
	var env protocol.ErrorEnvelope
	_ = json.Unmarshal(a.body, &env)
	return env.Error.Code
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

var (
	providerFields = []string{"id", "name", "auth", "plan", "webSearch", "format", "callIds", "needsSqlite", "renewBefore", "signedOutOnAuthFailure", "compaction", "cache", "models"}
	accountFields  = []string{"id", "provider", "name", "credential", "baseUrl", "signIn", "default", "actors", "createdAt"}
	signInFields   = []string{"id", "provider", "flow", "url", "userCode", "account", "expiresAt"}
	modelFields    = []string{"id", "name", "contextWindow", "maxInput", "maxOutput", "input", "price", "levels", "reasoning"}
	reasonFields   = []string{"kept", "boundTo", "onMismatch?", "readableFrom", "levelInPlace", "toolsInPlace"}
	priceFields    = []string{"input", "output", "cacheRead?", "cacheWrites?", "longContext?", "multipliers?"}
	tierFields     = []string{"over", "input", "output", "cacheRead?", "cacheWrites?"}
	writeFields    = []string{"retention", "ttl", "price"}
	multFields     = []string{"field", "value", "times", "from?"}
)

// account adds an account of the fake provider with a key it takes, a second later than the
// last, so that the newest is always the last made.
func (w *world) account(t *testing.T, name string, extra map[string]any) protocol.Account {
	t.Helper()
	w.rt.Advance(time.Second)
	body := map[string]any{"provider": "fake", "name": name, "apiKey": "valid-key"}
	for k, v := range extra {
		body[k] = v
	}
	a := w.call(t, http.MethodPost, "/v1/accounts", body)
	want(t, a, http.StatusCreated)
	var acc protocol.Account
	a.into(t, &acc)
	return acc
}

func (w *world) get(t *testing.T, id string) protocol.Account {
	t.Helper()
	a := w.call(t, http.MethodGet, "/v1/accounts/"+id, nil)
	want(t, a, http.StatusOK)
	var acc protocol.Account
	a.into(t, &acc)
	return acc
}

// signIn starts a sign-in of the fake plan.
func (w *world) signIn(t *testing.T, body map[string]any) protocol.SignIn {
	t.Helper()
	if body == nil {
		body = map[string]any{"provider": "fake-plan", "name": "plan"}
	}
	a := w.call(t, http.MethodPost, "/v1/sign-ins", body)
	want(t, a, http.StatusCreated)
	var si protocol.SignIn
	a.into(t, &si)
	return si
}

// planAccount signs in to the fake plan, making an account.
func (w *world) planAccount(t *testing.T, name string) protocol.Account {
	t.Helper()
	si := w.signIn(t, map[string]any{"provider": "fake-plan", "name": name})
	a := w.call(t, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", map[string]any{"code": goodCode})
	want(t, a, http.StatusOK)
	var acc protocol.Account
	a.into(t, &acc)
	return acc
}

// goodCode is the code the fake plan takes; any other is a mistake it lets be put right.
const goodCode = "good-code-123"

// accountsWhoMay checks the owner and a key with accounts:manage may, and other keys may not.
func accountsWhoMay(t *testing.T, w *world, method, path string, body any) {
	t.Helper()
	if a := w.as(t, w.manage, method, path, body); a.status == http.StatusForbidden || a.status == http.StatusUnauthorized {
		t.Fatalf("a key with accounts:manage was refused: %d %s", a.status, a.body)
	}
	wantError(t, w.as(t, w.other, method, path, body), http.StatusForbidden, protocol.ErrForbidden)
	wantError(t, w.as(t, w.agent, method, path, body), http.StatusForbidden, protocol.ErrForbidden)
}
