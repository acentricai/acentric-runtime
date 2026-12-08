package providers_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestBehaviour(t *testing.T) {
	t.Run("A provider's first account is its default", func(t *testing.T) {
		w := start(t)
		first := w.account(t, "first", nil)
		second := w.account(t, "second", nil)
		if !first.Default || second.Default {
			t.Fatalf("first default %v, second default %v", first.Default, second.Default)
		}
		w.rt.Advance(time.Second)
		a := w.call(t, http.MethodPost, "/v1/accounts", map[string]any{"provider": "fake-alt", "name": "alt", "apiKey": "valid-key"})
		var alt protocol.Account
		a.into(t, &alt)
		if !alt.Default {
			t.Fatal("another provider's first account is not its default")
		}
	})

	t.Run("A provider has one default account", func(t *testing.T) {
		w := start(t)
		ids := []string{w.account(t, "a", nil).ID, w.account(t, "b", map[string]any{"default": true}).ID, w.account(t, "c", nil).ID}
		want(t, w.call(t, http.MethodPatch, "/v1/accounts/"+ids[2], map[string]any{"default": true}), http.StatusOK)
		defaults := 0
		for _, id := range ids {
			if w.get(t, id).Default {
				defaults++
			}
		}
		if defaults != 1 || !w.get(t, ids[2]).Default {
			t.Fatalf("%d defaults", defaults)
		}
	})

	t.Run("Deleting the default makes the newest left the default", func(t *testing.T) {
		w := start(t)
		a := w.account(t, "a", nil)
		b := w.account(t, "b", nil)
		c := w.account(t, "c", nil)
		if !a.Default {
			t.Fatal("the first is not the default")
		}
		want(t, w.call(t, http.MethodDelete, "/v1/accounts/"+a.ID, nil), http.StatusNoContent)
		if !w.get(t, c.ID).Default || w.get(t, b.ID).Default {
			t.Fatal("the newest left did not become the default")
		}
	})

	t.Run("Account names are unique across providers", func(t *testing.T) {
		w := start(t)
		w.account(t, "shared", nil)
		a := w.call(t, http.MethodPost, "/v1/accounts", map[string]any{"provider": "fake-alt", "name": "shared", "apiKey": "valid-key"})
		wantError(t, a, http.StatusConflict, protocol.ErrNameTaken)
	})

	t.Run("A key is never given back", func(t *testing.T) {
		w := start(t)
		const key = "valid-key-2"
		var answers []answer
		w.rt.Advance(time.Second)
		created := w.call(t, http.MethodPost, "/v1/accounts", map[string]any{"provider": "fake", "name": "a", "apiKey": key})
		var acc protocol.Account
		created.into(t, &acc)
		answers = append(answers,
			created,
			w.call(t, http.MethodGet, "/v1/accounts", nil),
			w.call(t, http.MethodGet, "/v1/accounts/"+acc.ID, nil),
			w.call(t, http.MethodPatch, "/v1/accounts/"+acc.ID, map[string]any{"apiKey": key}),
		)
		for _, a := range answers {
			if strings.Contains(string(a.body), key) {
				t.Fatalf("an answer carries the key: %s", a.body)
			}
		}
	})

	t.Run("An account in use is not deleted", func(t *testing.T) {
		w := start(t)
		acc := w.account(t, "a", nil)
		w.rt.SetAccountActors(acc.ID, 2)
		if got := w.get(t, acc.ID).Actors; got != 2 {
			t.Fatalf("actors is %d", got)
		}
		wantError(t, w.call(t, http.MethodDelete, "/v1/accounts/"+acc.ID, nil), http.StatusConflict, protocol.ErrConflict)
		w.rt.SetAccountActors(acc.ID, 0)
		want(t, w.call(t, http.MethodDelete, "/v1/accounts/"+acc.ID, nil), http.StatusNoContent)
	})

	t.Run("A key is checked with the provider", func(t *testing.T) {
		w := start(t)
		cases := []struct {
			key    string
			status int
			code   protocol.ErrorCode
		}{
			{"valid-key", http.StatusCreated, ""},
			{"wrong-key", http.StatusUnprocessableEntity, protocol.ErrProviderFailed},
			{"unavailable-key", http.StatusServiceUnavailable, protocol.ErrUnavailable},
		}
		for i, c := range cases {
			before := w.rt.FakeVerifyCalls()
			a := w.call(t, http.MethodPost, "/v1/accounts", map[string]any{"provider": "fake", "name": "k" + string(rune('a'+i)), "apiKey": c.key})
			if w.rt.FakeVerifyCalls() != before+1 {
				t.Fatalf("%s was not checked", c.key)
			}
			if c.code == "" {
				want(t, a, c.status)
			} else {
				wantError(t, a, c.status, c.code)
			}
		}
	})

	t.Run("A sign-in expires", func(t *testing.T) {
		w := start(t)
		si := w.signIn(t, nil)
		if si.ExpiresAt != w.rt.Now().Add(10*time.Minute).UnixMilli() {
			t.Fatalf("expires at %d, not ten minutes on", si.ExpiresAt)
		}
		w.rt.Advance(9 * time.Minute)
		want(t, w.call(t, http.MethodGet, "/v1/sign-ins/"+si.ID, nil), http.StatusOK)
		before := w.rt.FakePlanAbandoned()
		w.rt.Advance(2 * time.Minute)
		wantError(t, w.call(t, http.MethodGet, "/v1/sign-ins/"+si.ID, nil), http.StatusNotFound, protocol.ErrNotFound)
		if w.rt.FakePlanAbandoned() != before+1 {
			t.Fatal("the plan was not told the sign-in was given up")
		}
	})

	t.Run("A wrong code can be given again", func(t *testing.T) {
		w := start(t)
		si := w.signIn(t, nil)
		wantError(t, w.call(t, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", map[string]any{"code": "typo"}), http.StatusUnprocessableEntity, protocol.ErrProviderFailed)
		want(t, w.call(t, http.MethodGet, "/v1/sign-ins/"+si.ID, nil), http.StatusOK)
		want(t, w.call(t, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", map[string]any{"code": goodCode}), http.StatusOK)
	})

	t.Run("Signing an account in again keeps it", func(t *testing.T) {
		w := start(t)
		acc := w.planAccount(t, "plan")
		again := w.signIn(t, map[string]any{"account": acc.ID})
		a := w.call(t, http.MethodPost, "/v1/sign-ins/"+again.ID+"/complete", map[string]any{"code": goodCode})
		want(t, a, http.StatusOK)
		var got protocol.Account
		a.into(t, &got)
		if got.ID != acc.ID || got.Name != acc.Name || got.Default != acc.Default {
			t.Fatalf("was %+v, is %+v", acc, got)
		}
		if got.SignIn == nil || got.SignIn.SignedOut != "" {
			t.Fatalf("still signed out: %+v", got.SignIn)
		}
	})

	t.Run("Plan providers are off unless turned on", func(t *testing.T) {
		w := start(t)
		for _, id := range []string{"chatgpt", "claude"} {
			wantError(t, w.call(t, http.MethodGet, "/v1/providers/"+id, nil), http.StatusNotFound, protocol.ErrNotFound)
			wantError(t, w.call(t, http.MethodPost, "/v1/sign-ins", map[string]any{"provider": id, "name": "p-" + id}), http.StatusNotFound, protocol.ErrNotFound)
		}
	})
}
