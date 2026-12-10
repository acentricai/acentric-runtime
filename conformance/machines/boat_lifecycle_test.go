package machines_test

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// boatBoxSim runs what a Boat box made from an engine's template runs: the template's start-up
// script, with the real daemon on its PATH, in a home of its own that is kept while it sleeps.
// Each box reaches the engine through a network of its own: a box Boat archives is gone with
// its connections left open at the engine, as a machine that vanished leaves them.
type boatBoxSim struct {
	t   *testing.T
	fb  *fakeBoatServer
	bin string

	mu    sync.Mutex
	homes map[string]string
	procs map[string]*exec.Cmd
	logs  map[string]*bytes.Buffer
	boots map[string]int
	nets  map[string]*boxNet
}

// boxNet relays a box's connections to the engine.
type boxNet struct {
	ln     net.Listener
	target string

	mu   sync.Mutex
	live map[net.Conn]net.Conn // the box's end: the engine's end
	held []net.Conn
	// dropped are the box's ends whose traffic goes nowhere, either way.
	dropped map[net.Conn]bool
}

func newBoxNet(t *testing.T, engineURL string) *boxNet {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("box network: %v", err)
	}
	u, _ := url.Parse(engineURL)
	n := &boxNet{ln: ln, target: u.Host, live: make(map[net.Conn]net.Conn), dropped: make(map[net.Conn]bool)}
	go func() {
		for {
			box, err := ln.Accept()
			if err != nil {
				return
			}
			engine, err := net.Dial("tcp", n.target)
			if err != nil {
				_ = box.Close()
				continue
			}
			n.mu.Lock()
			n.live[box] = engine
			n.mu.Unlock()
			go n.relay(box, engine)
		}
	}()
	return n
}

func (n *boxNet) url() string { return "http://" + n.ln.Addr().String() }

func (n *boxNet) relay(box, engine net.Conn) {
	done := make(chan struct{}, 2)
	pass := func(to, from net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			k, err := from.Read(buf)
			if k > 0 {
				n.mu.Lock()
				drop := n.dropped[box]
				n.mu.Unlock()
				if !drop {
					if _, werr := to.Write(buf[:k]); werr != nil {
						break
					}
				}
			}
			if err != nil {
				break
			}
		}
		done <- struct{}{}
	}
	go pass(engine, box)
	go pass(box, engine)
	<-done
	n.mu.Lock()
	_, live := n.live[box]
	delete(n.live, box)
	n.mu.Unlock()
	_ = box.Close()
	// A box that vanished closes nothing at the engine.
	if live {
		_ = engine.Close()
	}
}

// vanish cuts the box off: what it had open at the engine stays open, and hears nothing again.
func (n *boxNet) vanish() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for box, engine := range n.live {
		delete(n.live, box)
		n.held = append(n.held, engine)
		_ = box.Close()
	}
}

// cut is the network between the box and the engine failing: what is open stays open at both
// ends, and nothing gets through it again. New connections get through.
func (n *boxNet) cut() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for box, engine := range n.live {
		delete(n.live, box)
		n.dropped[box] = true
		n.held = append(n.held, engine)
	}
}

func (n *boxNet) close() {
	_ = n.ln.Close()
	n.mu.Lock()
	defer n.mu.Unlock()
	for box, engine := range n.live {
		_ = box.Close()
		_ = engine.Close()
	}
	for _, engine := range n.held {
		_ = engine.Close()
	}
	for box := range n.dropped {
		_ = box.Close()
	}
}

func newBoatBoxSim(t *testing.T, fb *fakeBoatServer) *boatBoxSim {
	t.Helper()
	sim := &boatBoxSim{
		t:     t,
		fb:    fb,
		bin:   harness.MachineBinaryPath(t),
		homes: make(map[string]string),
		procs: make(map[string]*exec.Cmd),
		logs:  make(map[string]*bytes.Buffer),
		boots: make(map[string]int),
		nets:  make(map[string]*boxNet),
	}
	fb.mu.Lock()
	fb.onSandboxCreate = sim.boot
	// Boat archives a box: it is gone, and one resumed boots again from its disk.
	fb.onSandboxArchive = func(box *fakeBoatBox) { sim.archive(box.ID) }
	fb.onSandboxResume = func(box *fakeBoatBox) {
		sim.kill(box.ID)
		sim.boot(box)
	}
	fb.onSandboxDelete = func(box *fakeBoatBox) { sim.kill(box.ID) }
	fb.mu.Unlock()
	t.Cleanup(func() {
		sim.mu.Lock()
		ids := make([]string, 0, len(sim.procs))
		for id := range sim.procs {
			ids = append(ids, id)
		}
		sim.mu.Unlock()
		for _, id := range ids {
			sim.kill(id)
		}
		sim.mu.Lock()
		defer sim.mu.Unlock()
		for _, home := range sim.homes {
			_ = os.RemoveAll(home)
		}
		for _, n := range sim.nets {
			n.close()
		}
	})
	return sim
}

