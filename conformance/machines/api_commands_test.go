package machines_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestEnrolmentAPI(t *testing.T) {
	t.Run("POST /v1/machines/{machine}/token", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			whoMay(t, w, []string{w.manage}, http.MethodPost, "/v1/machines/box/token", nil)
		})
		t.Run("200 MachineTokenResponse", func(t *testing.T) {
			w := start(t)
			first := w.machine(t, "box")
			a := w.call(t, http.MethodPost, "/v1/machines/box/token", nil)
			want(t, a, http.StatusOK)
			obj := a.object(t)
			wantFields(t, obj, tokenFields...)
			wantFields(t, child(t, obj, "machine"), machineFields...)
			var next protocol.MachineTokenResponse
			a.into(t, &next)
			key, _ := publicKey(t)
			// The one before no longer enrols.
			wantError(t, w.as(t, "", http.MethodPost, "/v1/machines/box/enrol", map[string]any{"token": first.Token, "publicKey": key}), http.StatusUnauthorized, protocol.ErrUnauthorized)
			want(t, w.as(t, "", http.MethodPost, "/v1/machines/box/enrol", map[string]any{"token": next.Token, "publicKey": key}), http.StatusOK)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/machines/box/token", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.as(t, w.run, http.MethodPost, "/v1/machines/box/token", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/nobox/token", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 conflict", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/sb/token", nil), http.StatusConflict, protocol.ErrConflict)
		})
	})

	t.Run("POST /v1/machines/{machine}/enrol", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			m := w.machine(t, "box")
			key, _ := publicKey(t)
			want(t, w.as(t, "", http.MethodPost, "/v1/machines/box/enrol", map[string]any{"token": m.Token, "publicKey": key}), http.StatusOK)
		})
		t.Run("200 EnrolMachineResponse", func(t *testing.T) {
			w := start(t)
			m := w.machine(t, "box")
			key, _ := publicKey(t)
			a := w.as(t, "", http.MethodPost, "/v1/machines/"+m.Machine.ID+"/enrol", map[string]any{"token": m.Token, "publicKey": key})
			want(t, a, http.StatusOK)
			obj := a.object(t)
			wantFields(t, obj, "id")
			if obj["id"] != m.Machine.ID {
				t.Fatalf("its ID: %v", obj)
			}
			if got := w.get(t, "box"); !got.Enrolled || got.EnrolledAt == nil {
				t.Fatalf("enrolled: %+v", got)
			}
			// The token no longer enrols.
			other, _ := publicKey(t)
			wantError(t, w.as(t, "", http.MethodPost, "/v1/machines/box/enrol", map[string]any{"token": m.Token, "publicKey": other}), http.StatusUnauthorized, protocol.ErrUnauthorized)
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := start(t)
			m := w.machine(t, "box")
			for _, key := range []string{"not base64!", base64.StdEncoding.EncodeToString([]byte("short"))} {
				wantError(t, w.as(t, "", http.MethodPost, "/v1/machines/box/enrol", map[string]any{"token": m.Token, "publicKey": key}), http.StatusBadRequest, protocol.ErrInvalidRequest)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			m := w.machine(t, "other")
			key, _ := publicKey(t)
			// Another machine's token, then one past its expiry.
			wantError(t, w.as(t, "", http.MethodPost, "/v1/machines/box/enrol", map[string]any{"token": m.Token, "publicKey": key}), http.StatusUnauthorized, protocol.ErrUnauthorized)
			w.rt.Advance(31 * time.Minute)
			wantError(t, w.as(t, "", http.MethodPost, "/v1/machines/other/enrol", map[string]any{"token": m.Token, "publicKey": key}), http.StatusUnauthorized, protocol.ErrUnauthorized)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			key, _ := publicKey(t)
			wantError(t, w.as(t, "", http.MethodPost, "/v1/machines/nobox/enrol", map[string]any{"token": "x", "publicKey": key}), http.StatusNotFound, protocol.ErrNotFound)
		})
	})

	t.Run("GET /v1/machines/{machine}/connect", func(t *testing.T) {
		// dial connects as a machine program and reads the challenge.
		dial := func(t *testing.T, w *world, machine string) (*websocket.Conn, string) {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ws, _, err := websocket.Dial(ctx, w.rt.BaseURL+"/v1/machines/"+machine+"/connect", &websocket.DialOptions{HTTPClient: w.rt.NewClient(t)})
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { _ = ws.CloseNow() })
			var chal protocol.DaemonFrame
			_, raw, err := ws.Read(ctx)
			if err != nil || json.Unmarshal(raw, &chal) != nil || chal.Type != "challenge" || chal.Nonce == "" {
				t.Fatalf("challenge: %v %s", err, raw)
			}
			return ws, chal.Nonce
		}
		send := func(t *testing.T, ws *websocket.Conn, f protocol.DaemonFrame) {
			t.Helper()
			b, _ := json.Marshal(f)
			if err := ws.Write(context.Background(), websocket.MessageText, b); err != nil {
				t.Fatal(err)
			}
		}
		// told reads what the server says, and that it then closes the connection.
		told := func(t *testing.T, ws *websocket.Conn) protocol.DaemonFrame {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var f protocol.DaemonFrame
			_, raw, err := ws.Read(ctx)
			if err != nil || json.Unmarshal(raw, &f) != nil {
				t.Fatalf("read: %v %s", err, raw)
			}
			if _, _, err := ws.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("the connection is not closed: %v", err)
			}
			return f
		}
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			m := w.machine(t, "box")
			key, priv := publicKey(t)
			want(t, w.as(t, "", http.MethodPost, "/v1/machines/box/enrol", map[string]any{"token": m.Token, "publicKey": key}), http.StatusOK)
			ws, nonce := dial(t, w, m.Machine.ID)
			send(t, ws, protocol.DaemonFrame{Type: "auth", Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(nonce))), Info: &protocol.DaemonInfo{OS: "linux", Arch: "amd64", Home: "/home/x", Version: protocol.Version}})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var ready protocol.DaemonFrame
			if _, raw, err := ws.Read(ctx); err != nil || json.Unmarshal(raw, &ready) != nil || ready.Type != "ready" || ready.ID != m.Machine.ID {
				t.Fatalf("ready: %v %s", err, raw)
			}
			waitFor(t, "the machine to be online", func() bool { return w.get(t, "box").Online })
		})
		t.Run("A program that does not prove it is the machine is told why, and the connection is closed", func(t *testing.T) {
			w := start(t)
			m := w.machine(t, "box")
			// Not enrolled.
			ws, nonce := dial(t, w, m.Machine.ID)
			_, priv := publicKey(t)
			send(t, ws, protocol.DaemonFrame{Type: "auth", Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(nonce)))})
			if f := told(t, ws); f.Type != "error" || f.Error == "" {
				t.Fatalf("not enrolled: %+v", f)
			}
			// A signature that is not its key's.
			key, _ := publicKey(t)
			want(t, w.as(t, "", http.MethodPost, "/v1/machines/box/enrol", map[string]any{"token": m.Token, "publicKey": key}), http.StatusOK)
			ws, nonce = dial(t, w, m.Machine.ID)
			send(t, ws, protocol.DaemonFrame{Type: "auth", Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(nonce)))})
			if f := told(t, ws); f.Type != "error" || f.Error == "" {
				t.Fatalf("not its key: %+v", f)
			}
			if w.get(t, "box").Online {
				t.Fatal("online without proving it is the machine")
			}
		})
	})
}

