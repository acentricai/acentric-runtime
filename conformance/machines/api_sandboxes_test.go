package machines_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestSandboxProvidersAPI(t *testing.T) {
	t.Run("GET /v1/sandbox-providers", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			whoMay(t, w, []string{w.manage, w.run, w.ops, w.other, w.agent}, http.MethodGet, "/v1/sandbox-providers", nil)
		})
		t.Run("200 SandboxProviderListResponse", func(t *testing.T) {
			w := start(t)
			a := w.call(t, http.MethodGet, "/v1/sandbox-providers", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), listFields...)
			var list struct {
				Items []map[string]any `json:"items"`
			}
			a.into(t, &list)
			ids := map[any]bool{}
			for _, p := range list.Items {
				ids[p["id"]] = true
				wantFields(t, p, providerFields...)
				for _, size := range p["sizes"].([]any) {
					wantFields(t, size.(map[string]any), sizeFields...)
				}
			}
			if !ids["boat"] || !ids["fake-cloud"] {
				t.Fatalf("the providers: %s", a.body)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/sandbox-providers", nil)
		})
	})

	t.Run("GET /v1/sandbox-providers/{provider}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			whoMay(t, w, []string{w.manage, w.run, w.ops, w.other, w.agent}, http.MethodGet, "/v1/sandbox-providers/boat", nil)
		})
		t.Run("200 SandboxProvider", func(t *testing.T) {
			w := start(t)
			a := w.call(t, http.MethodGet, "/v1/sandbox-providers/fake-cloud", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), providerFields...)
			var p protocol.SandboxProvider
			a.into(t, &p)
			if p.Idle != protocol.SandboxIdleEngine || p.DefaultSize != "small" || len(p.Sizes) != 2 {
				t.Fatalf("as its adapter describes it: %s", a.body)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/sandbox-providers/boat", nil)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/sandbox-providers/nowhere", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
	})
}

