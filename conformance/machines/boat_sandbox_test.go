package machines_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// fakeBoatServer implements a realistic loopback Boat (boat.dev) REST API for black-box conformance testing.
type fakeBoatServer struct {
	srv *httptest.Server

	mu               sync.Mutex
	validKey         string
	arch             string
	nextID           int
	nextPID          int
	sandboxes        map[string]*fakeBoatBox
	snapshots        map[string]*fakeBoatSnap
	processes        map[string]*fakeBoatProc
	deletedBuilders  []string
	confirmDeletes   map[string]string
	idempotencyKeys  []string
	resumingOnce     bool
	stoppingOnce     bool
	patchTTLs        map[string][]int
	resumeCalls      map[string]int
	scriptExitCode   int
	snapSavePolls    int
	onSandboxCreate  func(box *fakeBoatBox)
	onSandboxResume  func(box *fakeBoatBox)
	onSandboxArchive func(box *fakeBoatBox)
	onSandboxDelete  func(box *fakeBoatBox)
	// scriptPolls is how many polls a template's script runs for.
	scriptPolls int
	// createGate, when set, holds a create's answer until it is closed.
	createGate chan struct{}
	listCalls  int
}

type fakeBoatBox struct {
	ID         string
	State      string
	Type       string
	Name       string
	From       string
	NoEnv      bool
	TTLSeconds int
	Labels     map[string]string
	Files      map[string]string
	Uploaded   map[string][]byte
	Commands   []string
}

type fakeBoatSnap struct {
	Name      string
	SandboxID string
	Status    string
	PollsLeft int
}

type fakeBoatProc struct {
	BoxID     string
	PollsLeft int
	ExitCode  int
}

func newFakeBoatServer(t *testing.T) *fakeBoatServer {
	t.Helper()
	fb := &fakeBoatServer{
		validKey:       "boat-secret-key",
		arch:           "x86_64",
		sandboxes:      make(map[string]*fakeBoatBox),
		snapshots:      make(map[string]*fakeBoatSnap),
		processes:      make(map[string]*fakeBoatProc),
		confirmDeletes: make(map[string]string),
		patchTTLs:      make(map[string][]int),
		resumeCalls:    make(map[string]int),
		snapSavePolls:  1,
		scriptPolls:    1,
	}
	fb.srv = httptest.NewServer(http.HandlerFunc(fb.handle))
	t.Cleanup(fb.srv.Close)
	return fb
}

func (fb *fakeBoatServer) URL() string { return fb.srv.URL }