func (sim *boatBoxSim) boot(box *fakeBoatBox) {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	home, known := sim.homes[box.ID]
	if !known {
		// A builder has nothing to enrol with: nothing of the engine's runs on it.
		sim.fb.mu.Lock()
		provision, ok := box.Files["/home/user/.acentric-provision.json"]
		sim.fb.mu.Unlock()
		if !ok {
			return
		}
		dir, err := os.MkdirTemp("", "boat-home-*")
		if err != nil {
			sim.t.Errorf("box home: %v", err)
			return
		}
		home = dir
		sim.homes[box.ID] = home
		// It reaches the engine through its own network.
		var prov map[string]any
		if err := json.Unmarshal([]byte(provision), &prov); err != nil {
			sim.t.Errorf("provision file: %v", err)
			return
		}
		n := newBoxNet(sim.t, prov["serverUrl"].(string))
		sim.nets[box.ID] = n
		prov["serverUrl"] = n.url()
		raw, _ := json.Marshal(prov)
		if err := os.WriteFile(filepath.Join(home, ".acentric-provision.json"), raw, 0o600); err != nil {
			sim.t.Errorf("provision file: %v", err)
			return
		}
	}
	cmd := exec.Command("sh", "-c", harness.BoatBootScript)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"PATH="+filepath.Dir(sim.bin)+":"+os.Getenv("PATH"),
		"ACENTRIC_MACHINE_PING_MS=100",
		"ACENTRIC_MACHINE_SILENCE_MS=800",
	)
	logs := sim.logs[box.ID]
	if logs == nil {
		logs = &bytes.Buffer{}
		sim.logs[box.ID] = logs
	}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		sim.t.Errorf("boot %s: %v", box.ID, err)
		return
	}
	sim.procs[box.ID] = cmd
	sim.boots[box.ID]++
}

func (sim *boatBoxSim) signal(id string, sig syscall.Signal) {
	sim.mu.Lock()
	cmd := sim.procs[id]
	sim.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(sig)
	}
}

// archive is Boat archiving the box: what ran on it is gone, and the engine is not told.
func (sim *boatBoxSim) archive(id string) {
	sim.mu.Lock()
	n := sim.nets[id]
	sim.mu.Unlock()
	if n != nil {
		n.vanish()
	}
	sim.kill(id)
}

// cutNetwork leaves the box's connections open, and gets nothing through them.
func (sim *boatBoxSim) cutNetwork(id string) {
	sim.mu.Lock()
	n := sim.nets[id]
	sim.mu.Unlock()
	if n != nil {
		n.cut()
	}
}

func (sim *boatBoxSim) kill(id string) {
	sim.mu.Lock()
	cmd := sim.procs[id]
	delete(sim.procs, id)
	sim.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

func (sim *boatBoxSim) home(id string) string {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	return sim.homes[id]
}

func (sim *boatBoxSim) bootCount(id string) int {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	return sim.boots[id]
}

func (sim *boatBoxSim) log(id string) string {
	sim.mu.Lock()
	defer sim.mu.Unlock()
	if b := sim.logs[id]; b != nil {
		return b.String()
	}
	return ""
}

func waitMachineOnline(t *testing.T, rt *harness.Runtime, id string, online bool, within time.Duration) protocol.Machine {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		var m protocol.Machine
		rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/"+id, nil, "", &m)
		if m.Online == online {
			return m
		}
		if time.Now().After(deadline) {
			t.Fatalf("machine %s: expected online=%v within %s, got %+v", id, online, within, m)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func runOn(t *testing.T, rt *harness.Runtime, id, command string) protocol.MachineCommand {
	t.Helper()
	var res protocol.MachineCommand
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+id+"/commands", protocol.RunMachineCommandRequest{Command: command}, "", &res)
	if resp.StatusCode != http.StatusOK || res.Exit == nil || *res.Exit != 0 {
		t.Fatalf("run %q on %s: %d %+v", command, id, resp.StatusCode, res)
	}
	return res
}

func boatRuntime(t *testing.T, fb *fakeBoatServer) *harness.Runtime {
	t.Helper()
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{BoatURL: fb.URL()})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt.BundleMachineBinary("linux", "amd64", []byte("ELF-FAKE-ACENTRIC-MACHINE-LINUX-AMD64"))
	times := harness.DefaultSandboxTimes()
	times.Wake = 20 * time.Second
	times.Stopping = 20 * time.Millisecond
	rt.SetSandboxTimes(times)
	return rt
}

func boatAccount(t *testing.T, rt *harness.Runtime, name string) protocol.SandboxAccount {
	t.Helper()
	var acc protocol.SandboxAccount
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
		Provider: "boat", Name: name, APIKey: "boat-secret-key",
	}, "", &acc)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create Boat account: %d", resp.StatusCode)
	}
	return acc
}

