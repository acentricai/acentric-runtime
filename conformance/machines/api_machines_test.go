package machines_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestMachinesAPI(t *testing.T) {
	t.Run("POST /v1/machines", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			whoMay(t, w, []string{w.manage}, http.MethodPost, "/v1/machines", map[string]any{"name": "box"})
		})
		t.Run("201 MachineTokenResponse", func(t *testing.T) {
			w := start(t)
			a := w.call(t, http.MethodPost, "/v1/machines", map[string]any{"name": "box", "agents": "*"})
			want(t, a, http.StatusCreated)
			obj := a.object(t)
			wantFields(t, obj, tokenFields...)
			m := child(t, obj, "machine")
			wantFields(t, m, machineFields...)
			if m["kind"] != "connected" || m["enrolled"] != false || m["online"] != false || m["sandbox"] != nil || m["agents"] != "*" {
				t.Fatalf("a new connected machine: %v", m)
			}
			if !strings.HasPrefix(m["id"].(string), "mch_") {
				t.Fatalf("its ID: %v", m["id"])
			}
			var res protocol.MachineTokenResponse
			a.into(t, &res)
			if res.Token == "" || res.ExpiresAt != w.rt.Now().UnixMilli()+30*60*1000 {
				t.Fatalf("its token is for 30 minutes: %+v", res)
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := start(t)
			for _, body := range []map[string]any{
				{"name": "Not A Name"},
				{"name": "mch_lookslikeanid"},
				{"name": "-dash"},
				{"name": strings.Repeat("a", 64)},
				{"name": "box", "agents": []string{"nobody"}},
			} {
				wantError(t, w.call(t, http.MethodPost, "/v1/machines", body), http.StatusBadRequest, protocol.ErrInvalidRequest)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/machines", map[string]any{"name": "box"})
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, w.run, http.MethodPost, "/v1/machines", map[string]any{"name": "box"}), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("409 name_taken", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.call(t, http.MethodPost, "/v1/machines", map[string]any{"name": "box"}), http.StatusConflict, protocol.ErrNameTaken)
		})
	})

	t.Run("GET /v1/machines", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			whoMay(t, w, []string{w.manage, w.run}, http.MethodGet, "/v1/machines", nil)
		})
		t.Run("200 MachineListResponse", func(t *testing.T) {
			w := withSandboxes(t)
			w.machine(t, "box")
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			a := w.call(t, http.MethodGet, "/v1/machines", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), listFields...)
			var list struct {
				Items []map[string]any `json:"items"`
			}
			a.into(t, &list)
			if len(list.Items) != 2 {
				t.Fatalf("both kinds are listed: %s", a.body)
			}
			for _, m := range list.Items {
				wantFields(t, m, machineFields...)
				if m["kind"] == "sandbox" {
					wantFields(t, child(t, m, "sandbox"), detailFields...)
				}
			}
			names := func(query string) []string {
				var l protocol.MachineListResponse
				w.call(t, http.MethodGet, "/v1/machines?"+query, nil).into(t, &l)
				var out []string
				for _, m := range l.Items {
					out = append(out, m.Name)
				}
				return out
			}
			acc := w.call(t, http.MethodGet, "/v1/sandbox-accounts/cloud", nil).object(t)["id"].(string)
			for query, wantNames := range map[string][]string{
				"name=box":             {"box"},
				"kind=connected":       {"box"},
				"kind=sandbox":         {"sb"},
				"account=" + acc:       {"sb"},
				"name=sb&kind=sandbox": {"sb"},
			} {
				if got := names(query); !slices.Equal(got, wantNames) {
					t.Errorf("%s: %v", query, got)
				}
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := start(t)
			many := strings.TrimSuffix(strings.Repeat("a,", 101), ",")
			wantError(t, w.call(t, http.MethodGet, "/v1/machines?agent="+many, nil), http.StatusBadRequest, protocol.ErrInvalidRequest)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines?actor="+many, nil), http.StatusBadRequest, protocol.ErrInvalidRequest)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/machines", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			wantError(t, w.as(t, w.ops, http.MethodGet, "/v1/machines", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines?agent=nobody", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("Agents and actors together keep the machines of either", func(t *testing.T) {
			rt := setupHarnessRuntime(t)
			rt.PauseAutoWake()
			deployMachineAgent(t, rt, "coder")
			writer := deployMachineAgent(t, rt, "writer")
			for _, name := range []string{"m1", "m2", "m3"} {
				rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: name, Agents: protocol.AllAgents()}, "", nil)
			}
			_, c1, _ := createActorOn(t, rt, "coder", "m1")
			_, w2, _ := createActorOn(t, rt, "writer", "m2")
			_, w3, _ := createActorOn(t, rt, "writer", "m3")
			rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+w3.Actor.ID+"/archive", nil, "", nil)
			names := func(query string) []string {
				var list protocol.MachineListResponse
				if resp := rt.GetJSON(t, "/v1/machines?"+query, &list); resp.StatusCode != http.StatusOK {
					t.Fatalf("list %s: %d", query, resp.StatusCode)
				}
				var out []string
				for _, m := range list.Items {
					out = append(out, m.Name)
				}
				slices.Sort(out)
				return out
			}
			// An agent's machines are the ones its actors that are not archived use; an agent is
			// named by its name or its ID.
			if got := names("agent=writer"); !slices.Equal(got, []string{"m2"}) {
				t.Fatalf("agent=writer: %v", got)
			}
			if got := names("agent=coder," + writer.Agent.ID); !slices.Equal(got, []string{"m1", "m2"}) {
				t.Fatalf("agent=coder,writer: %v", got)
			}
			// An actor's machine is listed, archived or not; agents and actors add up.
			if got := names("actor=" + w3.Actor.ID); !slices.Equal(got, []string{"m3"}) {
				t.Fatalf("actor=w3: %v", got)
			}
			if got := names("agent=coder&actor=" + w2.Actor.ID + "," + w3.Actor.ID); !slices.Equal(got, []string{"m1", "m2", "m3"}) {
				t.Fatalf("agent=coder&actor=w2,w3: %v", got)
			}
			if got := names("actor=" + c1.Actor.ID + "&name=m2"); len(got) != 0 {
				t.Fatalf("actor=c1&name=m2: %v", got)
			}
		})
	})

	t.Run("GET /v1/machines/{machine}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			whoMay(t, w, []string{w.manage, w.run}, http.MethodGet, "/v1/machines/box", nil)
		})
		t.Run("200 Machine", func(t *testing.T) {
			w := start(t)
			m, _ := w.online(t, "box")
			for _, ref := range []string{"box", m.Machine.ID} {
				a := w.call(t, http.MethodGet, "/v1/machines/"+ref, nil)
				want(t, a, http.StatusOK)
				obj := a.object(t)
				wantFields(t, obj, machineFields...)
				if obj["online"] != true || obj["enrolled"] != true || obj["os"] == nil || obj["version"] == nil || obj["current"] != true || obj["home"] == nil {
					t.Fatalf("an online machine says what its program said: %v", obj)
				}
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/machines/box", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.as(t, w.ops, http.MethodGet, "/v1/machines/box", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/nobox", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
	})

	t.Run("PATCH /v1/machines/{machine}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			whoMay(t, w, []string{w.manage}, http.MethodPatch, "/v1/machines/box", map[string]any{"agents": "*"})
		})
		t.Run("200 Machine", func(t *testing.T) {
			w := withSandboxes(t)
			w.machine(t, "box")
			a := w.call(t, http.MethodPatch, "/v1/machines/box", map[string]any{"name": "renamed", "agents": []string{}})
			want(t, a, http.StatusOK)
			obj := a.object(t)
			wantFields(t, obj, machineFields...)
			if obj["name"] != "renamed" || len(obj["agents"].([]any)) != 0 {
				t.Fatalf("renamed, for no agents: %v", obj)
			}
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			var m protocol.Machine
			a = w.call(t, http.MethodPatch, "/v1/machines/sb", map[string]any{"idleTimeoutSeconds": 120})
			want(t, a, http.StatusOK)
			a.into(t, &m)
			if m.Sandbox == nil || m.Sandbox.IdleTimeoutSeconds != 120 {
				t.Fatalf("a sandbox's idle time: %s", a.body)
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := withSandboxes(t)
			w.machine(t, "box")
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			for _, c := range []struct {
				machine string
				body    map[string]any
			}{
				{"box", map[string]any{"name": "Not A Name"}},
				{"box", map[string]any{"agents": []string{"nobody"}}},
				{"box", map[string]any{"idleTimeoutSeconds": 120}},
				{"sb", map[string]any{"idleTimeoutSeconds": 59}},
				{"sb", map[string]any{"idleTimeoutSeconds": 2_592_001}},
			} {
				wantError(t, w.call(t, http.MethodPatch, "/v1/machines/"+c.machine, c.body), http.StatusBadRequest, protocol.ErrInvalidRequest)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPatch, "/v1/machines/box", map[string]any{})
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.as(t, w.run, http.MethodPatch, "/v1/machines/box", map[string]any{"name": "x"}), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodPatch, "/v1/machines/nobox", map[string]any{"name": "x"}), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 name_taken", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			w.machine(t, "other")
			wantError(t, w.call(t, http.MethodPatch, "/v1/machines/box", map[string]any{"name": "other"}), http.StatusConflict, protocol.ErrNameTaken)
		})
	})

	t.Run("DELETE /v1/machines/{machine}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			othersRefused(t, w, []string{w.manage}, http.MethodDelete, "/v1/machines/box", nil)
			want(t, w.as(t, w.manage, http.MethodDelete, "/v1/machines/box", nil), http.StatusNoContent)
		})
		t.Run("204", func(t *testing.T) {
			w := withSandboxes(t)
			w.machine(t, "box")
			want(t, w.call(t, http.MethodDelete, "/v1/machines/box", nil), http.StatusNoContent)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/box", nil), http.StatusNotFound, protocol.ErrNotFound)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			_, _, before := w.rt.FakeSandboxStats()
			want(t, w.call(t, http.MethodDelete, "/v1/machines/sb", nil), http.StatusNoContent)
			if _, _, after := w.rt.FakeSandboxStats(); after != before+1 {
				t.Fatalf("a sandbox is deleted at its provider: %d deletes, then %d", before, after)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodDelete, "/v1/machines/box", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.as(t, w.run, http.MethodDelete, "/v1/machines/box", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodDelete, "/v1/machines/nobox", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("502 sandbox_provider_error", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			w.rt.FailFakeSandbox("delete", true)
			wantError(t, w.call(t, http.MethodDelete, "/v1/machines/sb", nil), http.StatusBadGateway, protocol.ErrSandboxProviderError)
			want(t, w.call(t, http.MethodGet, "/v1/machines/sb", nil), http.StatusOK)
			want(t, w.call(t, http.MethodDelete, "/v1/machines/sb?force=true", nil), http.StatusNoContent)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/sb", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("A sandbox whose create was never answered is deleted by its label", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			release := w.rt.HoldFakeSandbox(t, "create")
			done := make(chan answer, 1)
			go func() {
				done <- w.call(t, http.MethodPost, "/v1/sandboxes", map[string]any{"account": "cloud", "name": "sb", "wait": 0})
			}()
			waitFor(t, "the sandbox to be listed", func() bool {
				return w.call(t, http.MethodGet, "/v1/machines/sb", nil).status == http.StatusOK
			})
			_, _, before := w.rt.FakeSandboxStats()
			want(t, w.call(t, http.MethodDelete, "/v1/machines/sb", nil), http.StatusNoContent)
			release()
			if a := <-done; a.status != http.StatusNotFound {
				t.Fatalf("the create of a sandbox removed while it was made: %d %s", a.status, a.body)
			}
			waitFor(t, "its sandbox to be deleted at the provider", func() bool {
				_, _, after := w.rt.FakeSandboxStats()
				return after > before
			})
		})
		t.Run("A sandbox whose provider refuses its account's key is still removed", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			w.rt.RefuseFakeSandboxKey("delete")
			want(t, w.call(t, http.MethodDelete, "/v1/machines/sb", nil), http.StatusNoContent)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/sb", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("Its connection is closed, and what was waited for there is lost", func(t *testing.T) {
			w := start(t)
			m, _ := w.online(t, "box")
			done := make(chan answer, 1)
			go func() {
				done <- w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "sleep 60", "wait": 60})
			}()
			waitFor(t, "the command to run", func() bool {
				var l protocol.MachineCommandListResponse
				w.call(t, http.MethodGet, "/v1/machines/box/commands", nil).into(t, &l)
				return len(l.Items) == 1 && l.Items[0].Status == "running"
			})
			want(t, w.call(t, http.MethodDelete, "/v1/machines/box", nil), http.StatusNoContent)
			if _, ok := w.rt.MachineConnectedSince(m.Machine.ID); ok {
				t.Fatal("its connection is still open")
			}
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Fatal("a call waiting on the machine still waits")
			}
		})
	})
}