func (fb *fakeBoatServer) handle(w http.ResponseWriter, r *http.Request) {
	// Signed binary upload endpoint (PUT /signed-upload/<boxID>/<path...>, NO Bearer auth required!)
	if strings.HasPrefix(r.URL.Path, "/signed-upload/") {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"signed upload URL must not receive Authorization header"}}`))
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/signed-upload/")
		parts := strings.SplitN(rest, "/", 2)
		boxID, filePath := parts[0], "/"+parts[1]
		raw, _ := io.ReadAll(r.Body)
		fb.mu.Lock()
		if box, ok := fb.sandboxes[boxID]; ok {
			box.Uploaded[filePath] = raw
		}
		fb.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}

	// All REST endpoints require Bearer token.
	fb.mu.Lock()
	wantKey := fb.validKey
	fb.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+wantKey {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad api key"}}`))
		return
	}

	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/me":
		_, _ = w.Write([]byte(`{"user":{"email":"ops@boat.test","login":"boat-ops"}}`))
		return

	case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
		var body struct {
			From       string            `json:"from"`
			Type       string            `json:"type"`
			Name       string            `json:"name"`
			NoEnv      bool              `json:"noEnv"`
			TTLSeconds int               `json:"ttlSeconds"`
			Labels     map[string]string `json:"labels"`
			Files      []struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			} `json:"files"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fb.mu.Lock()
		fb.nextID++
		id := fmt.Sprintf("sbx_%d", fb.nextID)
		if ik := r.Header.Get("idempotency-key"); ik != "" {
			fb.idempotencyKeys = append(fb.idempotencyKeys, ik)
		}
		files := make(map[string]string)
		for _, f := range body.Files {
			files[f.Path] = f.Content
		}
		box := &fakeBoatBox{
			ID:         id,
			State:      "provisioning",
			Type:       body.Type,
			Name:       body.Name,
			From:       body.From,
			NoEnv:      body.NoEnv,
			TTLSeconds: body.TTLSeconds,
			Labels:     body.Labels,
			Files:      files,
			Uploaded:   make(map[string][]byte),
		}
		fb.sandboxes[id] = box
		hook := fb.onSandboxCreate
		gate := fb.createGate
		fb.mu.Unlock()

		// Transition asynchronously to running (just like real Boat provisioning).
		go func() {
			time.Sleep(15 * time.Millisecond)
			fb.mu.Lock()
			if cur, ok := fb.sandboxes[id]; ok {
				cur.State = "running"
			}
			fb.mu.Unlock()
			if hook != nil {
				hook(box)
			}
		}()

		if gate != nil && !body.NoEnv {
			<-gate
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sandbox": map[string]any{"id": id, "state": "provisioning", "type": body.Type, "labels": body.Labels},
		})
		return

	// GET /sandboxes?label=k=v: a page at a time, two to a page.
	case r.Method == http.MethodGet && r.URL.Path == "/sandboxes":
		k, v, _ := strings.Cut(r.URL.Query().Get("label"), "=")
		fb.mu.Lock()
		fb.listCalls++
		var ids []string
		for id, box := range fb.sandboxes {
			if box.Labels[k] == v {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		start := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			start, _ = strconv.Atoi(c)
		}
		end := min(start+2, len(ids))
		page := []map[string]any{}
		for _, id := range ids[min(start, len(ids)):end] {
			box := fb.sandboxes[id]
			page = append(page, map[string]any{"id": id, "state": box.State, "labels": box.Labels})
		}
		fb.mu.Unlock()
		info := map[string]any{"hasMore": end < len(ids)}
		if end < len(ids) {
			info["nextCursor"] = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sandboxes": page, "pageInfo": info})
		return

	case r.Method == http.MethodPost && r.URL.Path == "/saved-snapshots":
		var body struct {
			SandboxID string `json:"sandboxId"`
			Name      string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !validBoatSnapshotName(body.Name) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_name","message":"Snapshot names are 1-63 lowercase letters, digits, or dashes, starting with a letter or digit."}}`))
			return
		}
		fb.mu.Lock()
		fb.snapshots[body.Name] = &fakeBoatSnap{
			Name:      body.Name,
			SandboxID: body.SandboxID,
			Status:    "saving",
			PollsLeft: fb.snapSavePolls,
		}
		fb.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"snapshot": map[string]any{"name": body.Name, "status": "saving"}})
		return

	case strings.HasPrefix(r.URL.Path, "/saved-snapshots/"):
		name := strings.TrimPrefix(r.URL.Path, "/saved-snapshots/")
		fb.mu.Lock()
		defer fb.mu.Unlock()
		snap, ok := fb.snapshots[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"snapshot not found"}}`))
			return
		}
		if r.Method == http.MethodDelete {
			delete(fb.snapshots, name)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if snap.PollsLeft > 0 {
			snap.PollsLeft--
			if snap.PollsLeft == 0 {
				snap.Status = "ready"
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"snapshot": map[string]any{"name": snap.Name, "status": snap.Status}})
		return

	case strings.HasPrefix(r.URL.Path, "/sandboxes/"):
		rest := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
		segs := strings.Split(rest, "/")
		id := segs[0]

		fb.mu.Lock()
		box, ok := fb.sandboxes[id]
		if !ok {
			fb.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"sandbox not found"}}`))
			return
		}

		// GET /sandboxes/{id}
		if len(segs) == 1 && r.Method == http.MethodGet {
			st := box.State
			fb.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"sandbox": map[string]any{"id": id, "state": st}})
			return
		}
		// PATCH /sandboxes/{id}
		if len(segs) == 1 && r.Method == http.MethodPatch {
			var body struct {
				TTLSeconds int `json:"ttlSeconds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			box.TTLSeconds = body.TTLSeconds
			fb.patchTTLs[id] = append(fb.patchTTLs[id], body.TTLSeconds)
			var archived func(*fakeBoatBox)
			if body.TTLSeconds == 1 {
				box.State = "archived"
				archived = fb.onSandboxArchive
			}
			fb.mu.Unlock()
			if archived != nil {
				archived(box)
			}
			_, _ = w.Write([]byte(`{"sandbox":{"id":"` + id + `"}}`))
			return
		}
		// DELETE /sandboxes/{id}
		if len(segs) == 1 && r.Method == http.MethodDelete {
			fb.confirmDeletes[id] = r.Header.Get("x-ascii-confirm-delete")
			if box.NoEnv {
				fb.deletedBuilders = append(fb.deletedBuilders, id)
			}
			delete(fb.sandboxes, id)
			deleted := fb.onSandboxDelete
			fb.mu.Unlock()
			if deleted != nil {
				deleted(box)
			}
			_, _ = w.Write([]byte(`{}`))
			return
		}
		// POST /sandboxes/{id}/stop
		if len(segs) == 2 && segs[1] == "stop" && r.Method == http.MethodPost {
			box.State = "archived"
			archived := fb.onSandboxArchive
			fb.mu.Unlock()
			if archived != nil {
				archived(box)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"ok":true,"type":"sandbox.stopping","id":"` + id + `","status":"archiving"}`))
			return
		}
		// POST /sandboxes/{id}/resume
		if len(segs) == 2 && segs[1] == "resume" && r.Method == http.MethodPost {
			fb.resumeCalls[id]++
			if fb.stoppingOnce {
				fb.stoppingOnce = false
				fb.mu.Unlock()
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"sandbox_stopping","message":"still archiving"}}`))
				return
			}
			if fb.resumingOnce {
				fb.resumingOnce = false
				fb.mu.Unlock()
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"sandbox_resuming","message":"already resuming"}}`))
				return
			}
			var body struct {
				TTLSeconds int `json:"ttlSeconds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			box.TTLSeconds = body.TTLSeconds
			box.State = "running"
			hook := fb.onSandboxResume
			fb.mu.Unlock()
			if hook != nil {
				go hook(box)
			}
			_, _ = w.Write([]byte(`{"sandbox":{"id":"` + id + `","state":"running"}}`))
			return
		}
		// PUT /sandboxes/{id}/files
		if len(segs) == 2 && segs[1] == "files" && r.Method == http.MethodPut {
			var body struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			box.Files[body.Path] = body.Content
			fb.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
			return
		}
		// POST /sandboxes/{id}/files/upload-url
		if len(segs) == 3 && segs[1] == "files" && segs[2] == "upload-url" && r.Method == http.MethodPost {
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			uploadURL := fb.srv.URL + "/signed-upload/" + id + "/" + strings.TrimLeft(body.Path, "/")
			fb.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"url": uploadURL})
			return
		}
		// POST /sandboxes/{id}/commands
		if len(segs) == 2 && segs[1] == "commands" && r.Method == http.MethodPost {
			var body struct {
				Command  string `json:"command"`
				Detached bool   `json:"detached"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			box.Commands = append(box.Commands, body.Command)
			if body.Detached {
				fb.nextPID++
				pid := fmt.Sprintf("p%d", fb.nextPID)
				fb.processes[pid] = &fakeBoatProc{BoxID: id, PollsLeft: fb.scriptPolls, ExitCode: fb.scriptExitCode}
				box.Files["/tmp/acentric-template/output.log"] = "installed custom packages\n"
				fb.mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"processId": pid})
				return
			}
			arch := fb.arch
			logOut := box.Files["/tmp/acentric-template/output.log"]
			fb.mu.Unlock()

			stdout := ""
			switch {
			case body.Command == "uname -m":
				stdout = arch + "\n"
			case strings.HasPrefix(body.Command, "tail -c "):
				stdout = logOut
			case strings.Contains(body.Command, "acentric-machine --version"):
				stdout = "acentric-machine 0.1.0\n"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"exitCode": 0, "stdout": stdout, "stderr": ""})
			return
		}
		// GET /sandboxes/{id}/commands/{pid}
		if len(segs) == 3 && segs[1] == "commands" && r.Method == http.MethodGet {
			proc := fb.processes[segs[2]]
			if proc == nil {
				fb.mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				return
			}
			running := proc.PollsLeft > 0
			if proc.PollsLeft > 0 {
				proc.PollsLeft--
			}
			exitCode := proc.ExitCode
			fb.mu.Unlock()
			if running {
				_ = json.NewEncoder(w).Encode(map[string]any{"running": true})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"running": false, "exitCode": exitCode})
			}
			return
		}
		fb.mu.Unlock()
	}

	w.WriteHeader(http.StatusNotFound)
}