func TestCommandsAPI(t *testing.T) {
	t.Run("POST /v1/machines/{machine}/commands", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			whoMay(t, w, []string{w.run}, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "true", "wait": 10})
		})
		t.Run("200 MachineCommand", func(t *testing.T) {
			w := start(t)
			m, _ := w.online(t, "box")
			a := w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "echo hello; echo there; exit 3", "wait": 20})
			want(t, a, http.StatusOK)
			obj := a.object(t)
			wantFields(t, obj, commandFields...)
			var c protocol.MachineCommand
			a.into(t, &c)
			if c.Status != "exited" || c.Exit == nil || *c.Exit != 3 || c.Machine != m.Machine.ID || c.Cwd != "~" || c.Lines != 2 || !strings.Contains(c.Tail, "there") || c.EndedAt == nil || c.ID != "c1" {
				t.Fatalf("an ended command: %s", a.body)
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			for _, body := range []map[string]any{
				{},
				{"command": "true", "cwd": "relative/dir"},
				{"command": "true", "timeout": -1},
				{"command": "true", "wait": -1},
				{"command": "true", "wait": 301},
			} {
				wantError(t, w.call(t, http.MethodPost, "/v1/machines/box/commands", body), http.StatusBadRequest, protocol.ErrInvalidRequest)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "true"})
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			wantError(t, w.as(t, w.manage, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "true"}), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/nobox/commands", map[string]any{"command": "true"}), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("409 machine_offline", func(t *testing.T) {
			w := withSandboxes(t)
			w.machine(t, "box")
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "true"}), http.StatusConflict, protocol.ErrMachineOffline)
			// A sandbox gone at its provider.
			w.account(t, "cloud")
			sb := w.sandbox(t, "cloud", "sb")
			want(t, w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusOK)
			w.rt.LoseFakeSandbox(sb.ID)
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/sb/commands", map[string]any{"command": "true"}), http.StatusConflict, protocol.ErrMachineOffline)
			var l protocol.MachineCommandListResponse
			w.call(t, http.MethodGet, "/v1/machines/sb/commands", nil).into(t, &l)
			if len(l.Items) != 0 {
				t.Fatalf("nothing is run: %+v", l.Items)
			}
		})
		t.Run("The command goes on when the wait runs out", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			a := w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "echo begun; sleep 1; echo done", "wait": 0})
			want(t, a, http.StatusOK)
			var c protocol.MachineCommand
			a.into(t, &c)
			if c.Status != "starting" && c.Status != "running" {
				t.Fatalf("answered as it stands: %s", a.body)
			}
			a = w.call(t, http.MethodGet, "/v1/machines/box/commands/"+c.ID+"?wait=20", nil)
			a.into(t, &c)
			if c.Status != "exited" || !strings.Contains(c.Tail, "done") {
				t.Fatalf("its ending is stored: %s", a.body)
			}
		})
		t.Run("A sandbox is woken first", func(t *testing.T) {
			w := withSandboxes(t)
			w.account(t, "cloud")
			w.sandbox(t, "cloud", "sb")
			want(t, w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusOK)
			if c := w.runCommand(t, "sb", "echo awake"); c.Status != "exited" || !strings.Contains(c.Tail, "awake") {
				t.Fatalf("run on the woken sandbox: %+v", c)
			}
			if m := w.get(t, "sb"); !m.Online || m.Sandbox.State != protocol.SandboxRunning {
				t.Fatalf("woken: %+v", m)
			}
		})
	})

	t.Run("GET /v1/machines/{machine}/commands", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			whoMay(t, w, []string{w.run}, http.MethodGet, "/v1/machines/box/commands", nil)
		})
		t.Run("200 MachineCommandListResponse", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			for i := range 3 {
				w.runCommand(t, "box", "echo "+strconv.Itoa(i))
			}
			a := w.call(t, http.MethodGet, "/v1/machines/box/commands", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), listFields...)
			var l protocol.MachineCommandListResponse
			a.into(t, &l)
			if len(l.Items) != 3 || l.Items[0].ID != "c3" || l.Items[2].ID != "c1" {
				t.Fatalf("the newest first: %s", a.body)
			}
			w.call(t, http.MethodGet, "/v1/machines/box/commands?limit=2", nil).into(t, &l)
			if len(l.Items) != 2 {
				t.Fatalf("limit=2: %+v", l.Items)
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			for _, limit := range []string{"0", "-1", "x"} {
				wantError(t, w.call(t, http.MethodGet, "/v1/machines/box/commands?limit="+limit, nil), http.StatusBadRequest, protocol.ErrInvalidRequest)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/machines/box/commands", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.as(t, w.manage, http.MethodGet, "/v1/machines/box/commands", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/nobox/commands", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
	})

	t.Run("GET /v1/machines/{machine}/commands/{command}", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			c := w.runCommand(t, "box", "true")
			whoMay(t, w, []string{w.run}, http.MethodGet, "/v1/machines/box/commands/"+c.ID, nil)
		})
		t.Run("200 MachineCommand", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			a := w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "echo partial; sleep 30", "wait": 0})
			var c protocol.MachineCommand
			a.into(t, &c)
			var got protocol.MachineCommand
			waitFor(t, "its output so far", func() bool {
				a = w.call(t, http.MethodGet, "/v1/machines/box/commands/"+c.ID+"?wait=0", nil)
				a.into(t, &got)
				return got.Status == "running" && got.Output != nil && strings.Contains(*got.Output, "partial")
			})
			wantFields(t, a.object(t), commandFields...)
			want(t, w.call(t, http.MethodPost, "/v1/machines/box/commands/"+c.ID+"/stop", nil), http.StatusOK)
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			c := w.runCommand(t, "box", "true")
			for _, wait := range []string{"x", "-1", "301"} {
				wantError(t, w.call(t, http.MethodGet, "/v1/machines/box/commands/"+c.ID+"?wait="+wait, nil), http.StatusBadRequest, protocol.ErrInvalidRequest)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/machines/box/commands/c1", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			c := w.runCommand(t, "box", "true")
			wantError(t, w.as(t, w.manage, http.MethodGet, "/v1/machines/box/commands/"+c.ID, nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/nobox/commands/c1", nil), http.StatusNotFound, protocol.ErrNotFound)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/box/commands/c9", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
	})

	t.Run("POST /v1/machines/{machine}/commands/{command}/stop", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			c := w.runCommand(t, "box", "true")
			whoMay(t, w, []string{w.run}, http.MethodPost, "/v1/machines/box/commands/"+c.ID+"/stop", nil)
		})
		t.Run("200 MachineCommand", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			a := w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "sleep 60", "wait": 0})
			var c protocol.MachineCommand
			a.into(t, &c)
			a = w.call(t, http.MethodPost, "/v1/machines/box/commands/"+c.ID+"/stop", nil)
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), commandFields...)
			a.into(t, &c)
			if c.Status != "stopped" || c.StoppedBy != "stop" {
				t.Fatalf("stopped: %s", a.body)
			}
			// One that has ended is answered as it is.
			again := w.call(t, http.MethodPost, "/v1/machines/box/commands/"+c.ID+"/stop", nil)
			var same protocol.MachineCommand
			again.into(t, &same)
			if same.Status != "stopped" || same.EndedAt == nil || *same.EndedAt != *c.EndedAt {
				t.Fatalf("an ended command: %s", again.body)
			}
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodPost, "/v1/machines/box/commands/c1/stop", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			c := w.runCommand(t, "box", "true")
			wantError(t, w.as(t, w.manage, http.MethodPost, "/v1/machines/box/commands/"+c.ID+"/stop", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/nobox/commands/c1/stop", nil), http.StatusNotFound, protocol.ErrNotFound)
			wantError(t, w.call(t, http.MethodPost, "/v1/machines/box/commands/c9/stop", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("A stop asked while the machine is not connected is sent when it connects", func(t *testing.T) {
			w := start(t)
			m, d := w.online(t, "box")
			a := w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "sleep 60", "wait": 0})
			var c protocol.MachineCommand
			a.into(t, &c)
			waitFor(t, "it to run", func() bool {
				w.call(t, http.MethodGet, "/v1/machines/box/commands/"+c.ID, nil).into(t, &c)
				return c.Status == "running"
			})
			d.Stop()
			waitFor(t, "the machine to go offline", func() bool { return !w.get(t, "box").Online })
			a = w.call(t, http.MethodPost, "/v1/machines/box/commands/"+c.ID+"/stop", nil)
			want(t, a, http.StatusOK)
			a.into(t, &c)
			if c.Status != "running" {
				t.Fatalf("answered at once, still running: %s", a.body)
			}
			w.rt.StartLoopbackDaemonInDir(t, d.StateDir, nil)
			waitFor(t, "the stop to be sent", func() bool {
				w.call(t, http.MethodGet, "/v1/machines/"+m.Machine.ID+"/commands/"+c.ID, nil).into(t, &c)
				return c.Status == "stopped"
			})
		})
	})
}