// A box made from the engine's template enrols with its daemon as it first boots, and connects
// again from what it enrolled as each time it boots after: once it slept at Boat, a command
// resumes it, and waits for its daemon, not for the connection it had before it slept.
func TestBoatSandboxBootsSleepsAndWakesWithItsDaemon(t *testing.T) {
	t.Run("A sandbox boots into its machine program", func(t *testing.T) {
		t.Run("Boat stops a sandbox itself", func(t *testing.T) {
			t.Run("A sandbox is woken before it is used", func(t *testing.T) {
				t.Run("Both ends give up on a quiet connection", func(t *testing.T) {

					fb := newFakeBoatServer(t)
					rt := boatRuntime(t, fb)
					// Long enough that a box that went to sleep connected still looks connected as it wakes.
					rt.SetMachineSilence(30 * time.Second)
					sim := newBoatBoxSim(t, fb)

					acc := boatAccount(t, rt, "boat-live")
					if base := rt.WaitSandboxTemplate(t, acc.ID, "base"); base.Status != "ready" {
						t.Fatalf("base template: %+v", base)
					}

					// Made from the account's base, as no template was chosen; it is up once its daemon is.
					var m protocol.Machine
					resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
						Agents:  protocol.AllAgents(),
						Account: acc.ID, Name: "dev", IdleTimeoutSeconds: 600, Wait: seconds(20),
					}, "", &m)
					if resp.StatusCode != http.StatusCreated || m.Sandbox == nil || m.Sandbox.ProviderSandboxID == nil {
						t.Fatalf("create Boat sandbox: %d %+v", resp.StatusCode, m)
					}
					provID := *m.Sandbox.ProviderSandboxID
					if !m.Online {
						t.Fatalf("expected the sandbox online once made, got %+v\nbox log:\n%s", m, sim.log(provID))
					}
					home := sim.home(provID)
					if _, err := os.Stat(filepath.Join(home, ".acentric-provision.json")); !os.IsNotExist(err) {
						t.Fatalf("expected the provision file removed once enrolled, got %v", err)
					}
					if _, err := os.Stat(filepath.Join(home, ".acentric-machine", "identity.json")); err != nil {
						t.Fatalf("expected the daemon's identity in ~/.acentric-machine: %v", err)
					}
					runOn(t, rt, m.ID, "echo first")

					// A daemon that is there keeps its connection, silent as its commands may be.
					rt.SetMachineSilence(time.Second)
					firstConn, _ := rt.MachineConnectedSince(m.ID)
					time.Sleep(2500 * time.Millisecond)
					if conn, ok := rt.MachineConnectedSince(m.ID); !ok || !conn.Equal(firstConn) {
						t.Fatalf("expected the daemon's connection kept by its pings, connected=%v since %v (first %v)", ok, conn, firstConn)
					}
					rt.SetMachineSilence(30 * time.Second)

					// A box whose idle time is close to running out, and that is up, has it put off at Boat
					// before a command, and is not resumed.
					rt.Advance(590 * time.Second)
					fb.mu.Lock()
					keeps := len(fb.patchTTLs[provID])
					fb.mu.Unlock()
					runOn(t, rt, m.ID, "echo still-up")
					fb.mu.Lock()
					resumes, keepsAfter := fb.resumeCalls[provID], len(fb.patchTTLs[provID])
					fb.mu.Unlock()
					if resumes != 0 || keepsAfter != keeps+1 {
						t.Fatalf("expected the idle time put off and no resume, got resumes=%d PATCHes %d -> %d", resumes, keeps, keepsAfter)
					}

					// Boat's timer runs out and it archives the box: the engine is not told, and the connection
					// it had looks live for a while.
					rt.Advance(601 * time.Second)
					fb.mu.Lock()
					fb.sandboxes[provID].State = "archived"
					fb.mu.Unlock()
					sim.archive(provID)

					began := time.Now()
					res := runOn(t, rt, m.ID, "echo woke")
					if !strings.Contains(res.Tail, "woke") {
						t.Fatalf("expected the command to run once the box woke, got %+v", res)
					}
					// Not held up by the connection it had before it slept, which answers nothing.
					if took := time.Since(began); took > 4*time.Second {
						t.Fatalf("expected the wake not to wait on the old connection, took %s", took)
					}
					time.Sleep(200 * time.Millisecond)
					waitMachineOnline(t, rt, m.ID, true, 0)
					fb.mu.Lock()
					resumes = fb.resumeCalls[provID]
					fb.mu.Unlock()
					if resumes != 1 || sim.bootCount(provID) != 2 {
						t.Fatalf("expected one resume and a second boot, got resumes=%d boots=%d\nbox log:\n%s", resumes, sim.bootCount(provID), sim.log(provID))
					}

					// A box that stops answering while connected is found out by its silence...
					rt.SetMachineSilence(time.Second)
					sim.signal(provID, syscall.SIGSTOP)
					waitMachineOnline(t, rt, m.ID, false, 10*time.Second)
					// ...and its daemon connects again once it can.
					sim.signal(provID, syscall.SIGCONT)
					waitMachineOnline(t, rt, m.ID, true, 10*time.Second)
					runOn(t, rt, m.ID, "echo again")

					// An engine the daemon hears nothing from, its connection open, is found out by the
					// daemon, which connects again: before the engine would notice the silence itself.
					rt.SetMachineSilence(30 * time.Second)
					cutConn, _ := rt.MachineConnectedSince(m.ID)
					sim.cutNetwork(provID)
					deadline := time.Now().Add(10 * time.Second)
					for {
						if conn, ok := rt.MachineConnectedSince(m.ID); ok && conn.After(cutConn) {
							break
						}
						if time.Now().After(deadline) {
							t.Fatalf("expected the daemon to connect again once the engine went silent\nbox log:\n%s", sim.log(provID))
						}
						time.Sleep(20 * time.Millisecond)
					}
					runOn(t, rt, m.ID, "echo reconnected")

					// Put to sleep by the engine, and woken by a command. The stop does not wait on the box,
					// gone as Boat archives it, to answer.
					rt.SetMachineSilence(30 * time.Second)
					began = time.Now()
					resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+m.ID+"/stop", nil, "", &m)
					if resp.StatusCode != http.StatusOK || m.Online || m.Sandbox.State != protocol.SandboxStopped {
						t.Fatalf("stop: %d %+v", resp.StatusCode, m)
					}
					if took := time.Since(began); took > 3*time.Second {
						t.Fatalf("expected the stop not to wait on the box, took %s", took)
					}
					// Boat is still archiving it as the command comes: it is asked again until it resumes.
					fb.mu.Lock()
					fb.stoppingOnce = true
					fb.mu.Unlock()
					runOn(t, rt, m.ID, "echo after-stop")
					fb.mu.Lock()
					resumes = fb.resumeCalls[provID]
					fb.mu.Unlock()
					if resumes != 3 || sim.bootCount(provID) != 3 {
						t.Fatalf("expected the resume asked again and a third boot, got resumes=%d boots=%d", resumes, sim.bootCount(provID))
					}

					resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/machines/"+m.ID, nil, "", nil)
					if resp.StatusCode != http.StatusNoContent {
						t.Fatalf("delete: %d", resp.StatusCode)
					}
				})
			})
		})
	})
}