func TestSandboxAccountsAPI(t *testing.T) {
	body := func(name string) map[string]any {
		return map[string]any{"provider": "fake-cloud", "name": name, "apiKey": "sb-valid-key"}
	}
	t.Run("POST /v1/sandbox-accounts", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			othersRefused(t, w, []string{w.manage}, http.MethodPost, "/v1/sandbox-accounts", body("cloud"))
			want(t, w.as(t, w.manage, http.MethodPost, "/v1/sandbox-accounts", body("cloud")), http.StatusCreated)
		})
		t.Run("201 SandboxAccount", func(t *testing.T) {
			w := withSandboxes(t)
			a := w.call(t, http.MethodPost, "/v1/sandbox-accounts", body("cloud"))
			want(t, a, http.StatusCreated)
			obj := a.object(t)
			wantFields(t, obj, accountFields...)
			if obj["account"] != "org:acme-sandboxes" || !strings.HasPrefix(obj["id"].(string), "sba_") || obj["sandboxes"] != float64(0) {
				t.Fatalf("a new account: %s", a.body)
			}
			if bytes.Contains(a.body, []byte("sb-valid-key")) {
				t.Fatal("its key is shown")
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := withSandboxes(t)
			for _, b := range []map[string]any{
				{"provider": "fake-cloud", "apiKey": "sb-valid-key"},
				{"provider": "fake-cloud", "name": "cloud"},
			} {
				wantError(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts", b), http.StatusBadRequest, protocol.ErrInvalidRequest)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/sandbox-accounts", body("cloud"))
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, w.run, http.MethodPost, "/v1/sandbox-accounts", body("cloud")), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts", map[string]any{"provider": "nowhere", "name": "x", "apiKey": "k"}), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 name_taken", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts", body("cloud")), http.StatusConflict, protocol.ErrNameTaken)
		})
		t.Run("502 sandbox_provider_error", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts", map[string]any{"provider": "fake-cloud", "name": "cloud", "apiKey": "wrong"}), http.StatusBadGateway, protocol.ErrSandboxProviderError)
		})
		t.Run("Its base template is built after the call", func(t *testing.T) {
			w := withSandboxes(t)
			release := w.rt.HoldFakeSandbox(t, "build")
			want(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts", body("cloud")), http.StatusCreated)
			var base protocol.SandboxTemplate
			w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/templates/base", nil).into(t, &base)
			if base.Status != "building" || !base.Base || base.Script != "" {
				t.Fatalf("building after the call: %+v", base)
			}
			release()
			if base = w.rt.WaitSandboxTemplate(t, "cloud", "base"); base.Status != "ready" || base.ProviderTemplateID == nil {
				t.Fatalf("built: %+v", base)
			}
		})
	})

	t.Run("GET /v1/sandbox-accounts", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			whoMay(t, w, []string{w.manage}, http.MethodGet, "/v1/sandbox-accounts", nil)
		})
		t.Run("200 SandboxAccountListResponse", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			a := w.call(t, http.MethodGet, "/v1/sandbox-accounts", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), listFields...)
			var list protocol.SandboxAccountListResponse
			a.into(t, &list)
			if len(list.Items) != 1 || list.Items[0].Name != "cloud" {
				t.Fatalf("the accounts: %s", a.body)
			}
			w.call(t, http.MethodGet, "/v1/sandbox-accounts?provider=boat", nil).into(t, &list)
			if len(list.Items) != 0 {
				t.Fatalf("only boat's: %+v", list.Items)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/sandbox-accounts", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, w.run, http.MethodGet, "/v1/sandbox-accounts", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
	})

	t.Run("GET /v1/sandbox-accounts/{account}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			whoMay(t, w, []string{w.manage}, http.MethodGet, "/v1/sandbox-accounts/cloud", nil)
		})
		t.Run("200 SandboxAccount", func(t *testing.T) {
			w := withSandboxes(t)
			acc := w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			for _, ref := range []string{"cloud", acc.ID} {
				a := w.call(t, http.MethodGet, "/v1/sandbox-accounts/"+ref, nil)
				want(t, a, http.StatusOK)
				obj := a.object(t)
				wantFields(t, obj, accountFields...)
				if obj["sandboxes"] != float64(1) {
					t.Fatalf("its sandboxes: %s", a.body)
				}
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/sandbox-accounts/cloud", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.as(t, w.run, http.MethodGet, "/v1/sandbox-accounts/cloud", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/nowhere", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
	})

	t.Run("PATCH /v1/sandbox-accounts/{account}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			whoMay(t, w, []string{w.manage}, http.MethodPatch, "/v1/sandbox-accounts/cloud", map[string]any{"apiKey": "sb-valid-key"})
		})
		t.Run("200 SandboxAccount", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			a := w.call(t, http.MethodPatch, "/v1/sandbox-accounts/cloud", map[string]any{"name": "renamed", "apiKey": "sb-valid-key", "config": map[string]string{"region": "eu"}})
			want(t, a, http.StatusOK)
			obj := a.object(t)
			wantFields(t, obj, accountFields...)
			if obj["name"] != "renamed" || child(t, obj, "config")["region"] != "eu" {
				t.Fatalf("changed: %s", a.body)
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.call(t, http.MethodPatch, "/v1/sandbox-accounts/cloud", map[string]any{"name": ""}), http.StatusBadRequest, protocol.ErrInvalidRequest)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPatch, "/v1/sandbox-accounts/cloud", map[string]any{})
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.as(t, w.run, http.MethodPatch, "/v1/sandbox-accounts/cloud", map[string]any{"name": "x"}), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodPatch, "/v1/sandbox-accounts/nowhere", map[string]any{"name": "x"}), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 name_taken", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.account(t, "other")
			wantError(t, w.call(t, http.MethodPatch, "/v1/sandbox-accounts/cloud", map[string]any{"name": "other"}), http.StatusConflict, protocol.ErrNameTaken)
		})
		t.Run("502 sandbox_provider_error", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.call(t, http.MethodPatch, "/v1/sandbox-accounts/cloud", map[string]any{"name": "renamed", "apiKey": "wrong"}), http.StatusBadGateway, protocol.ErrSandboxProviderError)
			// Nothing is changed.
			want(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud", nil), http.StatusOK)
		})
	})

	t.Run("DELETE /v1/sandbox-accounts/{account}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			othersRefused(t, w, []string{w.manage}, http.MethodDelete, "/v1/sandbox-accounts/cloud", nil)
			want(t, w.as(t, w.manage, http.MethodDelete, "/v1/sandbox-accounts/cloud", nil), http.StatusNoContent)
		})
		t.Run("204", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			want(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud", nil), http.StatusNoContent)
			wantError(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodDelete, "/v1/sandbox-accounts/cloud", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.as(t, w.run, http.MethodDelete, "/v1/sandbox-accounts/cloud", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/nowhere", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 conflict", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			wantError(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud", nil), http.StatusConflict, protocol.ErrConflict)
			want(t, w.call(t, http.MethodDelete, "/v1/machines/sb", nil), http.StatusNoContent)
			w.template(t, "cloud", "dev")
			wantError(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud", nil), http.StatusConflict, protocol.ErrConflict)
		})
		t.Run("502 sandbox_provider_error", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.rt.FailFakeSandbox("deleteTemplate", true)
			wantError(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud", nil), http.StatusBadGateway, protocol.ErrSandboxProviderError)
			want(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/templates/base", nil), http.StatusOK)
			w.rt.FailFakeSandbox("deleteTemplate", false)
			want(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud", nil), http.StatusNoContent)
		})
		t.Run("A build under way is stopped first", func(t *testing.T) {
			w := withSandboxes(t)
			w.rt.HoldFakeSandbox(t, "build")
			want(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts", body("cloud")), http.StatusCreated)
			want(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud", nil), http.StatusNoContent)
			wantError(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
	})

	t.Run("GET /v1/sandbox-accounts/{account}/sandboxes", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			whoMay(t, w, []string{w.manage}, http.MethodGet, "/v1/sandbox-accounts/cloud/sandboxes", nil)
		})
		t.Run("200 MachineListResponse", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			w.machine(t, "box")
			a := w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/sandboxes", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), listFields...)
			var list struct {
				Items []map[string]any `json:"items"`
			}
			a.into(t, &list)
			if len(list.Items) != 1 || list.Items[0]["name"] != "sb" {
				t.Fatalf("only its sandboxes: %s", a.body)
			}
			wantFields(t, list.Items[0], machineFields...)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/sandbox-accounts/cloud/sandboxes", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.as(t, w.run, http.MethodGet, "/v1/sandbox-accounts/cloud/sandboxes", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/nowhere/sandboxes", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("Each state is the provider's now", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			running := w.sandbox(t, "cloud", "running")
			lost := w.sandbox(t, "cloud", "lost")
			want(t, w.call(t, http.MethodPost, "/v1/machines/lost/stop", nil), http.StatusOK)
			w.rt.LoseFakeSandbox(lost.ID)
			release := w.rt.HoldFakeSandbox(t, "create")
			go w.call(t, http.MethodPost, "/v1/sandboxes", map[string]any{"account": "cloud", "name": "making", "wait": 0})
			waitFor(t, "the sandbox being made to be listed", func() bool {
				return w.call(t, http.MethodGet, "/v1/machines/making", nil).status == http.StatusOK
			})
			states := func() map[string]protocol.SandboxState {
				var list protocol.MachineListResponse
				w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/sandboxes", nil).into(t, &list)
				out := map[string]protocol.SandboxState{}
				for _, m := range list.Items {
					out[m.Name] = m.Sandbox.State
				}
				return out
			}
			got := states()
			if got["running"] != protocol.SandboxRunning || got["lost"] != protocol.SandboxGone || got["making"] != protocol.SandboxStarting {
				t.Fatalf("each as its provider has it: %v", got)
			}
			w.rt.FailFakeSandboxLists(true)
			for name, state := range states() {
				if state != protocol.SandboxUnknown {
					t.Errorf("%s is %s while its provider cannot be asked", name, state)
				}
			}
			w.rt.FailFakeSandboxLists(false)
			release()
			_ = running
		})
	})
}

func TestTemplatesAPI(t *testing.T) {
	tpl := map[string]any{"name": "dev", "script": "echo setup"}
	t.Run("POST /v1/sandbox-accounts/{account}/templates", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			othersRefused(t, w, []string{w.manage}, http.MethodPost, "/v1/sandbox-accounts/cloud/templates", tpl)
			want(t, w.as(t, w.manage, http.MethodPost, "/v1/sandbox-accounts/cloud/templates", tpl), http.StatusAccepted)
		})
		t.Run("202 SandboxTemplate", func(t *testing.T) {
			w := withSandboxes(t)
			acc := w.account(t, "cloud")
			w.rt.HoldFakeSandbox(t, "build")
			a := w.call(t, http.MethodPost, "/v1/sandbox-accounts/cloud/templates", tpl)
			want(t, a, http.StatusAccepted)
			obj := a.object(t)
			wantFields(t, obj, templateFields...)
			if obj["status"] != "building" || obj["base"] != false || obj["script"] != "echo setup" || obj["account"] != acc.ID || obj["providerTemplateId"] != nil || !strings.HasPrefix(obj["id"].(string), "tpl_") {
				t.Fatalf("answered as it begins to build: %s", a.body)
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			for _, b := range []map[string]any{{"script": "echo"}, {"name": "dev"}} {
				wantError(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts/cloud/templates", b), http.StatusBadRequest, protocol.ErrInvalidRequest)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/sandbox-accounts/cloud/templates", tpl)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.as(t, w.run, http.MethodPost, "/v1/sandbox-accounts/cloud/templates", tpl), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := withSandboxes(t)
			wantError(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts/nowhere/templates", tpl), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 name_taken", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			wantError(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts/cloud/templates", tpl), http.StatusConflict, protocol.ErrNameTaken)
		})
		t.Run("503 unavailable", func(t *testing.T) {
			w := start(t)
			want(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts", map[string]any{"provider": "fake-cloud", "name": "cloud", "apiKey": "sb-valid-key"}), http.StatusCreated)
			wantError(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts/cloud/templates", tpl), http.StatusServiceUnavailable, protocol.ErrUnavailable)
		})
	})

	t.Run("GET /v1/sandbox-accounts/{account}/templates", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			whoMay(t, w, []string{w.manage}, http.MethodGet, "/v1/sandbox-accounts/cloud/templates", nil)
		})
		t.Run("200 SandboxTemplateListResponse", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			a := w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/templates", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), listFields...)
			var list struct {
				Items []map[string]any `json:"items"`
			}
			a.into(t, &list)
			bases := 0
			for _, item := range list.Items {
				wantFields(t, item, templateFields...)
				if item["base"] == true {
					bases++
				}
			}
			if len(list.Items) != 2 || bases != 1 {
				t.Fatalf("its base among them: %s", a.body)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/sandbox-accounts/cloud/templates", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.as(t, w.run, http.MethodGet, "/v1/sandbox-accounts/cloud/templates", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/nowhere/templates", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
	})

	t.Run("GET /v1/sandbox-accounts/{account}/templates/{template}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			whoMay(t, w, []string{w.manage}, http.MethodGet, "/v1/sandbox-accounts/cloud/templates/base", nil)
		})
		t.Run("200 SandboxTemplate", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			made := w.template(t, "cloud", "dev")
			for _, ref := range []string{"dev", made.ID} {
				a := w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/templates/"+ref, nil)
				want(t, a, http.StatusOK)
				obj := a.object(t)
				wantFields(t, obj, templateFields...)
				if obj["status"] != "ready" || obj["output"] == "" || obj["finishedAt"] == nil || obj["providerTemplateId"] == nil {
					t.Fatalf("a built template, with what its build wrote: %s", a.body)
				}
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/sandbox-accounts/cloud/templates/base", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.as(t, w.run, http.MethodGet, "/v1/sandbox-accounts/cloud/templates/base", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/nowhere/templates/base", nil), http.StatusNotFound, protocol.ErrNotFound)
			wantError(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/templates/nothing", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
	})

	t.Run("DELETE /v1/sandbox-accounts/{account}/templates/{template}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			othersRefused(t, w, []string{w.manage}, http.MethodDelete, "/v1/sandbox-accounts/cloud/templates/dev", nil)
			want(t, w.as(t, w.manage, http.MethodDelete, "/v1/sandbox-accounts/cloud/templates/dev", nil), http.StatusNoContent)
		})
		t.Run("204", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			want(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud/templates/dev", nil), http.StatusNoContent)
			wantError(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/templates/dev", nil), http.StatusNotFound, protocol.ErrNotFound)
			// One deleted while it builds.
			w.rt.HoldFakeSandbox(t, "build")
			want(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts/cloud/templates", tpl), http.StatusAccepted)
			want(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud/templates/dev", nil), http.StatusNoContent)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodDelete, "/v1/sandbox-accounts/cloud/templates/dev", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			wantError(t, w.as(t, w.run, http.MethodDelete, "/v1/sandbox-accounts/cloud/templates/dev", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/nowhere/templates/dev", nil), http.StatusNotFound, protocol.ErrNotFound)
			wantError(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud/templates/dev", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("502 sandbox_provider_error", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			w.rt.FailFakeSandbox("deleteTemplate", true)
			wantError(t, w.call(t, http.MethodDelete, "/v1/sandbox-accounts/cloud/templates/dev", nil), http.StatusBadGateway, protocol.ErrSandboxProviderError)
			want(t, w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/templates/dev", nil), http.StatusOK)
		})
	})

	t.Run("POST /v1/sandbox-accounts/{account}/templates/{template}/rebuild", func(t *testing.T) {
		const path = "/v1/sandbox-accounts/cloud/templates/dev/rebuild"
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			othersRefused(t, w, []string{w.manage, w.ops}, http.MethodPost, path, nil)
			for _, k := range []string{w.manage, w.ops} {
				want(t, w.as(t, k, http.MethodPost, path, nil), http.StatusAccepted)
				w.rt.WaitSandboxTemplate(t, "cloud", "dev")
			}
		})
		t.Run("202 SandboxTemplate", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			w.rt.HoldFakeSandbox(t, "build")
			a := w.call(t, http.MethodPost, path, nil)
			want(t, a, http.StatusAccepted)
			obj := a.object(t)
			wantFields(t, obj, templateFields...)
			if obj["status"] != "building" {
				t.Fatalf("answered as it begins to build: %s", a.body)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, path, nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			wantError(t, w.as(t, w.run, http.MethodPost, path, nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts/nowhere/templates/dev/rebuild", nil), http.StatusNotFound, protocol.ErrNotFound)
			wantError(t, w.call(t, http.MethodPost, path, nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 conflict", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			w.rt.HoldFakeSandbox(t, "build")
			want(t, w.call(t, http.MethodPost, path, nil), http.StatusAccepted)
			wantError(t, w.call(t, http.MethodPost, path, nil), http.StatusConflict, protocol.ErrConflict)
		})
		t.Run("503 unavailable", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.template(t, "cloud", "dev")
			w.rt.StopHandingOutLinuxProgram()
			wantError(t, w.call(t, http.MethodPost, path, nil), http.StatusServiceUnavailable, protocol.ErrUnavailable)
		})
		t.Run("A rebuild keeps the template's disk until the new one is saved", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			before := w.template(t, "cloud", "dev")
			release := w.rt.HoldFakeSandbox(t, "build")
			var during protocol.SandboxTemplate
			a := w.call(t, http.MethodPost, path, nil)
			a.into(t, &during)
			if during.ProviderTemplateID == nil || *during.ProviderTemplateID != *before.ProviderTemplateID {
				t.Fatalf("the disk it had meanwhile: before %+v, during %+v", before, during)
			}
			// Sandboxes are made from the one it had meanwhile.
			a = w.call(t, http.MethodPost, "/v1/sandboxes", map[string]any{"account": "cloud", "name": "sb", "template": "dev", "wait": 10})
			want(t, a, http.StatusCreated)
			release()
			after := w.rt.WaitSandboxTemplate(t, "cloud", "dev")
			if after.Status != "ready" || after.ProviderTemplateID == nil || *after.ProviderTemplateID == *before.ProviderTemplateID {
				t.Fatalf("the new one replaces it once saved: %+v", after)
			}
			// A rebuild that fails leaves it ready, with its error.
			w.rt.FailFakeSandbox("build", true)
			want(t, w.call(t, http.MethodPost, path, nil), http.StatusAccepted)
			failed := w.rt.WaitSandboxTemplate(t, "cloud", "dev")
			if failed.Status != "ready" || failed.Error == nil || *failed.ProviderTemplateID != *after.ProviderTemplateID {
				t.Fatalf("a failed rebuild: %+v", failed)
			}
		})
	})
}

func TestSandboxesAPI(t *testing.T) {
	sb := func(extra map[string]any) map[string]any {
		b := map[string]any{"account": "cloud", "name": "sb", "wait": 10}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	t.Run("POST /v1/sandboxes", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			othersRefused(t, w, []string{w.manage}, http.MethodPost, "/v1/sandboxes", sb(nil))
			want(t, w.as(t, w.manage, http.MethodPost, "/v1/sandboxes", sb(nil)), http.StatusCreated)
		})
		t.Run("201 Machine", func(t *testing.T) {
			w := withSandboxes(t)
			acc := w.account(t, "cloud")
			a := w.call(t, http.MethodPost, "/v1/sandboxes", map[string]any{"account": "cloud", "wait": 10})
			want(t, a, http.StatusCreated)
			obj := a.object(t)
			wantFields(t, obj, machineFields...)
			details := child(t, obj, "sandbox")
			wantFields(t, details, detailFields...)
			var base protocol.SandboxTemplate
			w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud/templates/base", nil).into(t, &base)
			if obj["kind"] != "sandbox" || obj["online"] != true || !strings.HasPrefix(obj["name"].(string), "sandbox-") ||
				details["account"] != acc.ID || details["provider"] != "fake-cloud" || details["size"] != "small" ||
				details["idleTimeoutSeconds"] != float64(3600) || details["template"] != base.ID || details["state"] != "running" {
				t.Fatalf("a sandbox made with what it is not told: %s", a.body)
			}
			if len(obj["agents"].([]any)) != 0 {
				t.Fatalf("for no agents: %v", obj["agents"])
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			for _, extra := range []map[string]any{
				{"name": "Not A Name"},
				{"agents": []string{"nobody"}},
				{"idleTimeoutSeconds": 59},
				{"idleTimeoutSeconds": 2_592_001},
				{"wait": 121},
				{"wait": -1},
			} {
				wantError(t, w.call(t, http.MethodPost, "/v1/sandboxes", sb(extra)), http.StatusBadRequest, protocol.ErrInvalidRequest)
			}
			a := w.call(t, http.MethodPost, "/v1/sandboxes", sb(map[string]any{"size": "huge"}))
			wantError(t, a, http.StatusBadRequest, protocol.ErrInvalidRequest)
			if !strings.Contains(a.message(), "small") || !strings.Contains(a.message(), "large") {
				t.Fatalf("it names its provider's sizes: %s", a.message())
			}
			if starts, _, _ := w.rt.FakeSandboxStats(); starts != 0 {
				t.Fatal("the provider was called")
			}
			var list protocol.MachineListResponse
			w.call(t, http.MethodGet, "/v1/machines", nil).into(t, &list)
			if len(list.Items) != 0 {
				t.Fatalf("refused before the provider is called: %+v", list.Items)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/sandboxes", sb(nil))
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.as(t, w.run, http.MethodPost, "/v1/sandboxes", sb(nil)), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			wantError(t, w.call(t, http.MethodPost, "/v1/sandboxes", map[string]any{"account": "nowhere"}), http.StatusNotFound, protocol.ErrNotFound)
			wantError(t, w.call(t, http.MethodPost, "/v1/sandboxes", sb(map[string]any{"template": "nothing"})), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 name_taken", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.machine(t, "sb")
			wantError(t, w.call(t, http.MethodPost, "/v1/sandboxes", sb(nil)), http.StatusConflict, protocol.ErrNameTaken)
		})
		t.Run("409 conflict", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			release := w.rt.HoldFakeSandbox(t, "build")
			want(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts/cloud/templates", map[string]any{"name": "dev", "script": "echo"}), http.StatusAccepted)
			wantError(t, w.call(t, http.MethodPost, "/v1/sandboxes", sb(map[string]any{"template": "dev"})), http.StatusConflict, protocol.ErrConflict)
			// One that failed to build.
			w.rt.FailFakeSandbox("build", true)
			release()
			if got := w.rt.WaitSandboxTemplate(t, "cloud", "dev"); got.Status != "failed" {
				t.Fatalf("failed: %+v", got)
			}
			wantError(t, w.call(t, http.MethodPost, "/v1/sandboxes", sb(map[string]any{"template": "dev"})), http.StatusConflict, protocol.ErrConflict)
		})
		t.Run("502 sandbox_provider_error", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.rt.FailFakeSandbox("create", true)
			wantError(t, w.call(t, http.MethodPost, "/v1/sandboxes", sb(nil)), http.StatusBadGateway, protocol.ErrSandboxProviderError)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/sb", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("503 unavailable", func(t *testing.T) {
			w := start(t)
			want(t, w.call(t, http.MethodPost, "/v1/sandbox-accounts", map[string]any{"provider": "fake-cloud", "name": "cloud", "apiKey": "sb-valid-key"}), http.StatusCreated)
			// No base, and no Linux machine program to build one with.
			wantError(t, w.call(t, http.MethodPost, "/v1/sandboxes", sb(nil)), http.StatusServiceUnavailable, protocol.ErrUnavailable)
		})
		t.Run("Its machine program is given the server's address", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			// It connects to the server it was told of, enrolled with the token it was given.
			if m := w.sandbox(t, "cloud", "sb"); !m.Enrolled || !m.Online {
				t.Fatalf("enrolled and connected: %+v", m)
			}
		})
		t.Run("It is answered when its wait runs out", func(t *testing.T) {
			w := start(t)
			w.rt.HandOutLinuxProgram()
			w.account(t, "cloud")
			began := time.Now()
			a := w.call(t, http.MethodPost, "/v1/sandboxes", sb(map[string]any{"wait": 1}))
			want(t, a, http.StatusCreated)
			var m protocol.Machine
			a.into(t, &m)
			if m.Online || time.Since(began) > 10*time.Second {
				t.Fatalf("answered, not yet online: %s", a.body)
			}
		})
		t.Run("A sandbox removed while it was being made is deleted at the provider once its create is answered", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			release := w.rt.HoldFakeSandbox(t, "create")
			done := make(chan answer, 1)
			go func() { done <- w.call(t, http.MethodPost, "/v1/sandboxes", sb(map[string]any{"wait": 0})) }()
			waitFor(t, "the sandbox to be listed", func() bool {
				return w.call(t, http.MethodGet, "/v1/machines/sb", nil).status == http.StatusOK
			})
			want(t, w.call(t, http.MethodDelete, "/v1/machines/sb", nil), http.StatusNoContent)
			_, _, before := w.rt.FakeSandboxStats()
			release()
			wantError(t, <-done, http.StatusNotFound, protocol.ErrNotFound)
			waitFor(t, "it to be deleted at the provider", func() bool {
				_, _, after := w.rt.FakeSandboxStats()
				return after > before
			})
		})
	})

	t.Run("POST /v1/machines/{machine}/start", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			want(t, w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusOK)
			othersRefused(t, w, []string{w.manage}, http.MethodPost, "/v1/machines/sb/start", nil)
			want(t, w.as(t, w.manage, http.MethodPost, "/v1/machines/sb/start", nil), http.StatusOK)
		})
		t.Run("200 Machine", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			want(t, w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusOK)
			a := w.call(t, http.MethodPost, "/v1/machines/sb/start", nil)
			want(t, a, http.StatusOK)
			obj := a.object(t)
			wantFields(t, obj, machineFields...)
			if obj["online"] != true || child(t, obj, "sandbox")["state"] != "running" {
				t.Fatalf("up: %s", a.body)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/machines/sb/start", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.as(t, w.run, http.MethodPost, "/v1/machines/box/start", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/nobox/start", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 conflict", func(t *testing.T) {
			w := withSandboxes(t)
			w.machine(t, "box")
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/box/start", nil), http.StatusConflict, protocol.ErrConflict)
			w.account(t, "cloud")
			w.rt.HoldFakeSandbox(t, "create")
			go w.call(t, http.MethodPost, "/v1/sandboxes", sb(map[string]any{"wait": 0}))
			waitFor(t, "the sandbox to be listed", func() bool {
				return w.call(t, http.MethodGet, "/v1/machines/sb", nil).status == http.StatusOK
			})
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/sb/start", nil), http.StatusConflict, protocol.ErrConflict)
		})
		t.Run("409 machine_offline", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			m := w.sandbox(t, "cloud", "sb")
			want(t, w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusOK)
			w.rt.LoseFakeSandbox(m.ID)
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/sb/start", nil), http.StatusConflict, protocol.ErrMachineOffline)
		})
	})

	t.Run("POST /v1/machines/{machine}/stop", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			othersRefused(t, w, []string{w.manage}, http.MethodPost, "/v1/machines/sb/stop", nil)
			want(t, w.as(t, w.manage, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusOK)
		})
		t.Run("200 Machine", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			a := w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil)
			want(t, a, http.StatusOK)
			obj := a.object(t)
			wantFields(t, obj, machineFields...)
			if obj["online"] != false || child(t, obj, "sandbox")["state"] != "stopped" {
				t.Fatalf("asleep: %s", a.body)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/machines/sb/stop", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.as(t, w.run, http.MethodPost, "/v1/machines/box/stop", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/nobox/stop", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 conflict", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/box/stop", nil), http.StatusConflict, protocol.ErrConflict)
		})
		t.Run("502 sandbox_provider_error", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			w.rt.FailFakeSandbox("stop", true)
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusBadGateway, protocol.ErrSandboxProviderError)
		})
	})
}

