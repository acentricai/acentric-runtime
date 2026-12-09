package machines_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// enrolledMachine makes a connected machine and gives its ID and one-time token.
func enrolledMachine(t *testing.T, rt *harness.Runtime, name string) (string, string) {
	t.Helper()
	var created protocol.MachineTokenResponse
	if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines", protocol.CreateMachineRequest{Name: name, Agents: protocol.AllAgents()}, "", &created); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create machine %s: %d", name, resp.StatusCode)
	}
	return created.Machine.ID, created.Token
}

func directCommand(t *testing.T, rt *harness.Runtime, machineID, id string) protocol.MachineCommand {
	t.Helper()
	var got protocol.MachineCommand
	if resp := rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/"+machineID+"/commands/"+id, nil, "", &got); resp.StatusCode != http.StatusOK {
		t.Fatalf("get command %s: %d", id, resp.StatusCode)
	}
	return got
}

// runningCommand starts a direct command and gives it back while it runs.
func runningCommand(t *testing.T, rt *harness.Runtime, machineID, command, cwd string) protocol.MachineCommand {
	t.Helper()
	var res protocol.MachineCommand
	wait := 1
	resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+machineID+"/commands", protocol.RunMachineCommandRequest{
		Command: command, Cwd: cwd, Timeout: 120, Wait: &wait,
	}, "", &res)
	if resp.StatusCode != http.StatusOK || res.Status != "running" || res.Timeout == nil || *res.Timeout != 120 {
		t.Fatalf("start %q: %d %+v", command, resp.StatusCode, res)
	}
	return res
}