// A template is built after the call that asks for it. One deleted while it builds has its
// build stopped, and what the build made at Boat deleted; a sandbox cannot be made from a
// template still being built.
func TestBoatTemplateBuildsInTheBackgroundAndStopsWhenDeleted(t *testing.T) {
	t.Run("Templates are built after the call that asks", func(t *testing.T) {

		fb := newFakeBoatServer(t)
		rt := boatRuntime(t, fb)
		acc := boatAccount(t, rt, "boat-build")
		rt.WaitSandboxTemplate(t, acc.ID, "base")

		fb.mu.Lock()
		fb.scriptPolls = 1 << 30
		fb.mu.Unlock()
		var tpl protocol.SandboxTemplate
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/"+acc.ID+"/templates", protocol.CreateSandboxTemplateRequest{
			Name: "slow", Script: "sleep 3600",
		}, "", &tpl)
		if resp.StatusCode != http.StatusAccepted || tpl.Status != "building" {
			t.Fatalf("expected the template answered while it builds, got %d %+v", resp.StatusCode, tpl)
		}
		resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/"+acc.ID+"/templates", protocol.CreateSandboxTemplateRequest{
			Name: "slow", Script: "true",
		}, "", nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("expected a second template of the same name refused, got %d", resp.StatusCode)
		}
		var errEnv protocol.ErrorEnvelope
		resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
			Agents:  protocol.AllAgents(),
			Account: acc.ID, Name: "from-slow", Template: "slow",
		}, "", &errEnv)
		if resp.StatusCode != http.StatusConflict || !strings.Contains(errEnv.Error.Message, "still being built") {
			t.Fatalf("expected a sandbox from a template being built refused, got %d %+v", resp.StatusCode, errEnv)
		}
		resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts/"+acc.ID+"/templates/slow/rebuild", nil, "", nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("expected a rebuild of a template being built refused, got %d", resp.StatusCode)
		}

		resp = rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/sandbox-accounts/"+acc.ID+"/templates/slow", nil, "", nil)
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("delete a template being built: %d", resp.StatusCode)
		}
		resp = rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/sandbox-accounts/"+acc.ID+"/templates/slow", nil, "", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected the template gone, got %d", resp.StatusCode)
		}
		fb.mu.Lock()
		var left []string
		for id, box := range fb.sandboxes {
			if box.NoEnv {
				left = append(left, id)
			}
		}
		fb.mu.Unlock()
		if len(left) != 0 {
			t.Fatalf("expected the builder deleted with its template, left %v", left)
		}
	})
}