func TestBoatSandboxProviderCatalogSizingAndStateMapping(t *testing.T) {
	t.Run("A size is checked before the provider is asked", func(t *testing.T) {
		t.Run("An account is checked with `GET /me`", func(t *testing.T) {
			t.Run("Boat's states are the engine's", func(t *testing.T) {

				fb := newFakeBoatServer(t)
				rt := harness.StartWithOptions(t, harness.RuntimeOptions{BoatURL: fb.URL()})
				rt.SetupOwner(t, "owner@example.com", "strong-password-1")
				rt.BundleMachineBinary("linux", "amd64", []byte("#!/bin/sh\necho acentric-machine-linux-amd64\n"))

				// 1. Docker is NOT shipped; Boat IS the built-in cloud sandbox provider.
				resp := rt.GetJSON(t, "/v1/sandbox-providers/docker", nil)
				if resp.StatusCode != http.StatusNotFound {
					t.Fatalf("expected docker provider removed (404), got %d", resp.StatusCode)
				}
				var boatProv protocol.SandboxProvider
				resp = rt.GetJSON(t, "/v1/sandbox-providers/boat", &boatProv)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("expected boat provider 200, got %d", resp.StatusCode)
				}
				if boatProv.Idle != protocol.SandboxIdleProvider || boatProv.DefaultSize != "default" {
					t.Fatalf("unexpected boat provider: %+v", boatProv)
				}
				if len(boatProv.Sizes) != 4 {
					t.Fatalf("expected 4 Boat sizes, got %+v", boatProv.Sizes)
				}

				// 2. Bad API key rejected on account creation (401 -> provider failure).
				resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
					Provider: "boat", Name: "bad-boat", APIKey: "wrong-key",
				}, "", nil)
				if resp.StatusCode == http.StatusCreated {
					t.Fatalf("expected invalid Boat API key to fail account creation")
				}

				// 3. Valid Boat account verifies via GET /me (email) AND automatically builds `base` snapshot!
				var acc protocol.SandboxAccount
				resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
					Provider: "boat", Name: "prod-boat", APIKey: "boat-secret-key",
				}, "", &acc)
				if resp.StatusCode != http.StatusCreated {
					t.Fatalf("expected 201 creating Boat account, got %d", resp.StatusCode)
				}
				if acc.Account == nil || *acc.Account != "ops@boat.test" {
					t.Fatalf("expected WhoAmI label ops@boat.test, got %+v", acc.Account)
				}

				// 4. A size Boat does not have is refused before Boat is called.
				var sizeErr protocol.ErrorEnvelope
				resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
					Agents:  protocol.AllAgents(),
					Account: acc.ID, Name: "bad-size", Size: "mega",
				}, "", &sizeErr)
				if resp.StatusCode != http.StatusBadRequest || !strings.Contains(sizeErr.Error.Message, "small (2 vCPU, 4 GB)") {
					t.Fatalf("expected 400 naming Boat's sizes for an unknown size, got %d %+v", resp.StatusCode, sizeErr)
				}

				// 5. Canonical Boat state mapping covers all documented Boat states + 404 -> gone.
				cases := map[string]protocol.SandboxState{
					"init":         protocol.SandboxStarting,
					"provisioning": protocol.SandboxStarting,
					"provisioned":  protocol.SandboxStarting,
					"cloning":      protocol.SandboxStarting,
					"ready":        protocol.SandboxRunning,
					"idle":         protocol.SandboxRunning,
					"running":      protocol.SandboxRunning,
					"archiving":    protocol.SandboxStopping,
					"archived":     protocol.SandboxStopped,
					"error":        protocol.SandboxError,
					"cancelled":    protocol.SandboxGone,
					"weird":        protocol.SandboxUnknown,
				}
				for raw, want := range cases {
					if got := harness.MapBoatState(raw); got != want {
						t.Fatalf("MapBoatState(%q): want %q got %q", raw, want, got)
					}
				}
				st404, err := harness.BoatSandboxState(context.Background(), fb.URL(), "boat-secret-key", "sbx_nonexistent")
				if err != nil || st404 != protocol.SandboxGone {
					t.Fatalf("expected 404 sandbox state to map to gone, got st=%q err=%v", st404, err)
				}
			})
		})
	})
}