func commandEnds(t *testing.T, rt *harness.Runtime, machineID, id string) protocol.MachineCommand {
	t.Helper()
	var got protocol.MachineCommand
	waitFor(t, "command "+id+" to end", func() bool {
		got = directCommand(t, rt, machineID, id)
		return got.Status != "running" && got.Status != "starting"
	})
	return got
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeLoginShell is a login shell whose files set up what a terminal has, and print a greeting.
func fakeLoginShell(t *testing.T) string {
	t.Helper()
	shell := filepath.Join(t.TempDir(), "loginshell")
	script := `#!/bin/sh
echo "welcome from the profile"
export FROM_PROFILE=profile-value
export PATH="/opt/from-profile/bin:$PATH"
export PAGER=less
export SHLVL=7
[ "$1" = "-ilc" ] || exit 9
exec /bin/sh -c "$2"
`
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return shell
}

func TestMachineCommandsOutliveTheDaemonAndItsConnection(t *testing.T) {

	rt := harness.Start(t)
	rt.SetupOwner(t, "owner@example.com", "strong-password-123")
	machineID, token := enrolledMachine(t, rt, "durable-box")

	stateDir := t.TempDir()
	home := t.TempDir()
	shell := fakeLoginShell(t)
	// A daemon runs until the test ends, whichever of its parts started it.
	outer := t
	start := func(token string) *harness.LoopbackDaemon {
		return rt.StartLoopbackDaemonAs(outer, harness.DaemonSetup{StateDir: stateDir, Home: home, Shell: shell, MachineID: machineID, Token: token})
	}
	ld := start(token)
	workDir := t.TempDir()

	t.Run("Each command runs in its user's environment", func(t *testing.T) {
		// Commands run in what the user's shell sets up, with what keeps them from waiting
		// on a person, and nothing the shell's files print.
		var envRes protocol.MachineCommand
		rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+machineID+"/commands", protocol.RunMachineCommandRequest{
			Command: `echo "FROM=$FROM_PROFILE PAGER=$PAGER GIT_PAGER=$GIT_PAGER GIT_EDITOR=$GIT_EDITOR PROMPT=$GIT_TERMINAL_PROMPT HOME=$HOME"; echo "PATH=$PATH"; echo "SHLVL=$SHLVL."`,
		}, "", &envRes)
		if envRes.Status != "exited" || envRes.Exit == nil || *envRes.Exit != 0 {
			t.Fatalf("environment command: %+v", envRes)
		}
		wantEnv := fmt.Sprintf("FROM=profile-value PAGER=cat GIT_PAGER=cat GIT_EDITOR=true PROMPT=0 HOME=%s", home)
		if !strings.Contains(envRes.Tail, wantEnv) {
			t.Fatalf("expected %q in %q", wantEnv, envRes.Tail)
		}
		if !strings.Contains(envRes.Tail, "PATH="+filepath.Join(stateDir, "bin")+":/opt/from-profile/bin:") {
			t.Fatalf("expected the daemon's programs, then the shell's PATH, got %q", envRes.Tail)
		}
		// What is the shell's own, of the moment it ran, is not kept.
		if strings.Contains(envRes.Tail, "SHLVL=7.") || strings.Contains(envRes.Tail, "SHLVL=8.") || strings.Contains(envRes.Tail, "SHLVL=9.") {
			t.Fatalf("the shell's SHLVL reached a command: %q", envRes.Tail)
		}
		if strings.Contains(envRes.Tail, "welcome from the profile") {
			t.Fatalf("what the shell's files print reached a command: %q", envRes.Tail)
		}
	})

	t.Run("Commands run on their own", func(t *testing.T) {
		// Output is on disk as it is made, and the command goes on with no daemon.
		first := runningCommand(t, rt, machineID, `echo first; while [ ! -f mark1 ]; do sleep 0.05; done; echo second; exit 3`, workDir)
		taskDir := filepath.Join(stateDir, "tasks", protocol.DaemonOwnActor, first.ID)
		if first.Log != filepath.Join(taskDir, "output.log") {
			t.Fatalf("expected the log in the command's folder, got %q", first.Log)
		}
		waitFor(t, "output while it runs", func() bool {
			b, _ := os.ReadFile(first.Log)
			now := directCommand(t, rt, machineID, first.ID)
			return strings.Contains(string(b), "first") && now.Status == "running" && now.Output != nil && strings.Contains(*now.Output, "first")
		})
		ld.Stop()
		waitMachineOnline(t, rt, machineID, false, 5*time.Second)
		touch(t, filepath.Join(workDir, "mark1"))
		waitFor(t, "the command to end with no daemon", func() bool {
			_, err := os.Stat(filepath.Join(taskDir, "status"))
			return err == nil
		})
		if got := directCommand(t, rt, machineID, first.ID); got.Status != "running" {
			t.Fatalf("expected it running while the machine is away, got %+v", got)
		}
		ld = start("")
		got := commandEnds(t, rt, machineID, first.ID)
		if got.Status != "exited" || got.Exit == nil || *got.Exit != 3 || !strings.Contains(got.Tail, "first\nsecond") {
			t.Fatalf("expected the ending kept while the daemon was down, got %+v", got)
		}
	})

	t.Run("Commands outlive the machine program, its connection and the engine", func(t *testing.T) {
		// A connection that drops loses nothing: the ending comes on the next one.
		second := runningCommand(t, rt, machineID, `while [ ! -f mark2 ]; do sleep 0.05; done; echo after-the-drop`, workDir)
		rt.DropMachineConnection(machineID)
		touch(t, filepath.Join(workDir, "mark2"))
		got := commandEnds(t, rt, machineID, second.ID)
		if got.Status != "exited" || got.Exit == nil || *got.Exit != 0 || !strings.Contains(got.Tail, "after-the-drop") {
			t.Fatalf("expected the ending after the connection dropped, got %+v", got)
		}
	})

	t.Run("The program looks at each command every 100 ms", func(t *testing.T) {
		// Killed from outside while no daemon watched: it is lost, not running for ever.
		third := runningCommand(t, rt, machineID, `sleep 60`, workDir)
		ld.Stop()
		raw, err := os.ReadFile(filepath.Join(stateDir, "tasks", protocol.DaemonOwnActor, third.ID, "pid"))
		if err != nil {
			t.Fatalf("read the command's pid: %v", err)
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		if pid <= 0 {
			t.Fatalf("bad pid %q", raw)
		}
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
			t.Fatalf("kill the command: %v", err)
		}
		ld = start("")
		if got := commandEnds(t, rt, machineID, third.ID); got.Status != "lost" {
			t.Fatalf("expected the command lost, got %+v", got)
		}
	})

	t.Run("Commands outlive the machine program, its connection and the engine", func(t *testing.T) {
		// One the machine no longer has at all, its folder removed while no daemon watched, is lost.
		gone := runningCommand(t, rt, machineID, `sleep 60`, workDir)
		ld.Stop()
		goneDir := filepath.Join(stateDir, "tasks", protocol.DaemonOwnActor, gone.ID)
		raw, err := os.ReadFile(filepath.Join(goneDir, "pid"))
		if err != nil {
			t.Fatalf("read the command's pid: %v", err)
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		if err := os.RemoveAll(goneDir); err != nil {
			t.Fatal(err)
		}
		ld = start("")
		if got := commandEnds(t, rt, machineID, gone.ID); got.Status != "lost" || !strings.Contains(got.Error, "no longer has it") {
			t.Fatalf("expected the command lost, got %+v", got)
		}
	})

	t.Run("A stop is kept until its machine connects", func(t *testing.T) {
		// A stop asked while the machine is away answers at once, and the machine stops it once it
		// is back.
		fourth := runningCommand(t, rt, machineID, `sleep 60`, workDir)
		ld.Stop()
		waitMachineOnline(t, rt, machineID, false, 5*time.Second)
		asked := time.Now()
		var stopped protocol.MachineCommand
		if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+machineID+"/commands/"+fourth.ID+"/stop", nil, "", &stopped); resp.StatusCode != http.StatusOK || stopped.Status != "running" {
			t.Fatalf("stop while away: %d %+v", resp.StatusCode, stopped)
		}
		if waited := time.Since(asked); waited > 3*time.Second {
			t.Fatalf("a stop while the machine is away waited %s", waited)
		}
		start("")
		if got := commandEnds(t, rt, machineID, fourth.ID); got.Status != "stopped" || got.StoppedBy != "stop" {
			t.Fatalf("expected the command stopped once the machine was back, got %+v", got)
		}
	})
}