// Builds under way when the server stopped have failed as it starts again, and what they made
// at Boat is deleted. A sandbox made with no template waits for the account's base: one that
// failed is built again.
func TestBoatBuildsLeftByAStoppedServerFailAndTheBaseIsBuiltAgain(t *testing.T) {
	t.Run("Templates are built after the call that asks", func(t *testing.T) {
		t.Run("A sandbox made without a template is made from its account's base", func(t *testing.T) {

			fb := newFakeBoatServer(t)
			fb.snapSavePolls = 1 << 30
			dbPath := filepath.Join(t.TempDir(), "engine.db")
			blobDir := t.TempDir()
			rt1 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, BlobDir: blobDir, BoatURL: fb.URL()})
			rt1.SetupOwner(t, "owner@example.com", "strong-password-1")
			rt1.BundleMachineBinary("linux", "amd64", []byte("ELF"))
			times := harness.DefaultSandboxTimes()
			times.TemplateOutput = time.Hour
			rt1.SetSandboxTimes(times)
			acc := boatAccount(t, rt1, "boat-crash")

			var errEnv protocol.ErrorEnvelope
			resp := rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
				Agents:  protocol.AllAgents(),
				Account: acc.ID, Name: "early",
			}, "", &errEnv)
			if resp.StatusCode != http.StatusConflict || !strings.Contains(errEnv.Error.Message, "being built") {
				t.Fatalf("expected a sandbox refused while its base builds, got %d %+v", resp.StatusCode, errEnv)
			}
			// Its builder is up at Boat.
			deadline := time.Now().Add(10 * time.Second)
			for {
				fb.mu.Lock()
				builders := 0
				for _, box := range fb.sandboxes {
					if box.NoEnv {
						builders++
					}
				}
				fb.mu.Unlock()
				if builders == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("expected a builder at Boat, got %d", builders)
				}
				time.Sleep(10 * time.Millisecond)
			}

			// What the build printed so far is written; nothing more is until the test is over, as
			// of a server that stopped.
			waitFor(t, "the build's output to be written", func() bool {
				var tpl protocol.SandboxTemplate
				rt1.DoJSON(t, rt1.Client, http.MethodGet, "/v1/sandbox-accounts/"+acc.ID+"/templates/base", nil, "", &tpl)
				return tpl.Output != ""
			})

			// The server starts again on the same data, as the one before it stopped mid-build.
			rt2 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, BlobDir: blobDir, BoatURL: fb.URL()})
			rt2.BundleMachineBinary("linux", "amd64", []byte("ELF"))
			if resp := rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
				Email: "owner@example.com", Password: "strong-password-1",
			}, "", nil); resp.StatusCode != http.StatusOK {
				t.Fatalf("sign in on the restarted server: %d", resp.StatusCode)
			}
			rt2.RecoverSandboxes(t)

			var tpl protocol.SandboxTemplate
			rt2.DoJSON(t, rt2.Client, http.MethodGet, "/v1/sandbox-accounts/"+acc.ID+"/templates/base", nil, "", &tpl)
			if tpl.Status != "failed" || tpl.Error == nil || !strings.Contains(*tpl.Error, "server stopped") {
				t.Fatalf("expected the unfinished base failed, got %+v", tpl)
			}
			fb.mu.Lock()
			for id, box := range fb.sandboxes {
				if box.NoEnv && box.Labels["acentric.template"] == tpl.ID {
					fb.mu.Unlock()
					t.Fatalf("expected the builder %s of the unfinished build deleted", id)
				}
			}
			fb.snapSavePolls = 1
			fb.mu.Unlock()

			// A sandbox asked for now has its base built again, and is made once it is ready.
			resp = rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
				Agents:  protocol.AllAgents(),
				Account: acc.ID, Name: "later",
			}, "", &errEnv)
			if resp.StatusCode != http.StatusConflict {
				t.Fatalf("expected the base built again first, got %d %+v", resp.StatusCode, errEnv)
			}
			if base := rt2.WaitSandboxTemplate(t, acc.ID, "base"); base.Status != "ready" || base.ID == tpl.ID {
				t.Fatalf("expected a new base ready, got %+v", base)
			}
			var m protocol.Machine
			resp = rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
				Agents:  protocol.AllAgents(),
				Account: acc.ID, Name: "later",
			}, "", &m)
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("expected the sandbox made from the new base, got %d", resp.StatusCode)
			}
		})
	})
}