func TestBoatTemplateBuildProvisioningResumeTTLandDelete(t *testing.T) {
	t.Run("A template is built on a sandbox of Boat's own, and saved", func(t *testing.T) {
		t.Run("A sandbox is made with `POST /sandboxes`", func(t *testing.T) {

			fb := newFakeBoatServer(t)
			rt := harness.StartWithOptions(t, harness.RuntimeOptions{BoatURL: fb.URL()})
			rt.SetupOwner(t, "owner@example.com", "strong-password-1")

			binaryBytes := []byte("ELF-FAKE-ACENTRIC-MACHINE-LINUX-AMD64")
			rt.BundleMachineBinary("linux", "amd64", binaryBytes)

			// 1. Create Boat account -> automatically builds `base` snapshot using Boat's full builder pipeline!
			var acc protocol.SandboxAccount
			resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
				Provider: "boat", Name: "boat-main", APIKey: "boat-secret-key",
			}, "", &acc)
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("create boat account: %d", resp.StatusCode)
			}

			base := rt.WaitSandboxTemplate(t, acc.ID, "base")
			if !base.Base || base.Status != "ready" || base.ProviderTemplateID == nil {
				t.Fatalf("expected ready base Boat snapshot template, got %+v", base)
			}
			baseSnapName := *base.ProviderTemplateID

			// Verify temporary builder sandbox was deleted in cleanup!
			fb.mu.Lock()
			deletedCount := len(fb.deletedBuilders)
			fb.mu.Unlock()
			if deletedCount != 1 {
				t.Fatalf("expected 1 builder sandbox cleaned up after base build, got %d", deletedCount)
			}

			// 2. Build a custom script template -> runs detached script, tails output, uploads binary, installs systemd unit, saves snapshot, deletes builder!
			var customTpl protocol.SandboxTemplate
			resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/"+acc.ID+"/templates", protocol.CreateSandboxTemplateRequest{
				Name:   "python-ml",
				Script: "apt-get update && apt-get install -y python3",
			}, "", &customTpl)
			if resp.StatusCode != http.StatusAccepted || customTpl.Status != "building" {
				t.Fatalf("expected a custom Boat template building, got %d %+v", resp.StatusCode, customTpl)
			}
			customTpl = rt.WaitSandboxTemplate(t, acc.ID, customTpl.ID)
			if customTpl.Status != "ready" || customTpl.ProviderTemplateID == nil {
				t.Fatalf("expected ready custom Boat template, got %+v", customTpl)
			}
			if !strings.Contains(customTpl.Output, "installed custom packages") || !strings.Contains(customTpl.Output, "acentric-machine 0.1.0") {
				t.Fatalf("expected script + install logs in template output, got %q", customTpl.Output)
			}
			customSnapName := *customTpl.ProviderTemplateID

			// 3. Provision a Boat sandbox from the custom template!
			var m protocol.Machine
			resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
				Agents:             protocol.AllAgents(),
				Account:            acc.ID,
				Name:               "ml-box",
				Template:           customTpl.ID,
				Size:               "large",
				IdleTimeoutSeconds: 900,
			}, "", &m)
			if resp.StatusCode != http.StatusCreated || m.Sandbox == nil || m.Sandbox.ProviderSandboxID == nil {
				t.Fatalf("create boat sandbox: %d %+v", resp.StatusCode, m)
			}
			provID := *m.Sandbox.ProviderSandboxID

			fb.mu.Lock()
			box := fb.sandboxes[provID]
			idemCount := len(fb.idempotencyKeys)
			fromSnap, boxType, boxTTL := "", "", 0
			provFile := ""
			if box != nil {
				fromSnap, boxType, boxTTL = box.From, box.Type, box.TTLSeconds
				provFile = box.Files["/home/user/.acentric-provision.json"]
			}
			fb.mu.Unlock()
			if box == nil {
				t.Fatalf("sandbox %s missing in fake Boat server", provID)
			}
			if fromSnap != customSnapName || boxType != "large" || boxTTL != 900 || idemCount < 3 {
				t.Fatalf("unexpected Boat create payload: from=%q type=%q ttl=%d idem=%d", fromSnap, boxType, boxTTL, idemCount)
			}
			if !strings.Contains(provFile, m.ID) || !strings.Contains(provFile, `"token"`) {
				t.Fatalf("expected provision JSON at /home/user/.acentric-provision.json, got %q", provFile)
			}

			// 4. Connect a real loopback daemon using the exact provision JSON written to Boat -> run command -> verifies KeepFor refreshes Boat TTL!
			var provPayload struct {
				ServerURL string `json:"serverUrl"`
				MachineID string `json:"machineId"`
				Token     string `json:"token"`
			}
			if err := json.Unmarshal([]byte(provFile), &provPayload); err != nil {
				t.Fatalf("unmarshal provision file: %v", err)
			}
			ld := rt.StartLoopbackDaemon(t, provPayload.MachineID, provPayload.Token)
			defer ld.Stop()

			var cmdRes protocol.MachineCommand
			resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+m.ID+"/commands", protocol.RunMachineCommandRequest{
				Command: "echo boat-live-ok",
			}, "", &cmdRes)
			if resp.StatusCode != http.StatusOK || !strings.Contains(cmdRes.Tail, "boat-live-ok") {
				t.Fatalf("run command on Boat sandbox: %d %+v", resp.StatusCode, cmdRes)
			}
			// Its idle time is put off once the command has run, at Boat's timer.
			rt.SweepIdleSandboxes(t)
			fb.mu.Lock()
			ttls := append([]int(nil), fb.patchTTLs[provID]...)
			fb.mu.Unlock()
			sawKeepTTL := false
			for _, ttl := range ttls {
				if ttl == 900 {
					sawKeepTTL = true
				}
			}
			if !sawKeepTTL {
				t.Fatalf("expected KeepFor PATCH ttlSeconds=900 on active Boat command, got PATCHes=%v", ttls)
			}

			// 5. Stop sandbox (shortens TTL) and Start/Resume sandbox (idempotently handles `sandbox_resuming`!).
			resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+m.ID+"/stop", nil, "", &m)
			if resp.StatusCode != http.StatusOK || m.Sandbox.State != protocol.SandboxStopped {
				t.Fatalf("stop boat sandbox: %d %+v", resp.StatusCode, m.Sandbox)
			}
			ld.Stop()
			fb.mu.Lock()
			fb.resumingOnce = true // First resume returns 409 sandbox_resuming -> BoatProvider treats idempotently!
			fb.mu.Unlock()
			// Reconnect daemon in background after Stop released its flock so Start sees it come back online quickly.
			restartedCh := make(chan struct{})
			go func() {
				defer close(restartedCh)
				time.Sleep(30 * time.Millisecond)
				rt.StartLoopbackDaemonInDir(t, ld.StateDir, nil)
			}()
			resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+m.ID+"/start", nil, "", &m)
			<-restartedCh
			if resp.StatusCode != http.StatusOK || m.Sandbox.State != protocol.SandboxRunning {
				t.Fatalf("expected idempotent start on sandbox_resuming, got %d %+v", resp.StatusCode, m.Sandbox)
			}

			// 6. Delete Boat sandbox -> verifies DELETE /sandboxes/{id} with `x-ascii-confirm-delete: <id>` header!
			resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/machines/"+m.ID, nil, "", nil)
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("delete boat sandbox: %d", resp.StatusCode)
			}
			fb.mu.Lock()
			confirmHdr := fb.confirmDeletes[provID]
			fb.mu.Unlock()
			if confirmHdr != provID {
				t.Fatalf("expected x-ascii-confirm-delete=%q, got %q", provID, confirmHdr)
			}

			// 7. Delete custom template -> verifies DELETE /saved-snapshots/{name}, then delete account -> cleans up base snapshot too!
			resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sandbox-accounts/"+acc.ID+"/templates/"+customTpl.ID, nil, "", nil)
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("delete custom template: %d", resp.StatusCode)
			}
			resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sandbox-accounts/"+acc.ID, nil, "", nil)
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("delete boat account: %d", resp.StatusCode)
			}
			fb.mu.Lock()
			_, customStillExists := fb.snapshots[customSnapName]
			_, baseStillExists := fb.snapshots[baseSnapName]
			fb.mu.Unlock()
			if customStillExists || baseStillExists {
				t.Fatalf("expected both custom and base snapshots deleted at Boat (custom=%v base=%v)", customStillExists, baseStillExists)
			}
		})
	})
}

func validBoatSnapshotName(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLower && !isDigit {
			return false
		}
		if !isLower && !isDigit && c != '-' {
			return false
		}
	}
	return true
}
