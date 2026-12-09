package providers_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestAPI(t *testing.T) {
	t.Run("GET /v1/providers", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			for _, token := range []string{w.manage, w.other, w.agent} {
				want(t, w.as(t, token, http.MethodGet, "/v1/providers", nil), http.StatusOK)
			}
		})
		t.Run("200 ProviderListResponse", func(t *testing.T) {
			w := start(t)
			a := w.call(t, http.MethodGet, "/v1/providers", nil)
			want(t, a, http.StatusOK)
			var list struct {
				Items []map[string]any `json:"items"`
			}
			a.into(t, &list)
			wantFields(t, a.object(t), "items")
			if len(list.Items) == 0 {
				t.Fatal("no providers")
			}
			for _, p := range list.Items {
				wantFields(t, p, providerFields...)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, "", http.MethodGet, "/v1/providers", nil), http.StatusUnauthorized, protocol.ErrUnauthorized)
		})
		t.Run("Only the providers turned on are listed", func(t *testing.T) {
			w := start(t)
			var list protocol.ProviderListResponse
			w.call(t, http.MethodGet, "/v1/providers", nil).into(t, &list)
			ids := map[string]bool{}
			for _, p := range list.Items {
				ids[p.ID] = true
			}
			for _, id := range []string{"anthropic", "openai", "fireworks"} {
				if !ids[id] {
					t.Errorf("%s is not listed", id)
				}
			}
			for _, id := range []string{"chatgpt", "claude"} {
				if ids[id] {
					t.Errorf("%s is listed, but the server did not turn it on", id)
				}
			}
		})
	})

	t.Run("GET /v1/providers/{provider}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			for _, token := range []string{w.manage, w.other, w.agent} {
				want(t, w.as(t, token, http.MethodGet, "/v1/providers/anthropic", nil), http.StatusOK)
			}
		})
		t.Run("200 Provider", func(t *testing.T) {
			w := start(t)
			a := w.call(t, http.MethodGet, "/v1/providers/anthropic", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), providerFields...)
			var p protocol.Provider
			a.into(t, &p)
			if p.ID != "anthropic" {
				t.Fatalf("got %q", p.ID)
			}
			var raw struct {
				Models []map[string]any `json:"models"`
			}
			a.into(t, &raw)
			for _, m := range raw.Models {
				wantFields(t, m, modelFields...)
				reasoning, _ := m["reasoning"].(map[string]any)
				wantFields(t, reasoning, reasonFields...)
				price, _ := m["price"].(map[string]any)
				wantFields(t, price, priceFields...)
				tiers, _ := price["longContext"].([]any)
				for _, tier := range tiers {
					wantFields(t, tier.(map[string]any), tierFields...)
				}
				writes, _ := price["cacheWrites"].([]any)
				for _, w := range writes {
					wantFields(t, w.(map[string]any), writeFields...)
				}
				mults, _ := price["multipliers"].([]any)
				for _, m := range mults {
					wantFields(t, m.(map[string]any), multFields...)
				}
			}
			// Haiku is dearer for the whole of a call once its prompt is over 100,000 tokens.
			for _, m := range p.Models {
				if m.ID != "claude-haiku-5-5" {
					continue
				}
				if m.Price == nil || m.Price.Input != 0.1 || m.Price.Output != 0.5 || len(m.Price.LongContext) != 1 ||
					m.Price.LongContext[0].Over != 100_000 || m.Price.LongContext[0].Input != 0.5 || m.Price.LongContext[0].Output != 2.5 {
					t.Fatalf("Haiku's price is %+v", m.Price)
				}
				return
			}
			t.Fatal("no claude-haiku-5-5")
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, "", http.MethodGet, "/v1/providers/anthropic", nil), http.StatusUnauthorized, protocol.ErrUnauthorized)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/providers/nope", nil), http.StatusNotFound, protocol.ErrNotFound)
			wantError(t, w.call(t, http.MethodGet, "/v1/providers/chatgpt", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
	})

	t.Run("POST /v1/accounts", func(t *testing.T) {
		post := func(t *testing.T, w *world, body map[string]any) answer {
			return w.call(t, http.MethodPost, "/v1/accounts", body)
		}
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			accountsWhoMay(t, w, http.MethodPost, "/v1/accounts", map[string]any{"provider": "fake", "name": "by-key", "apiKey": "valid-key"})
		})
		t.Run("201 Account", func(t *testing.T) {
			w := start(t)
			a := post(t, w, map[string]any{"provider": "fake", "name": "main", "apiKey": "valid-key"})
			want(t, a, http.StatusCreated)
			wantFields(t, a.object(t), accountFields...)
			var acc protocol.Account
			a.into(t, &acc)
			if !strings.HasPrefix(acc.ID, "acc_") || acc.Provider != "fake" || acc.Name != "main" || acc.Credential != protocol.CredentialAPIKey || acc.SignIn != nil {
				t.Fatalf("got %+v", acc)
			}
		})
		t.Run("400 invalid_request: name is empty", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"provider": "fake", "name": " ", "apiKey": "valid-key"}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: apiKey is empty", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"provider": "fake", "name": "a", "apiKey": ""}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: The provider signs in instead of taking a key", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"provider": "fake-plan", "name": "a", "apiKey": "valid-key"}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: baseUrl for a provider that takes none", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"provider": "fake-strict", "name": "a", "apiKey": "valid-key", "baseUrl": "https://proxy.example.com"}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: baseUrl is not an http or https URL with a host", func(t *testing.T) {
			w := start(t)
			for _, u := range []string{"ftp://proxy.example.com", "https://", "not a url"} {
				wantError(t, post(t, w, map[string]any{"provider": "fake", "name": "a", "apiKey": "valid-key", "baseUrl": u}), 400, protocol.ErrInvalidRequest)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, "", http.MethodPost, "/v1/accounts", map[string]any{"provider": "fake", "name": "a", "apiKey": "valid-key"}), 401, protocol.ErrUnauthorized)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, w.other, http.MethodPost, "/v1/accounts", map[string]any{"provider": "fake", "name": "a", "apiKey": "valid-key"}), 403, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"provider": "nope", "name": "a", "apiKey": "valid-key"}), 404, protocol.ErrNotFound)
		})
		t.Run("409 name_taken", func(t *testing.T) {
			w := start(t)
			w.account(t, "main", nil)
			wantError(t, post(t, w, map[string]any{"provider": "fake", "name": "main", "apiKey": "valid-key"}), 409, protocol.ErrNameTaken)
		})
		t.Run("422 provider_failed", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"provider": "fake", "name": "a", "apiKey": "wrong-key"}), 422, protocol.ErrProviderFailed)
		})
		t.Run("503 unavailable", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"provider": "fake", "name": "a", "apiKey": "unavailable-key"}), 503, protocol.ErrUnavailable)
		})
		t.Run("Nothing is kept unless the provider takes the key", func(t *testing.T) {
			w := start(t)
			before := w.rt.FakeVerifyCalls()
			post(t, w, map[string]any{"provider": "fake", "name": "a", "apiKey": "wrong-key"})
			if w.rt.FakeVerifyCalls() != before+1 {
				t.Fatal("the key was not checked with the provider")
			}
			var list protocol.AccountListResponse
			w.call(t, http.MethodGet, "/v1/accounts", nil).into(t, &list)
			if len(list.Items) != 0 {
				t.Fatalf("an account was kept: %+v", list.Items)
			}
		})
		t.Run("A base URL is kept without a slash at its end", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", map[string]any{"baseUrl": "https://proxy.example.com/v1/"})
			if acc.BaseURL == nil || *acc.BaseURL != "https://proxy.example.com/v1" {
				t.Fatalf("got %v", acc.BaseURL)
			}
		})
		t.Run("An account made the default takes it from the one that was", func(t *testing.T) {
			w := start(t)
			first := w.account(t, "first", nil)
			second := w.account(t, "second", map[string]any{"default": true})
			if !second.Default || w.get(t, first.ID).Default {
				t.Fatal("the default did not move to the new account")
			}
		})
	})

	t.Run("GET /v1/accounts", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			accountsWhoMay(t, w, http.MethodGet, "/v1/accounts", nil)
		})
		t.Run("200 AccountListResponse", func(t *testing.T) {
			w := start(t)
			w.account(t, "a", nil)
			a := w.call(t, http.MethodGet, "/v1/accounts", nil)
			want(t, a, http.StatusOK)
			obj := a.object(t)
			wantFields(t, obj, "items", "nextCursor")
			items, _ := obj["items"].([]any)
			if len(items) != 1 {
				t.Fatalf("want 1 account, got %d", len(items))
			}
			wantFields(t, items[0].(map[string]any), accountFields...)
		})
		t.Run("400 invalid_request: limit is not a positive whole number", func(t *testing.T) {
			w := start(t)
			for _, l := range []string{"0", "-1", "two", "1.5"} {
				wantError(t, w.call(t, http.MethodGet, "/v1/accounts?limit="+l, nil), 400, protocol.ErrInvalidRequest)
			}
		})
		t.Run("400 invalid_request: cursor is not one this list gave", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/accounts?cursor=nonsense", nil), 400, protocol.ErrInvalidRequest)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, "", http.MethodGet, "/v1/accounts", nil), 401, protocol.ErrUnauthorized)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, w.other, http.MethodGet, "/v1/accounts", nil), 403, protocol.ErrForbidden)
		})
		t.Run("Accounts come newest first", func(t *testing.T) {
			w := start(t)
			a, b, c := w.account(t, "a", nil), w.account(t, "b", nil), w.account(t, "c", nil)
			var list protocol.AccountListResponse
			w.call(t, http.MethodGet, "/v1/accounts", nil).into(t, &list)
			if len(list.Items) != 3 || list.Items[0].ID != c.ID || list.Items[1].ID != b.ID || list.Items[2].ID != a.ID {
				t.Fatalf("not newest first: %+v", list.Items)
			}
		})
		t.Run("A provider's accounts are listed alone", func(t *testing.T) {
			w := start(t)
			w.account(t, "fake-1", nil)
			w.rt.Advance(time.Second)
			want(t, w.call(t, http.MethodPost, "/v1/accounts", map[string]any{"provider": "fake-alt", "name": "alt-1", "apiKey": "valid-key"}), http.StatusCreated)
			var list protocol.AccountListResponse
			w.call(t, http.MethodGet, "/v1/accounts?provider=fake-alt", nil).into(t, &list)
			if len(list.Items) != 1 || list.Items[0].Provider != "fake-alt" {
				t.Fatalf("got %+v", list.Items)
			}
		})
		t.Run("The list comes in pages", func(t *testing.T) {
			w := start(t)
			a, b, c := w.account(t, "a", nil), w.account(t, "b", nil), w.account(t, "c", nil)
			var seen []string
			path := "/v1/accounts?limit=2"
			for pages := 0; ; pages++ {
				if pages > 3 {
					t.Fatal("the pages do not end")
				}
				var list protocol.AccountListResponse
				w.call(t, http.MethodGet, path, nil).into(t, &list)
				if len(list.Items) > 2 {
					t.Fatalf("a page of %d, more than its limit", len(list.Items))
				}
				for _, it := range list.Items {
					seen = append(seen, it.ID)
				}
				if list.NextCursor == nil {
					break
				}
				path = "/v1/accounts?limit=2&cursor=" + *list.NextCursor
			}
			if strings.Join(seen, ",") != strings.Join([]string{c.ID, b.ID, a.ID}, ",") {
				t.Fatalf("pages gave %v", seen)
			}
		})
	})

	t.Run("GET /v1/accounts/{account}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			accountsWhoMay(t, w, http.MethodGet, "/v1/accounts/"+acc.ID, nil)
		})
		t.Run("200 Account", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			a := w.call(t, http.MethodGet, "/v1/accounts/"+acc.ID, nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), accountFields...)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, w.as(t, "", http.MethodGet, "/v1/accounts/"+acc.ID, nil), 401, protocol.ErrUnauthorized)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, w.as(t, w.other, http.MethodGet, "/v1/accounts/"+acc.ID, nil), 403, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/accounts/acc_nope", nil), 404, protocol.ErrNotFound)
		})
	})

	t.Run("PATCH /v1/accounts/{account}", func(t *testing.T) {
		patch := func(t *testing.T, w *world, id string, body map[string]any) answer {
			return w.call(t, http.MethodPatch, "/v1/accounts/"+id, body)
		}
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			accountsWhoMay(t, w, http.MethodPatch, "/v1/accounts/"+acc.ID, map[string]any{"name": "renamed"})
		})
		t.Run("200 Account", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			a := patch(t, w, acc.ID, map[string]any{"name": "renamed"})
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), accountFields...)
			if w.get(t, acc.ID).Name != "renamed" {
				t.Fatal("the name was not changed")
			}
		})
		t.Run("400 invalid_request: name is empty", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, patch(t, w, acc.ID, map[string]any{"name": ""}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: apiKey is empty", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, patch(t, w, acc.ID, map[string]any{"apiKey": " "}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: apiKey or baseUrl for an account signed in to a plan", func(t *testing.T) {
			w := start(t)
			acc := w.planAccount(t, "plan")
			wantError(t, patch(t, w, acc.ID, map[string]any{"apiKey": "valid-key"}), 400, protocol.ErrInvalidRequest)
			wantError(t, patch(t, w, acc.ID, map[string]any{"baseUrl": "https://proxy.example.com"}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: baseUrl for a provider that takes none", func(t *testing.T) {
			w := start(t)
			w.rt.Advance(time.Second)
			a := w.call(t, http.MethodPost, "/v1/accounts", map[string]any{"provider": "fake-strict", "name": "strict", "apiKey": "valid-key"})
			want(t, a, http.StatusCreated)
			var acc protocol.Account
			a.into(t, &acc)
			wantError(t, patch(t, w, acc.ID, map[string]any{"baseUrl": "https://proxy.example.com"}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: baseUrl is not an http or https URL with a host", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, patch(t, w, acc.ID, map[string]any{"baseUrl": "ftp://proxy.example.com"}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: default is false", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, patch(t, w, acc.ID, map[string]any{"default": false}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, w.as(t, "", http.MethodPatch, "/v1/accounts/"+acc.ID, map[string]any{"name": "b"}), 401, protocol.ErrUnauthorized)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, w.as(t, w.other, http.MethodPatch, "/v1/accounts/"+acc.ID, map[string]any{"name": "b"}), 403, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, patch(t, w, "acc_nope", map[string]any{"name": "b"}), 404, protocol.ErrNotFound)
		})
		t.Run("409 name_taken", func(t *testing.T) {
			w := start(t)
			w.account(t, "a", nil)
			b := w.account(t, "b", nil)
			wantError(t, patch(t, w, b.ID, map[string]any{"name": "a"}), 409, protocol.ErrNameTaken)
		})
		t.Run("422 provider_failed", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, patch(t, w, acc.ID, map[string]any{"apiKey": "wrong-key"}), 422, protocol.ErrProviderFailed)
		})
		t.Run("503 unavailable", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, patch(t, w, acc.ID, map[string]any{"apiKey": "unavailable-key"}), 503, protocol.ErrUnavailable)
		})
		t.Run("A new key or base URL is checked before anything changes", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			before := w.rt.FakeVerifyCalls()
			patch(t, w, acc.ID, map[string]any{"name": "renamed", "apiKey": "wrong-key"})
			if w.rt.FakeVerifyCalls() != before+1 {
				t.Fatal("the new key was not checked")
			}
			if got := w.get(t, acc.ID); got.Name != "a" {
				t.Fatalf("the name changed though the key was refused: %q", got.Name)
			}
			want(t, patch(t, w, acc.ID, map[string]any{"baseUrl": "https://proxy.example.com"}), http.StatusOK)
			if w.rt.FakeVerifyCalls() != before+2 {
				t.Fatal("the new base URL was not checked")
			}
		})
		t.Run("A null base URL goes back to the provider's own", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", map[string]any{"baseUrl": "https://proxy.example.com"})
			want(t, patch(t, w, acc.ID, map[string]any{"baseUrl": nil}), http.StatusOK)
			if got := w.get(t, acc.ID); got.BaseURL != nil {
				t.Fatalf("baseUrl is %q", *got.BaseURL)
			}
		})
		t.Run("A default is moved, never taken away", func(t *testing.T) {
			w := start(t)
			first := w.account(t, "first", nil)
			second := w.account(t, "second", nil)
			want(t, patch(t, w, second.ID, map[string]any{"default": true}), http.StatusOK)
			if !w.get(t, second.ID).Default || w.get(t, first.ID).Default {
				t.Fatal("the default did not move")
			}
			wantError(t, patch(t, w, second.ID, map[string]any{"default": false}), 400, protocol.ErrInvalidRequest)
			if !w.get(t, second.ID).Default {
				t.Fatal("the default was taken away")
			}
		})
	})

	t.Run("DELETE /v1/accounts/{account}", func(t *testing.T) {
		del := func(t *testing.T, w *world, id string) answer {
			return w.call(t, http.MethodDelete, "/v1/accounts/"+id, nil)
		}
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, w.as(t, w.other, http.MethodDelete, "/v1/accounts/"+acc.ID, nil), 403, protocol.ErrForbidden)
			wantError(t, w.as(t, w.agent, http.MethodDelete, "/v1/accounts/"+acc.ID, nil), 403, protocol.ErrForbidden)
			want(t, w.as(t, w.manage, http.MethodDelete, "/v1/accounts/"+acc.ID, nil), http.StatusNoContent)
		})
		t.Run("204", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			a := del(t, w, acc.ID)
			want(t, a, http.StatusNoContent)
			if len(a.body) != 0 {
				t.Fatalf("a body: %s", a.body)
			}
			wantError(t, w.call(t, http.MethodGet, "/v1/accounts/"+acc.ID, nil), 404, protocol.ErrNotFound)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, w.as(t, "", http.MethodDelete, "/v1/accounts/"+acc.ID, nil), 401, protocol.ErrUnauthorized)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			wantError(t, w.as(t, w.other, http.MethodDelete, "/v1/accounts/"+acc.ID, nil), 403, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, del(t, w, "acc_nope"), 404, protocol.ErrNotFound)
		})
		t.Run("409 conflict", func(t *testing.T) {
			w := start(t)
			acc := w.account(t, "a", nil)
			w.rt.SetAccountActors(acc.ID, 1)
			wantError(t, del(t, w, acc.ID), 409, protocol.ErrConflict)
		})
		t.Run("Deleting a plan's account signs it out", func(t *testing.T) {
			w := start(t)
			acc := w.planAccount(t, "plan")
			before := w.rt.FakePlanEnded()
			want(t, del(t, w, acc.ID), http.StatusNoContent)
			if w.rt.FakePlanEnded() != before+1 {
				t.Fatal("the plan was not told the account ends")
			}
		})
	})

	t.Run("POST /v1/sign-ins", func(t *testing.T) {
		post := func(t *testing.T, w *world, body map[string]any) answer {
			return w.call(t, http.MethodPost, "/v1/sign-ins", body)
		}
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			accountsWhoMay(t, w, http.MethodPost, "/v1/sign-ins", map[string]any{"provider": "fake-plan", "name": "by-key"})
		})
		t.Run("201 SignIn", func(t *testing.T) {
			w := start(t)
			a := post(t, w, map[string]any{"provider": "fake-plan", "name": "plan"})
			want(t, a, http.StatusCreated)
			wantFields(t, a.object(t), signInFields...)
			var si protocol.SignIn
			a.into(t, &si)
			if !strings.HasPrefix(si.ID, "sin_") || si.Provider != "fake-plan" || si.Flow != protocol.SignInFlowCode || si.URL == "" || si.ExpiresAt <= w.rt.Now().UnixMilli() {
				t.Fatalf("got %+v", si)
			}
		})
		t.Run("400 invalid_request: Neither provider and name, nor account", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{}), 400, protocol.ErrInvalidRequest)
			wantError(t, post(t, w, map[string]any{"provider": "fake-plan"}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: account with provider or name", func(t *testing.T) {
			w := start(t)
			acc := w.planAccount(t, "plan")
			wantError(t, post(t, w, map[string]any{"account": acc.ID, "name": "other"}), 400, protocol.ErrInvalidRequest)
			wantError(t, post(t, w, map[string]any{"account": acc.ID, "provider": "fake-plan"}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("400 invalid_request: The provider takes a key instead of signing in", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"provider": "fake", "name": "a"}), 400, protocol.ErrInvalidRequest)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, "", http.MethodPost, "/v1/sign-ins", map[string]any{"provider": "fake-plan", "name": "a"}), 401, protocol.ErrUnauthorized)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, w.other, http.MethodPost, "/v1/sign-ins", map[string]any{"provider": "fake-plan", "name": "a"}), 403, protocol.ErrForbidden)
		})
		t.Run("404 not_found: No provider has the ID", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"provider": "nope", "name": "a"}), 404, protocol.ErrNotFound)
		})
		t.Run("404 not_found: No account has the ID", func(t *testing.T) {
			w := start(t)
			wantError(t, post(t, w, map[string]any{"account": "acc_nope"}), 404, protocol.ErrNotFound)
		})
		t.Run("A sign-in for an account names it", func(t *testing.T) {
			w := start(t)
			acc := w.planAccount(t, "plan")
			again := w.signIn(t, map[string]any{"account": acc.ID})
			if again.Account == nil || *again.Account != acc.ID {
				t.Fatalf("got %v", again.Account)
			}
			if fresh := w.signIn(t, nil); fresh.Account != nil {
				t.Fatalf("a new account's sign-in names %q", *fresh.Account)
			}
		})
	})

	t.Run("GET /v1/sign-ins/{signIn}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			accountsWhoMay(t, w, http.MethodGet, "/v1/sign-ins/"+si.ID, nil)
		})
		t.Run("200 SignIn", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			a := w.call(t, http.MethodGet, "/v1/sign-ins/"+si.ID, nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), signInFields...)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			wantError(t, w.as(t, "", http.MethodGet, "/v1/sign-ins/"+si.ID, nil), 401, protocol.ErrUnauthorized)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			wantError(t, w.as(t, w.other, http.MethodGet, "/v1/sign-ins/"+si.ID, nil), 403, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/sign-ins/sin_nope", nil), 404, protocol.ErrNotFound)
		})
	})

	t.Run("POST /v1/sign-ins/{signIn}/complete", func(t *testing.T) {
		complete := func(t *testing.T, w *world, id string, body map[string]any) answer {
			return w.call(t, http.MethodPost, "/v1/sign-ins/"+id+"/complete", body)
		}
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			wantError(t, w.as(t, w.other, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", map[string]any{"code": goodCode}), 403, protocol.ErrForbidden)
			wantError(t, w.as(t, w.agent, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", map[string]any{"code": goodCode}), 403, protocol.ErrForbidden)
			want(t, w.as(t, w.manage, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", map[string]any{"code": goodCode}), http.StatusOK)
		})
		t.Run("200 Account", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			a := complete(t, w, si.ID, map[string]any{"code": goodCode})
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), accountFields...)
			var acc protocol.Account
			a.into(t, &acc)
			if acc.Credential != protocol.CredentialAccessToken || acc.SignIn == nil || acc.SignIn.Email == nil {
				t.Fatalf("got %+v", acc)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			wantError(t, w.as(t, "", http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", map[string]any{"code": goodCode}), 401, protocol.ErrUnauthorized)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			wantError(t, w.as(t, w.other, http.MethodPost, "/v1/sign-ins/"+si.ID+"/complete", map[string]any{"code": goodCode}), 403, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, complete(t, w, "sin_nope", map[string]any{"code": goodCode}), 404, protocol.ErrNotFound)
			si := w.signIn(t, nil)
			w.rt.Advance(11 * time.Minute)
			wantError(t, complete(t, w, si.ID, map[string]any{"code": goodCode}), 404, protocol.ErrNotFound)
		})
		t.Run("422 provider_failed", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			wantError(t, complete(t, w, si.ID, map[string]any{"code": "typo"}), 422, protocol.ErrProviderFailed)
		})
		t.Run("A new account has the sign-in's name and default", func(t *testing.T) {
			w := start(t)
			w.planAccount(t, "first")
			si := w.signIn(t, map[string]any{"provider": "fake-plan", "name": "second", "default": true})
			var acc protocol.Account
			a := complete(t, w, si.ID, map[string]any{"code": goodCode})
			want(t, a, http.StatusOK)
			a.into(t, &acc)
			if acc.Name != "second" || !acc.Default {
				t.Fatalf("got %+v", acc)
			}
		})
		t.Run("A completed sign-in ends", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			want(t, complete(t, w, si.ID, map[string]any{"code": goodCode}), http.StatusOK)
			wantError(t, w.call(t, http.MethodGet, "/v1/sign-ins/"+si.ID, nil), 404, protocol.ErrNotFound)
		})
	})

	t.Run("DELETE /v1/sign-ins/{signIn}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			wantError(t, w.as(t, w.other, http.MethodDelete, "/v1/sign-ins/"+si.ID, nil), 403, protocol.ErrForbidden)
			wantError(t, w.as(t, w.agent, http.MethodDelete, "/v1/sign-ins/"+si.ID, nil), 403, protocol.ErrForbidden)
			want(t, w.as(t, w.manage, http.MethodDelete, "/v1/sign-ins/"+si.ID, nil), http.StatusNoContent)
		})
		t.Run("204", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			a := w.call(t, http.MethodDelete, "/v1/sign-ins/"+si.ID, nil)
			want(t, a, http.StatusNoContent)
			wantError(t, w.call(t, http.MethodGet, "/v1/sign-ins/"+si.ID, nil), 404, protocol.ErrNotFound)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			wantError(t, w.as(t, "", http.MethodDelete, "/v1/sign-ins/"+si.ID, nil), 401, protocol.ErrUnauthorized)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			wantError(t, w.as(t, w.other, http.MethodDelete, "/v1/sign-ins/"+si.ID, nil), 403, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodDelete, "/v1/sign-ins/sin_nope", nil), 404, protocol.ErrNotFound)
		})
		t.Run("The plan is told a sign-in was given up", func(t *testing.T) {
			w := start(t)
			si := w.signIn(t, nil)
			before := w.rt.FakePlanAbandoned()
			want(t, w.call(t, http.MethodDelete, "/v1/sign-ins/"+si.ID, nil), http.StatusNoContent)
			if w.rt.FakePlanAbandoned() != before+1 {
				t.Fatal("the plan was not told")
			}
		})
	})
}