// A sandbox removed while Boat is making it is deleted at Boat, found by its label, as is one
// whose create Boat made but never answered.
func TestBoatSandboxRemovedWhileBeingMadeIsDeletedAtBoat(t *testing.T) {
	t.Run("What the engine made at a provider is found by its label", func(t *testing.T) {
		t.Run("A sandbox removed while it was being made is deleted at the provider", func(t *testing.T) {
			t.Run("Sandboxes are found by label a page at a time", func(t *testing.T) {

				fb := newFakeBoatServer(t)
				rt := boatRuntime(t, fb)
				acc := boatAccount(t, rt, "boat-race")
				rt.WaitSandboxTemplate(t, acc.ID, "base")

				gate := make(chan struct{})
				fb.mu.Lock()
				fb.createGate = gate
				fb.mu.Unlock()
				created := make(chan int, 1)
				go func() {
					resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
						Agents:  protocol.AllAgents(),
						Account: acc.ID, Name: "racy",
					}, "", nil)
					created <- resp.StatusCode
				}()
				// Boat has made it, and not answered yet.
				var boxID string
				deadline := time.Now().Add(10 * time.Second)
				for boxID == "" {
					fb.mu.Lock()
					for id, box := range fb.sandboxes {
						if !box.NoEnv {
							boxID = id
						}
					}
					fb.mu.Unlock()
					if time.Now().After(deadline) {
						t.Fatal("expected Boat asked to make the sandbox")
					}
					time.Sleep(5 * time.Millisecond)
				}
				resp := rt.DoJSON(t, rt.Client, http.MethodDelete, "/v1/machines/racy", nil, "", nil)
				if resp.StatusCode != http.StatusNoContent {
					t.Fatalf("delete a sandbox being made: %d", resp.StatusCode)
				}
				fb.mu.Lock()
				_, still := fb.sandboxes[boxID]
				fb.mu.Unlock()
				if still {
					t.Fatalf("expected the box %s found by its label and deleted", boxID)
				}
				close(gate)
				if status := <-created; status != http.StatusNotFound {
					t.Fatalf("expected the create answered with the sandbox gone, got %d", status)
				}
				fb.mu.Lock()
				fb.createGate = nil
				remaining := 0
				for _, box := range fb.sandboxes {
					if !box.NoEnv {
						remaining++
					}
				}
				fb.mu.Unlock()
				if remaining != 0 {
					t.Fatalf("expected nothing left at Boat, got %d boxes", remaining)
				}
			})
		})
	})
}

