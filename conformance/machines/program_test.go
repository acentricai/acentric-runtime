package machines_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// What the machine program does that no route says.
func TestMachineProgram(t *testing.T) {
	t.Run("It keeps everything in one folder", func(t *testing.T) {
		w := start(t)
		m := w.machine(t, "box")
		dir := t.TempDir()
		w.rt.StartLoopbackDaemonAs(t, harness.DaemonSetup{StateDir: dir, MachineID: m.Machine.ID, Token: m.Token})
		c := w.runCommand(t, "box", "echo kept")
		for _, name := range []string{"identity.json", "daemon.lock", filepath.Join("bin", "show"), filepath.Join("bin", "tools"), filepath.Join("tasks", protocol.DaemonOwnActor, c.ID, "output.log")} {
			if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
				t.Errorf("%s is not in its folder: %v", name, err)
			}
		}
		// One program runs on a folder.
		if err := w.rt.TryStartDuplicateDaemon(dir); err == nil {
			t.Fatal("a second program ran on the folder")
		}
	})

	t.Run("It enrols once, with a token", func(t *testing.T) {
		w := start(t)
		m := w.machine(t, "box")
		home := t.TempDir()
		// From a provision file, removed once it has enrolled.
		file := filepath.Join(home, ".acentric-provision.json")
		raw, _ := json.Marshal(map[string]string{"serverUrl": w.rt.BaseURL, "machineId": m.Machine.ID, "token": m.Token})
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		out, err := machineProgram(t, dir, "provision", file)
		if err != nil || !strings.Contains(out, "enrolled as "+m.Machine.ID) {
			t.Fatalf("provision: %v %s", err, out)
		}
		if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the provision file is kept: %v", err)
		}
		if got := w.get(t, "box"); !got.Enrolled {
			t.Fatalf("not enrolled: %+v", got)
		}
		// From then on it proves it is the machine with its key: it connects with no token.
		d := w.rt.StartLoopbackDaemonInDir(t, dir, nil)
		waitFor(t, "it to connect", func() bool { return w.get(t, "box").Online })
		d.Stop()
		// The token enrols no other.
		key, _ := publicKey(t)
		wantError(t, w.as(t, "", http.MethodPost, "/v1/machines/box/enrol", map[string]any{"token": m.Token, "publicKey": key}), http.StatusUnauthorized, protocol.ErrUnauthorized)
	})

	t.Run("Its command line", func(t *testing.T) {
		w := start(t)
		dir := t.TempDir()
		for _, args := range [][]string{{"version"}, {"--version"}} {
			if out, err := machineProgram(t, dir, args...); err != nil || !strings.Contains(out, protocol.Version) {
				t.Errorf("%v: %v %q", args, err, out)
			}
		}
		out, err := machineProgram(t, dir, "print-environment")
		var env map[string]string
		if err != nil || json.Unmarshal([]byte(strings.TrimSpace(out)), &env) != nil || env["HOME"] == "" {
			t.Errorf("print-environment: %v %q", err, out)
		}
		var exit *exec.ExitError
		if _, err := machineProgram(t, dir, "no-such-command"); !errors.As(err, &exit) || exit.ExitCode() != 2 {
			t.Errorf("an unknown command: %v", err)
		}
		m := w.machine(t, "box")
		if out, err := machineProgram(t, dir, "enrol", "--server", w.rt.BaseURL, "--id", m.Machine.ID, "--token", m.Token); err != nil || !strings.Contains(out, "enrolled as") {
			t.Fatalf("enrol: %v %s", err, out)
		}
		if got := w.get(t, "box"); !got.Enrolled {
			t.Fatalf("not enrolled: %+v", got)
		}
	})

	t.Run("It connects out, and proves it is the machine", func(t *testing.T) {
		w := start(t)
		m, _ := w.online(t, "box")
		got := w.get(t, "box")
		host, _ := os.Hostname()
		if got.OS == nil || *got.OS != harnessOS() || got.Arch == nil || got.Hostname == nil || *got.Hostname != host || got.Version == nil || *got.Version != protocol.Version || got.Home == nil {
			t.Fatalf("what it is: %+v", got)
		}
		// A connection that ends is made again.
		before, _ := w.rt.MachineConnectedSince(m.Machine.ID)
		w.rt.DropMachineConnection(m.Machine.ID)
		waitFor(t, "it to connect again", func() bool {
			since, ok := w.rt.MachineConnectedSince(m.Machine.ID)
			return ok && since.After(before)
		})
		if c := w.runCommand(t, "box", "echo again"); c.Status != "exited" {
			t.Fatalf("on the new connection: %+v", c)
		}
	})

	t.Run("The program looks at each command every 100 ms", func(t *testing.T) {
		w := start(t)
		w.online(t, "box")
		// One past its timeout is stopped.
		a := w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "sleep 30", "timeout": 1, "wait": 20})
		var c protocol.MachineCommand
		a.into(t, &c)
		if c.Status != "stopped" || c.StoppedBy != "timeout" {
			t.Fatalf("past its timeout: %s", a.body)
		}
		// A stop ends its whole group.
		w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "sleep 60 & sleep 60 & wait", "wait": 0}).into(t, &c)
		waitFor(t, "it to run", func() bool {
			w.call(t, http.MethodGet, "/v1/machines/box/commands/"+c.ID, nil).into(t, &c)
			return c.Status == "running"
		})
		began := time.Now()
		w.call(t, http.MethodPost, "/v1/machines/box/commands/"+c.ID+"/stop", nil).into(t, &c)
		if c.Status != "stopped" || time.Since(began) > 10*time.Second {
			t.Fatalf("stopped with its group: %+v after %s", c, time.Since(began))
		}
	})

	t.Run("What is said on it", func(t *testing.T) {
		w := start(t)
		w.online(t, "box")
		// exec, exec_started, ended and ack; file_write and file_read; stop_cmd.
		if c := w.runCommand(t, "box", "echo said"); c.Status != "exited" || !strings.Contains(c.Tail, "said") {
			t.Fatalf("exec: %+v", c)
		}
		var res protocol.MachineFileWriteResponse
		resp := w.rt.PutRaw(t, w.rt.Client, "/v1/machines/box/files?path=said.txt", []byte("said"), "", &res)
		if resp.StatusCode != http.StatusOK || res.Size != 4 {
			t.Fatalf("file_write: %d %+v", resp.StatusCode, res)
		}
		if resp, body := w.rt.GetRaw(t, w.rt.Client, "/v1/machines/box/files?path=said.txt", ""); resp.StatusCode != http.StatusOK || string(body) != "said" {
			t.Fatalf("file_read: %d %q", resp.StatusCode, body)
		}
		a := w.call(t, http.MethodPost, "/v1/machines/box/commands", map[string]any{"command": "sleep 60", "wait": 0})
		var c protocol.MachineCommand
		a.into(t, &c)
		w.call(t, http.MethodPost, "/v1/machines/box/commands/"+c.ID+"/stop", nil).into(t, &c)
		if c.Status != "stopped" {
			t.Fatalf("stop_cmd: %+v", c)
		}
	})
}