func TestBashTaskOutlivesAnEngineRestart(t *testing.T) {
	t.Run("Commands outlive the machine program, its connection and the engine", func(t *testing.T) {

		dataDir := t.TempDir()
		opts := harness.RuntimeOptions{DBPath: filepath.Join(dataDir, "acentric.db"), BlobDir: filepath.Join(dataDir, "blobs")}
		def := protocol.AgentDefinition{
			Providers:    []protocol.AgentProviderDef{{ID: "fake"}},
			Machine:      true,
			Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "Use bash."},
			Inputs:       []protocol.AgentInputDef{{Type: "message", Schema: map[string]any{"type": "object"}}},
		}
		noTools := func(string, json.RawMessage, func(string) (string, bool, error), func(protocol.MachineFileRequest) (*protocol.MachineFilePart, error)) protocol.CallOutcome {
			return protocol.CallOutcome{OK: false, Error: &protocol.CallError{Name: "Error", Message: "no tools"}}
		}

		rt1 := harness.StartWithOptions(t, opts)
		rt1.SetupOwner(t, "owner@example.com", "strong-password-123")
		rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{Provider: "fake", Name: "fake-default", APIKey: "valid-key"}, "", nil)
		rt1.RegisterMachineBundle("// restart-agent", def, noTools)
		if resp := rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
			Agent: "restart-agent", Code: "// restart-agent", Manifest: protocol.DeploymentManifest{Protocol: protocol.BundleProtocolVersion},
		}, "", nil); resp.StatusCode != http.StatusCreated {
			t.Fatalf("deploy: %d", resp.StatusCode)
		}
		machineID, token := enrolledMachine(t, rt1, "restart-box")
		ld := rt1.StartLoopbackDaemon(t, machineID, token)
		workDir := t.TempDir()
		var act protocol.CreateActorResponse
		if resp := rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/agents/restart-agent/actors", protocol.CreateActorRequest{
			Model:   protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
			Machine: &protocol.CreateActorMachine{ID: machineID, Cwd: workDir},
		}, "", &act); resp.StatusCode != http.StatusCreated {
			t.Fatalf("create actor: %d", resp.StatusCode)
		}
		actorID := act.Actor.ID

		// A bash task left running in the background, and the turn ends.
		args, _ := json.Marshal(map[string]any{"command": `while [ ! -f done ]; do sleep 0.05; done; echo finished-after-restart`, "wait": 0})
		rt1.EnqueueFakeReply("fake", "", protocol.ToolCall{ID: "tc_1", Name: "bash", Arguments: args})
		rt1.EnqueueFakeReply("fake", "It runs in the background.")
		rt1.DoJSON(t, rt1.Client, http.MethodPost, "/v1/actors/"+actorID+"/inputs", protocol.SendInputRequest{
			Type: "message", Payload: json.RawMessage(`{"text":"start it"}`),
		}, "", nil)
		rt1.WaitActorIdle(t, actorID)
		var task protocol.TaskDetail
		rt1.GetJSON(t, "/v1/actors/"+actorID+"/tasks/b1", &task)
		if task.Status != protocol.TaskRunning {
			t.Fatalf("expected b1 running, got %+v", task)
		}

		// The engine restarts while the command runs, and the machine connects to it.
		waitFor(t, "b1 to be running on the machine", func() bool {
			_, err := os.Stat(filepath.Join(ld.StateDir, "tasks", actorID, "b1", "pid"))
			return err == nil
		})
		ld.Stop()
		rt2 := harness.StartWithOptions(t, opts)
		if resp := rt2.DoJSON(t, rt2.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{Email: "owner@example.com", Password: "strong-password-123"}, "", nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("sign in to the restarted engine: %d", resp.StatusCode)
		}
		rt2.RegisterMachineBundle("// restart-agent", def, noTools)
		identityPath := filepath.Join(ld.StateDir, "identity.json")
		var identity map[string]any
		raw, err := os.ReadFile(identityPath)
		if err != nil || json.Unmarshal(raw, &identity) != nil {
			t.Fatalf("read identity: %v", err)
		}
		identity["serverUrl"] = rt2.BaseURL
		raw, _ = json.Marshal(identity)
		if err := os.WriteFile(identityPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		rt2.RecoverAll(t)
		rt2.StartLoopbackDaemonInDir(t, ld.StateDir, nil)

		rt2.EnqueueFakeReply("fake", "Seen it finish.")
		touch(t, filepath.Join(workDir, "done"))
		waitFor(t, "b1 to finish on the restarted engine", func() bool {
			rt2.GetJSON(t, "/v1/actors/"+actorID+"/tasks/b1", &task)
			return task.Status != protocol.TaskRunning
		})
		if task.Status != protocol.TaskDone || !strings.Contains(task.Logs, "finished-after-restart") {
			t.Fatalf("expected b1 done with its output, got %+v %s", task, task.Result)
		}
	})
}