// The start-up the engine puts in a template is what deploy/sandbox holds, and the check its
// install ends with refuses a disk that has enrolled already.
func TestBoatTemplateStartupScripts(t *testing.T) {
	t.Run("A sandbox boots into its machine program", func(t *testing.T) {

		for file, want := range map[string]string{
			"../../deploy/sandbox/boot":                     harness.BoatBootScript,
			"../../deploy/sandbox/acentric-machine.service": harness.BoatSystemdUnit,
		} {
			got, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("read %s: %v", file, err)
			}
			if string(got) != want {
				t.Fatalf("%s differs from what the engine installs:\n%s\nwant:\n%s", file, got, want)
			}
		}

		bin := harness.MachineBinaryPath(t)
		check := func(home string) (string, error) {
			cmd := exec.Command("sh", "-c", harness.BoatInstallCheckScript)
			cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+filepath.Dir(bin)+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			return string(out), err
		}
		clean := t.TempDir()
		if err := os.WriteFile(filepath.Join(clean, ".acentric-provision.json"), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := check(clean); err != nil || !strings.Contains(out, "acentric-machine") {
			t.Fatalf("expected a clean disk to pass the check, got %v: %s", err, out)
		}
		if _, err := os.Stat(filepath.Join(clean, ".acentric-provision.json")); !os.IsNotExist(err) {
			t.Fatalf("expected the check to remove a provision file, got %v", err)
		}
		enrolled := t.TempDir()
		if err := os.Mkdir(filepath.Join(enrolled, ".acentric-machine"), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := check(enrolled); err == nil {
			t.Fatalf("expected a disk that has enrolled refused, got: %s", out)
		}

		// The boot script waits for something to enrol with, and enrols from the provision file.
		home, err := os.MkdirTemp("", "boat-home-*")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(home)
		prov, _ := json.Marshal(map[string]string{"serverUrl": "http://127.0.0.1:1", "machineId": "mch_x", "token": "tok"})
		if err := os.WriteFile(filepath.Join(home, ".acentric-provision.json"), prov, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", harness.BoatBootScript)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+filepath.Dir(bin)+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		// Nothing answers at that engine: the enrolment fails, and the service is started again.
		if err == nil {
			t.Fatalf("expected the boot to fail when it cannot enrol, got: %s", out)
		}
	})
}

// A sandbox the engine puts to sleep is never stopped while a command runs on it, however long
// the command takes; its idle time counts from when the command ends.
func TestEngineIdleSandboxIsNotStoppedWhileACommandRuns(t *testing.T) {
	t.Run("A sandbox sleeps once it is idle", func(t *testing.T) {

		rt := harness.Start(t)
		rt.SetupOwner(t, "owner@example.com", "strong-password-1")
		rt.EnableAutoSandboxDaemons(t)
		rt.HandOutLinuxProgram()
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandbox-accounts", protocol.CreateSandboxAccountRequest{
			Provider: "fake-cloud", Name: "idle-acct", APIKey: "sb-valid-key",
		}, "", nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create account: %d", resp.StatusCode)
		}
		rt.WaitSandboxTemplate(t, "idle-acct", "base")
		var m protocol.Machine
		resp = rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sandboxes", protocol.CreateSandboxRequest{
			Agents:  protocol.AllAgents(),
			Account: "idle-acct", Name: "busy", IdleTimeoutSeconds: 600, Wait: seconds(10),
		}, "", &m)
		if resp.StatusCode != http.StatusCreated || !m.Online {
			t.Fatalf("create sandbox: %d %+v", resp.StatusCode, m)
		}

		done := make(chan protocol.MachineCommand, 1)
		go func() {
			var res protocol.MachineCommand
			rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/busy/commands", protocol.RunMachineCommandRequest{
				Command: "sleep 1; echo finished",
			}, "", &res)
			done <- res
		}()
		time.Sleep(300 * time.Millisecond)
		rt.Advance(700 * time.Second)
		rt.SweepIdleSandboxes(t)
		if _, stops, _ := rt.FakeSandboxStats(); stops != 0 {
			t.Fatalf("expected no stop while a command runs, got %d", stops)
		}
		res := <-done
		if !strings.Contains(res.Tail, "finished") {
			t.Fatalf("expected the command to finish, got %+v", res)
		}
		// Idle from when it ended: not yet, then once its idle time has run out.
		rt.SweepIdleSandboxes(t)
		if _, stops, _ := rt.FakeSandboxStats(); stops != 0 {
			t.Fatalf("expected no stop right after the command ended, got %d", stops)
		}
		rt.Advance(601 * time.Second)
		rt.SweepIdleSandboxes(t)
		if _, stops, _ := rt.FakeSandboxStats(); stops != 1 {
			t.Fatalf("expected the sandbox stopped once idle, got %d stops", stops)
		}
	})
}