// What the engine does with machines that no route says.
func TestEngine(t *testing.T) {
	t.Run("A machine is online while its machine program is connected", func(t *testing.T) {
		w := withSandboxes(t)
		m := w.machine(t, "box")
		if got := w.get(t, "box"); got.Online || got.LastSeenAt != nil {
			t.Fatalf("offline before it connects: %+v", got)
		}
		d := w.rt.StartLoopbackDaemon(t, m.Machine.ID, m.Token)
		if got := w.get(t, "box"); !got.Online || got.OS == nil || got.Home == nil || got.LastSeenAt == nil {
			t.Fatalf("online, with what it said: %+v", got)
		}
		// A newer connection takes the place of the one it had, and leaves it online.
		d.Stop()
		waitFor(t, "it to go offline", func() bool { return !w.get(t, "box").Online })
		w.rt.StartLoopbackDaemonInDir(t, d.StateDir, nil)
		if !w.get(t, "box").Online {
			t.Fatal("offline after it connected again")
		}
		// A sandbox that connects is running.
		w.account(t, "cloud")
		if sb := w.sandbox(t, "cloud", "sb"); sb.Sandbox.State != protocol.SandboxRunning {
			t.Fatalf("a connected sandbox: %+v", sb.Sandbox)
		}
	})

	t.Run("A sandbox is woken before it is used", func(t *testing.T) {
		w := withSandboxes(t)
		w.account(t, "cloud")
		w.sandbox(t, "cloud", "sb")
		want(t, w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusOK)
		// Two commands that ask together share the one start.
		before, _, _ := w.rt.FakeSandboxStats()
		done := make(chan protocol.MachineCommand, 3)
		for range 3 {
			go func() {
				var c protocol.MachineCommand
				w.call(t, http.MethodPost, "/v1/machines/sb/commands", map[string]any{"command": "echo woken", "wait": 20}).into(t, &c)
				done <- c
			}()
		}
		for range 3 {
			if c := <-done; c.Status != "exited" || !strings.Contains(c.Tail, "woken") {
				t.Fatalf("run on the woken sandbox: %+v", c)
			}
		}
		if after, _, _ := w.rt.FakeSandboxStats(); after-before != 1 {
			t.Fatalf("started %d times for three commands", after-before)
		}
		// A file read wakes it as well.
		want(t, w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusOK)
		if resp, _ := w.rt.GetRaw(t, w.rt.Client, "/v1/machines/sb/files?path=/etc/hostname", ""); resp.StatusCode == http.StatusConflict {
			t.Fatal("a file read on a sleeping sandbox was refused")
		}
		// One its provider no longer has is refused, and gone.
		sb := w.get(t, "sb")
		want(t, w.call(t, http.MethodPost, "/v1/machines/sb/stop", nil), http.StatusOK)
		w.rt.LoseFakeSandbox(sb.ID)
		wantError(t, w.call(t, http.MethodPost, "/v1/machines/sb/commands", map[string]any{"command": "true"}), http.StatusConflict, protocol.ErrMachineOffline)
		if got := w.get(t, "sb"); got.Sandbox.State != protocol.SandboxGone {
			t.Fatalf("gone: %+v", got.Sandbox)
		}
	})

	t.Run("A sandbox sleeps once it is idle", func(t *testing.T) {
		w := withSandboxes(t)
		w.account(t, "cloud")
		a := w.call(t, http.MethodPost, "/v1/sandboxes", map[string]any{"account": "cloud", "name": "sb", "idleTimeoutSeconds": 600, "wait": 10})
		want(t, a, http.StatusCreated)
		w.runCommand(t, "sb", "true")
		// The engine stops a sandbox of a provider whose idle is the engine's, once its idle
		// time has run out since a command last ended.
		w.rt.Advance(599 * time.Second)
		w.rt.SweepIdleSandboxes(t)
		if !w.get(t, "sb").Online {
			t.Fatal("stopped before its idle time ran out")
		}
		w.rt.Advance(2 * time.Second)
		w.rt.SweepIdleSandboxes(t)
		if got := w.get(t, "sb"); got.Online || got.Sandbox.State != protocol.SandboxStopped {
			t.Fatalf("asleep, its disk kept: %+v", got.Sandbox)
		}
	})

	t.Run("A size is checked before the provider is asked", func(t *testing.T) {
		w := withSandboxes(t)
		w.account(t, "cloud")
		a := w.call(t, http.MethodPost, "/v1/sandboxes", map[string]any{"account": "cloud", "name": "big", "size": "large", "wait": 10})
		want(t, a, http.StatusCreated)
		var m protocol.Machine
		a.into(t, &m)
		if m.Sandbox.Size != "large" {
			t.Fatalf("the size it asked for: %+v", m.Sandbox)
		}
	})
}

// machineProgram runs the built machine program with its folder dir, and answers what it printed.
func machineProgram(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(harness.MachineBinaryPath(t), args...)
	cmd.Env = append(os.Environ(), "ACENTRIC_MACHINE_DIR="+dir, "ACENTRIC_MACHINE_SHELL=none")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func harnessOS() string {
	goos, _ := harness.HostPlatform()
	return goos
}