// fakeServiceManagers puts launchctl, systemctl and loginctl on a PATH, each writing what it was
// asked to log.
func fakeServiceManagers(t *testing.T, log string) string {
	t.Helper()
	dir := t.TempDir()
	scripts := map[string]string{
		// `print` says no service is loaded, so that `connect` does not wait for one to go.
		"launchctl": `echo "launchctl $*" >> "` + log + `"; [ "$1" = print ] && exit 1; exit 0`,
		"systemctl": `echo "systemctl $*" >> "` + log + `"; exit 0`,
		"loginctl":  `echo "loginctl $*" >> "` + log + `"; exit 0`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestMachineInstallServiceAndUpgrade(t *testing.T) {
	t.Run("The install script", func(t *testing.T) {
		t.Run("It runs as a service of its user's", func(t *testing.T) {
			t.Run("An upgrade", func(t *testing.T) {
				if _, err := exec.LookPath("curl"); err != nil {
					t.Skip("install.sh needs curl")
				}

				rt := harness.Start(t)
				rt.SetupOwner(t, "owner@example.com", "strong-password-123")
				goos, goarch := harness.HostPlatform()
				oldProgram := harness.MachineBinaryOfVersion(t, "0.0.1-old")
				oldBytes, err := os.ReadFile(oldProgram)
				if err != nil {
					t.Fatal(err)
				}
				rt.BundleMachineBinary(goos, goarch, oldBytes)

				// The engine serves the script with its own address in it.
				resp, script := rt.GetRaw(t, rt.NewClient(t), "/install.sh", "")
				if resp.StatusCode != http.StatusOK || !bytes.Contains(script, []byte("SERVER='"+rt.BaseURL+"'")) || bytes.Contains(script, []byte("__SERVER__")) {
					t.Fatalf("install.sh: %d\n%s", resp.StatusCode, script)
				}
				machineID, token := enrolledMachine(t, rt, "installed-box")

				home := t.TempDir()
				dir := filepath.Join(home, "machine")
				userBin := filepath.Join(home, ".local", "bin")
				if err := os.MkdirAll(userBin, 0o755); err != nil {
					t.Fatal(err)
				}
				serviceLog := filepath.Join(home, "service.log")
				label := fmt.Sprintf("dev.acentric.machine.test%d", time.Now().UnixNano())
				env := append(os.Environ(),
					"HOME="+home,
					"USER=tester",
					"SHELL=/bin/sh",
					"ACENTRIC_MACHINE_DIR="+dir,
					"ACENTRIC_MACHINE_SERVICE="+label,
					"ACENTRIC_MACHINE_SHELL=none",
					"PATH="+userBin+":"+fakeServiceManagers(t, serviceLog)+":/usr/bin:/bin:/usr/sbin:/sbin",
				)
				scriptPath := filepath.Join(t.TempDir(), "install.sh")
				if err := os.WriteFile(scriptPath, script, 0o644); err != nil {
					t.Fatal(err)
				}
				install := func(args ...string) string {
					cmd := exec.Command("sh", append([]string{scriptPath}, args...)...)
					cmd.Env = env
					cmd.Stdin = nil
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("install.sh %v: %v\n%s", args, err, out)
					}
					return string(out)
				}

				// It installs the engine's program, enrols the machine and connects it as a service.
				out := install("--id", machineID, "--token", token)
				program := filepath.Join(dir, "bin", "acentric-machine")
				if !strings.Contains(out, "Installed acentric-machine 0.0.1-old") || !strings.Contains(out, "enrolled as "+machineID) || !strings.Contains(out, "Connected.") {
					t.Fatalf("unexpected install output:\n%s", out)
				}
				if link, err := os.Readlink(filepath.Join(userBin, "acentric-machine")); err != nil || link != program {
					t.Fatalf("expected a link on the PATH to %s, got %q %v", program, link, err)
				}
				var m protocol.Machine
				rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/"+machineID, nil, "", &m)
				if !m.Enrolled {
					t.Fatalf("expected the machine enrolled, got %+v", m)
				}

				// The service runs the program, connected with its folder.
				var serviceFile string
				var wantCalls []string
				if runtime.GOOS == "darwin" {
					serviceFile = filepath.Join(home, "Library", "LaunchAgents", label+".plist")
					wantCalls = []string{"launchctl bootstrap gui/" + strconv.Itoa(os.Getuid()) + " " + serviceFile}
				} else {
					serviceFile = filepath.Join(home, ".config", "systemd", "user", label+".service")
					wantCalls = []string{"systemctl --user daemon-reload", "systemctl --user enable " + label + ".service", "systemctl --user restart " + label + ".service", "loginctl enable-linger tester"}
				}
				unit, err := os.ReadFile(serviceFile)
				if err != nil {
					t.Fatalf("expected the service file: %v", err)
				}
				for _, want := range []string{program, "connect", "--foreground", "--state-dir", dir} {
					if !strings.Contains(string(unit), want) {
						t.Fatalf("expected %q in the service file:\n%s", want, unit)
					}
				}
				calls, _ := os.ReadFile(serviceLog)
				for _, want := range wantCalls {
					if !strings.Contains(string(calls), want) {
						t.Fatalf("expected %q among the service manager's calls:\n%s", want, calls)
					}
				}

				// The daemon, run as the service runs it.
				daemonCmd := exec.Command(program, "connect", "--foreground", "--state-dir", dir)
				daemonCmd.Env = env
				daemonLog := filepath.Join(home, "daemon.log")
				logFile, err := os.Create(daemonLog)
				if err != nil {
					t.Fatal(err)
				}
				daemonCmd.Stdout, daemonCmd.Stderr = logFile, logFile
				if err := daemonCmd.Start(); err != nil {
					t.Fatal(err)
				}
				exited := make(chan error, 1)
				go func() { exited <- daemonCmd.Wait() }()
				t.Cleanup(func() {
					_ = daemonCmd.Process.Signal(syscall.SIGTERM)
					select {
					case <-exited:
					case <-time.After(5 * time.Second):
						_ = daemonCmd.Process.Kill()
					}
					logFile.Close()
				})
				m = waitMachineOnline(t, rt, machineID, true, 15*time.Second)
				if m.Version == nil || *m.Version != "0.0.1-old" || m.Current == nil || *m.Current {
					t.Fatalf("expected the old version, not current, got %+v", m)
				}

				// An upgrade puts the engine's build in place of the program, and the same process
				// becomes it.
				newBytes, err := os.ReadFile(harness.MachineBinaryPath(t))
				if err != nil {
					t.Fatal(err)
				}
				rt.BundleMachineBinary(goos, goarch, newBytes)
				var upgraded protocol.MachineUpdate
				if resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+machineID+"/upgrade", nil, "", &upgraded); resp.StatusCode != http.StatusOK || upgraded.Status != "upgraded" || upgraded.ToVersion != protocol.Version {
					log, _ := os.ReadFile(daemonLog)
					t.Fatalf("upgrade: %d %+v\n%s", resp.StatusCode, upgraded, log)
				}
				select {
				case err := <-exited:
					t.Fatalf("the daemon ended in place of becoming the new program: %v", err)
				default:
				}
				if now, _ := os.ReadFile(program); !bytes.Equal(now, newBytes) {
					t.Fatalf("expected the program replaced by the engine's build")
				}
				rt.DoJSON(t, rt.Client, http.MethodGet, "/v1/machines/"+machineID, nil, "", &m)
				if !m.Online || m.Version == nil || *m.Version != protocol.Version || m.Current == nil || !*m.Current {
					t.Fatalf("expected the machine current after the upgrade, got %+v", m)
				}
				var after protocol.MachineCommand
				rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+machineID+"/commands", protocol.RunMachineCommandRequest{Command: "echo after-upgrade"}, "", &after)
				if after.Status != "exited" || !strings.Contains(after.Tail, "after-upgrade") {
					t.Fatalf("command after the upgrade: %+v", after)
				}

				// `disconnect`, by way of --uninstall, removes the service and the program, and keeps the
				// enrolment.
				out = install("--uninstall")
				if !strings.Contains(out, "Disconnected it and removed the program") {
					t.Fatalf("unexpected uninstall output:\n%s", out)
				}
				if _, err := os.Stat(serviceFile); !os.IsNotExist(err) {
					t.Fatalf("expected the service file removed: %v", err)
				}
				if _, err := os.Lstat(program); !os.IsNotExist(err) {
					t.Fatalf("expected the program removed: %v", err)
				}
				if _, err := os.Lstat(filepath.Join(userBin, "acentric-machine")); !os.IsNotExist(err) {
					t.Fatalf("expected the link removed: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, "identity.json")); err != nil {
					t.Fatalf("expected the enrolment kept: %v", err)
				}
				calls, _ = os.ReadFile(serviceLog)
				wantStop := "systemctl --user disable --now " + label + ".service"
				if runtime.GOOS == "darwin" {
					wantStop = "launchctl bootout gui/" + strconv.Itoa(os.Getuid()) + "/" + label
				}
				if !strings.Contains(string(calls), wantStop) {
					t.Fatalf("expected %q among the service manager's calls:\n%s", wantStop, calls)
				}
			})
		})
	})
}

func TestAMachineIsOnlineOnceItsDaemonIsReady(t *testing.T) {
	t.Run("POST /v1/machines/{machine}/commands", func(t *testing.T) {
		t.Run("A command asked for as its machine connects is run", func(t *testing.T) {

			rt := harness.Start(t)
			rt.SetupOwner(t, "owner@example.com", "strong-password-123")
			machineID, token := enrolledMachine(t, rt, "ready-box")
			stateDir := t.TempDir()

			// Each time the daemon says it is connected, a command asked for at once is run:
			// the server had the machine online before it told the daemon it was ready.
			for round := 0; round < 5; round++ {
				ld := rt.StartLoopbackDaemonAs(t, harness.DaemonSetup{StateDir: stateDir, Home: t.TempDir(), MachineID: machineID, Token: token})
				token = ""
				resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/machines/"+machineID+"/commands", protocol.RunMachineCommandRequest{Command: "echo ready"}, "", nil)
				if resp.StatusCode == http.StatusConflict {
					t.Fatalf("round %d: the machine was offline when its daemon was ready", round)
				}
				ld.Stop()
				waitMachineOnline(t, rt, machineID, false, 5*time.Second)
			}
		})
	})
}