// A rebuild cut off by a stopped server leaves its template as it was, and what it was saving
// at Boat is deleted as the server starts again; the next rebuild replaces the snapshot.
func TestBoatRebuildLeftByAStoppedServerKeepsTheTemplate(t *testing.T) {
	t.Run("Templates are built after the call that asks", func(t *testing.T) {

		fb := newFakeBoatServer(t)
		dbPath := filepath.Join(t.TempDir(), "engine.db")
		blobDir := t.TempDir()
		rt1 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, BlobDir: blobDir, BoatURL: fb.URL()})
		rt1.SetupOwner(t, "owner@example.com", "strong-password-1")
		rt1.BundleMachineBinary("linux", "amd64", []byte("ELF"))
		acc := boatAccount(t, rt1, "boat-rebuild")
		rt1.WaitSandboxTemplate(t, acc.ID, "base")
		rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/sandbox-accounts/"+acc.ID+"/templates", protocol.CreateSandboxTemplateRequest{
			Name: "dev", Script: "echo setup",
		}, "", nil)
		before := rt1.WaitSandboxTemplate(t, acc.ID, "dev")
		if before.Status != "ready" || before.ProviderTemplateID == nil {
			t.Fatalf("template: %+v", before)
		}
		snapshots := func() []string {
			fb.mu.Lock()
			defer fb.mu.Unlock()
			var names []string
			for name := range fb.snapshots {
				if strings.HasPrefix(name, *before.ProviderTemplateID) {
					names = append(names, name)
				}
			}
			sort.Strings(names)
			return names
		}

		// The rebuild is saving its snapshot as the server stops.
		fb.mu.Lock()
		fb.snapSavePolls = 1 << 30
		fb.mu.Unlock()
		resp := rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/sandbox-accounts/"+acc.ID+"/templates/dev/rebuild", nil, "", nil)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("rebuild: %d", resp.StatusCode)
		}
		deadline := time.Now().Add(10 * time.Second)
		for len(snapshots()) < 2 {
			if time.Now().After(deadline) {
				t.Fatalf("expected the rebuild saving a second snapshot, got %v", snapshots())
			}
			time.Sleep(10 * time.Millisecond)
		}

		rt2 := harness.StartWithOptions(t, harness.RuntimeOptions{DBPath: dbPath, BlobDir: blobDir, BoatURL: fb.URL()})
		rt2.BundleMachineBinary("linux", "amd64", []byte("ELF"))
		if resp := rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{
			Email: "owner@example.com", Password: "strong-password-1",
		}, "", nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("sign in on the restarted server: %d", resp.StatusCode)
		}
		rt2.RecoverSandboxes(t)
		if got := snapshots(); len(got) != 1 || got[0] != *before.ProviderTemplateID {
			t.Fatalf("expected only the snapshot in use left at Boat, got %v", got)
		}
		// What the first server was doing ends before anything else is asked of Boat.
		rt1.StopSandboxBuilds()

		var kept protocol.SandboxTemplate
		rt2.DoJSON(t, rt2.Client, http.MethodGet, "/v1/sandbox-accounts/"+acc.ID+"/templates/dev", nil, "", &kept)
		if kept.Status != "ready" || kept.ProviderTemplateID == nil || *kept.ProviderTemplateID != *before.ProviderTemplateID || kept.Error == nil {
			t.Fatalf("expected the template kept as it was, with why, got %+v", kept)
		}

		// Rebuilt again, it replaces its snapshot, and the one it had goes.
		fb.mu.Lock()
		fb.snapSavePolls = 1
		fb.mu.Unlock()
		resp = rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sandbox-accounts/"+acc.ID+"/templates/dev/rebuild", nil, "", nil)
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("rebuild again: %d", resp.StatusCode)
		}
		after := rt2.WaitSandboxTemplate(t, acc.ID, "dev")
		if after.Status != "ready" || after.ProviderTemplateID == nil || *after.ProviderTemplateID == *before.ProviderTemplateID {
			t.Fatalf("expected a new snapshot, got %+v", after)
		}
		if got := snapshots(); len(got) != 1 || got[0] != *after.ProviderTemplateID {
			t.Fatalf("expected only the new snapshot left at Boat, got %v", got)
		}
	})
}