func TestUpgradesAPI(t *testing.T) {
	// outdated adds a machine whose program is of an older version, and hands out the server's
	// program for its system.
	outdated := func(t *testing.T, w *world, name string) {
		t.Helper()
		m := w.machine(t, name)
		w.rt.StartOutdatedLoopbackDaemon(t, m.Machine.ID, m.Token, "0.0.1-old")
	}
	handOut := func(w *world) string {
		goos, goarch := harness.HostPlatform()
		return w.rt.BundleMachineBinary(goos, goarch, []byte("#!/bin/sh\necho upgraded\n"))
	}
	t.Run("POST /v1/machines/{machine}/upgrade", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			handOut(w)
			outdated(t, w, "box")
			othersRefused(t, w, []string{w.manage, w.ops}, http.MethodPost, "/v1/machines/box/upgrade", nil)
			for _, k := range []string{w.manage, w.ops} {
				want(t, w.as(t, k, http.MethodPost, "/v1/machines/box/upgrade", nil), http.StatusOK)
			}
		})
		t.Run("200 MachineUpdate", func(t *testing.T) {
			w := start(t)
			handOut(w)
			outdated(t, w, "box")
			if m := w.get(t, "box"); m.Current == nil || *m.Current {
				t.Fatalf("not current before: %+v", m)
			}
			a := w.call(t, http.MethodPost, "/v1/machines/box/upgrade", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), upgradeFields...)
			var upd protocol.MachineUpdate
			a.into(t, &upd)
			if upd.Status != "upgraded" || upd.FromVersion != "0.0.1-old" || upd.ToVersion != protocol.Version || upd.Name != "box" {
				t.Fatalf("upgraded: %s", a.body)
			}
			if m := w.get(t, "box"); m.Current == nil || !*m.Current {
				t.Fatalf("current after: %+v", m)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/machines/box/upgrade", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.as(t, w.run, http.MethodPost, "/v1/machines/box/upgrade", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/nobox/upgrade", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 machine_offline", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/box/upgrade", nil), http.StatusConflict, protocol.ErrMachineOffline)
		})
		t.Run("A machine at the server's version is `current`, and nothing is sent", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			var upd protocol.MachineUpdate
			w.call(t, http.MethodPost, "/v1/machines/box/upgrade", nil).into(t, &upd)
			if upd.Status != "current" {
				t.Fatalf("current: %+v", upd)
			}
		})
		t.Run("One whose system the server hands out no program for has `failed`, with why", func(t *testing.T) {
			w := start(t)
			outdated(t, w, "box")
			var upd protocol.MachineUpdate
			w.call(t, http.MethodPost, "/v1/machines/box/upgrade", nil).into(t, &upd)
			if upd.Status != "failed" || upd.Error == nil || *upd.Error == "" {
				t.Fatalf("failed, with why: %+v", upd)
			}
		})
	})

	t.Run("POST /v1/machines/upgrade", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			whoMay(t, w, []string{w.manage, w.ops}, http.MethodPost, "/v1/machines/upgrade", nil)
		})
		t.Run("200 BulkMachineUpgradeResponse", func(t *testing.T) {
			w := start(t)
			handOut(w)
			outdated(t, w, "old-1")
			outdated(t, w, "old-2")
			w.online(t, "fresh")
			w.machine(t, "offline")
			a := w.call(t, http.MethodPost, "/v1/machines/upgrade", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), listFields...)
			var res struct {
				Items []map[string]any `json:"items"`
			}
			a.into(t, &res)
			names := map[any]bool{}
			for _, item := range res.Items {
				wantFields(t, item, upgradeFields...)
				names[item["name"]] = item["status"] == "upgraded"
			}
			if len(res.Items) != 2 || !names["old-1"] || !names["old-2"] {
				t.Fatalf("every online machine not at the server's version: %s", a.body)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/machines/upgrade", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, w.run, http.MethodPost, "/v1/machines/upgrade", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
	})

	download := func(t *testing.T, w *world, path string) (*http.Response, []byte) {
		t.Helper()
		return w.rt.GetRaw(t, w.rt.NewClient(t), path, "")
	}
	t.Run("GET /downloads/machine/{os}/{arch}/acentric-machine", func(t *testing.T) {
		goos, goarch := harness.HostPlatform()
		path := "/downloads/machine/" + goos + "/" + goarch + "/acentric-machine"
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			handOut(w)
			if resp, _ := download(t, w, path); resp.StatusCode != http.StatusOK {
				t.Fatalf("with no session or key: %d", resp.StatusCode)
			}
		})
		t.Run("200", func(t *testing.T) {
			w := start(t)
			sha := handOut(w)
			resp, body := download(t, w, path)
			if resp.StatusCode != http.StatusOK || string(body) != "#!/bin/sh\necho upgraded\n" || resp.Header.Get("X-Content-SHA256") != sha {
				t.Fatalf("the program: %d sha=%q", resp.StatusCode, resp.Header.Get("X-Content-SHA256"))
			}
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			if resp, _ := download(t, w, "/downloads/machine/plan9/mips/acentric-machine"); resp.StatusCode != http.StatusNotFound {
				t.Fatalf("got %d", resp.StatusCode)
			}
		})
	})

	t.Run("GET /downloads/machine/{os}/{arch}/acentric-machine.sha256", func(t *testing.T) {
		goos, goarch := harness.HostPlatform()
		path := "/downloads/machine/" + goos + "/" + goarch + "/acentric-machine.sha256"
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			handOut(w)
			if resp, _ := download(t, w, path); resp.StatusCode != http.StatusOK {
				t.Fatalf("with no session or key: %d", resp.StatusCode)
			}
		})
		t.Run("200", func(t *testing.T) {
			w := start(t)
			sha := handOut(w)
			if resp, body := download(t, w, path); resp.StatusCode != http.StatusOK || strings.TrimSpace(strings.Fields(string(body))[0]) != sha {
				t.Fatalf("its SHA-256: %d %q", resp.StatusCode, body)
			}
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			if resp, _ := download(t, w, "/downloads/machine/plan9/mips/acentric-machine.sha256"); resp.StatusCode != http.StatusNotFound {
				t.Fatalf("got %d", resp.StatusCode)
			}
		})
	})

	t.Run("GET /install.sh", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			if resp, _ := download(t, w, "/install.sh"); resp.StatusCode != http.StatusOK {
				t.Fatalf("with no session or key: %d", resp.StatusCode)
			}
		})
		t.Run("200", func(t *testing.T) {
			w := start(t)
			resp, body := download(t, w, "/install.sh")
			if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), "#!/bin/sh") || !strings.Contains(string(body), w.rt.BaseURL) {
				t.Fatalf("a script with the server's address: %d %.200s", resp.StatusCode, body)
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := start(t)
			req, _ := http.NewRequest(http.MethodGet, w.rt.BaseURL+"/install.sh", nil)
			req.Host = "example.com';$(id)"
			resp, err := w.rt.NewClient(t).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("got %d", resp.StatusCode)
			}
		})
	})
}