func TestFilesAPI(t *testing.T) {
	t.Run("GET /v1/machines/{machine}/files", func(t *testing.T) {
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			w.runCommand(t, "box", "echo hi > ~/f.txt")
			whoMay(t, w, []string{w.run}, http.MethodGet, "/v1/machines/box/files?path=f.txt", nil)
		})
		t.Run("200", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			w.runCommand(t, "box", "printf 0123456789 > ~/f.txt")
			for path, wantBody := range map[string]string{
				"f.txt":              "0123456789",
				"~/f.txt":            "0123456789",
				"f.txt&from=3&max=4": "3456",
			} {
				resp, body := w.rt.GetRaw(t, w.rt.Client, "/v1/machines/box/files?path="+path, "")
				if resp.StatusCode != http.StatusOK || string(body) != wantBody || resp.Header.Get("x-file-size") != "10" {
					t.Errorf("%s: %d %q size=%q", path, resp.StatusCode, body, resp.Header.Get("x-file-size"))
				}
			}
			home := w.get(t, "box").Home
			if resp, body := w.rt.GetRaw(t, w.rt.Client, "/v1/machines/box/files?path="+*home+"/f.txt", ""); resp.StatusCode != http.StatusOK || string(body) != "0123456789" {
				t.Errorf("absolute: %d %q", resp.StatusCode, body)
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/box/files", nil), http.StatusBadRequest, protocol.ErrInvalidRequest)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			unauthorized(t, start(t), http.MethodGet, "/v1/machines/box/files?path=f", nil)
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			wantError(t, w.as(t, w.manage, http.MethodGet, "/v1/machines/box/files?path=f", nil), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/nobox/files?path=f", nil), http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("403 machine_refused", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			a := w.call(t, http.MethodGet, "/v1/machines/box/files?path=no-such-file", nil)
			wantError(t, a, http.StatusForbidden, protocol.ErrMachineRefused)
			if a.message() == "" {
				t.Fatal("it says why")
			}
		})
		t.Run("409 machine_offline", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, w.call(t, http.MethodGet, "/v1/machines/box/files?path=f", nil), http.StatusConflict, protocol.ErrMachineOffline)
		})
	})

	t.Run("PUT /v1/machines/{machine}/files", func(t *testing.T) {
		put := func(t *testing.T, w *world, token, query string, data []byte) answer {
			t.Helper()
			var raw json.RawMessage
			client := w.rt.Client
			if token != "" {
				client = w.rt.NewClient(t)
			}
			resp := w.rt.PutRaw(t, client, "/v1/machines/box/files?"+query, data, token, &raw)
			return answer{resp.StatusCode, raw}
		}
		t.Run("who may", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			if a := put(t, w, w.run, "path=f.txt", []byte("x")); a.status != http.StatusOK {
				t.Fatalf("machines:run: %d %s", a.status, a.body)
			}
			for _, k := range []string{w.manage, w.ops, w.other, w.agent} {
				wantError(t, put(t, w, k, "path=f.txt", []byte("x")), http.StatusForbidden, protocol.ErrForbidden)
			}
		})
		t.Run("200 MachineFileWriteResponse", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			a := put(t, w, "", "path=dir/sub/f.txt", []byte("hello world"))
			want(t, a, http.StatusOK)
			wantFields(t, a.object(t), writeFileFields...)
			var res protocol.MachineFileWriteResponse
			a.into(t, &res)
			if res.Size != 11 || !strings.HasSuffix(res.Path, "dir/sub/f.txt") {
				t.Fatalf("written: %s", a.body)
			}
			a = put(t, w, "", "path=dir/sub/f.txt&from=6", []byte("there"))
			a.into(t, &res)
			if _, body := w.rt.GetRaw(t, w.rt.Client, "/v1/machines/box/files?path=dir/sub/f.txt", ""); string(body) != "hello there" || res.Size != 11 {
				t.Fatalf("written from a byte on: %q %s", body, a.body)
			}
			put(t, w, "", "path=dir/sub/f.txt", []byte("new"))
			if _, body := w.rt.GetRaw(t, w.rt.Client, "/v1/machines/box/files?path=dir/sub/f.txt", ""); string(body) != "new" {
				t.Fatalf("from 0 makes the file anew: %q", body)
			}
		})
		t.Run("400 invalid_request", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			wantError(t, put(t, w, "", "", []byte("x")), http.StatusBadRequest, protocol.ErrInvalidRequest)
		})
		t.Run("401 unauthorized", func(t *testing.T) {
			w := start(t)
			resp := w.rt.PutRaw(t, w.rt.NewClient(t), "/v1/machines/box/files?path=f", []byte("x"), "", nil)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("got %d", resp.StatusCode)
			}
		})
		t.Run("403 forbidden", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			wantError(t, put(t, w, w.manage, "path=f", []byte("x")), http.StatusForbidden, protocol.ErrForbidden)
		})
		t.Run("404 not_found", func(t *testing.T) {
			w := start(t)
			var raw json.RawMessage
			resp := w.rt.PutRaw(t, w.rt.Client, "/v1/machines/nobox/files?path=f", []byte("x"), "", &raw)
			wantError(t, answer{resp.StatusCode, raw}, http.StatusNotFound, protocol.ErrNotFound)
		})
		t.Run("403 machine_refused", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			a := put(t, w, "", "path=/dev/null/not-a-folder/f", []byte("x"))
			wantError(t, a, http.StatusForbidden, protocol.ErrMachineRefused)
		})
		t.Run("409 machine_offline", func(t *testing.T) {
			w := start(t)
			w.machine(t, "box")
			wantError(t, put(t, w, "", "path=f", []byte("x")), http.StatusConflict, protocol.ErrMachineOffline)
		})
		t.Run("413 too_large", func(t *testing.T) {
			w := start(t)
			w.online(t, "box")
			wantError(t, put(t, w, "", "path=f", bytes.Repeat([]byte("x"), 8<<20+1)), http.StatusRequestEntityTooLarge, protocol.ErrTooLarge)
		})
	})
}
