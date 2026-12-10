// The daemon's command line.
//
//	acentric-machine enrol --server <url> --id <id> --token <token>
//	                      enrols this machine with an engine, once
//	acentric-machine provision <file>
//	                      the same, from the file an engine put in a sandbox it made:
//	                      { serverUrl, machineId, token }. The file is removed
//	acentric-machine connect [--background | --foreground]
//	                      connects in the background, as a service of its user's that starts
//	                      again at login and whenever it stops, when typed at a terminal or with
//	                      --background. Run by no one at a terminal, as by a service or a
//	                      sandbox's start-up, or with --foreground, it is the daemon itself:
//	                      connected until it is stopped, enrolling first from ACENTRIC_PROVISION
//	                      or the provision file when it has not. No command is the same
//	acentric-machine disconnect
//	                      stops the service and removes it; the enrolment is kept
//	acentric-machine --version
//	show <file>...        run by a command, as the link the daemon puts on its PATH
//	tools <...>           the same, for the agent's tools
//
// Its folder is ~/.acentric-machine, or ACENTRIC_MACHINE_DIR, or --state-dir.
// ACENTRIC_MACHINE_SHELL names the shell whose environment commands run in, in place of the
// user's own, and `none` leaves them the daemon's. Every other setting is for tests:
// ACENTRIC_MACHINE_PING_MS, ACENTRIC_MACHINE_SILENCE_MS, ACENTRIC_MACHINE_STOP_GRACE_MS,
// ACENTRIC_MACHINE_OUTPUT_LIMIT and ACENTRIC_MACHINE_SERVICE.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/acentricai/acentric-runtime/internal/machines/daemon"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func main() {
	// Multi-call symlink dispatch: `show` and `tools` symlinks on PATH invoke this binary directly.
	switch filepath.Base(os.Args[0]) {
	case "show":
		exit(daemon.RunShowCLI(os.Args[1:]))
	case "tools":
		exit(daemon.RunToolsCLI(os.Args[1:], os.Stdout))
	}
	// Where its program is, read before anything replaces it.
	program, programErr := daemon.OwnProgram()

	args := os.Args[1:]
	command := ""
	bare := true
	if len(args) > 0 && (len(args[0]) == 0 || args[0][0] != '-') {
		command, args = args[0], args[1:]
		bare = false
	}
	switch {
	case !bare && command == "version":
		printVersion()
	case !bare && command == "show":
		exit(daemon.RunShowCLI(args))
	case !bare && command == "tools":
		exit(daemon.RunToolsCLI(args, os.Stdout))
	case !bare && command == "provision":
		exit(provision(args))
	case !bare && command == "enrol":
		exit(enrolCmd(args))
	case !bare && command == "disconnect":
		exit(disconnect(args))
	// What the user's shell runs, so that the daemon can read its environment.
	case !bare && command == "print-environment":
		fmt.Print(daemon.PrintEnvironment())
	// Run with no command, the daemon itself, as before there were commands.
	case bare || command == "connect":
		if programErr != nil {
			exit(programErr)
		}
		exit(connect(program, bare, args))
	default:
		fmt.Fprintf(os.Stderr, "acentric-machine: unknown command %q: it takes enrol, connect, disconnect, provision or --version\n", command)
		os.Exit(2)
	}
}

func exit(err error) {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	fmt.Fprintf(os.Stderr, "acentric-machine: %v\n", err)
	os.Exit(1)
}

func printVersion() {
	fmt.Printf("acentric-machine %s (%s)\n", protocol.Version, protocol.Channel)
}

// folder is the daemon's folder: --state-dir, ACENTRIC_MACHINE_DIR, or ~/.acentric-machine.
func folder(stateDir string) string {
	if s := strings.TrimSpace(stateDir); s != "" {
		return s
	}
	if dir := strings.TrimSpace(os.Getenv("ACENTRIC_MACHINE_DIR")); dir != "" {
		return dir
	}
	return daemon.DefaultStateDir()
}

func home() (string, error) {
	h, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(h) == "" {
		return "", errors.New("cannot determine user home directory: set HOME")
	}
	return h, nil
}

func provision(args []string) error {
	fs := flag.NewFlagSet("provision", flag.ContinueOnError)
	stateDir := fs.String("state-dir", "", "Daemon state directory (default ~/"+daemon.StateDirName+")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("provision takes the file to enrol from")
	}
	file := fs.Arg(0)
	prov, err := daemon.ReadProvisionFile(file)
	if err != nil {
		return err
	}
	if err := daemon.Enrol(context.Background(), folder(*stateDir), prov, nil); err != nil {
		return err
	}
	// Its token works once, and is of no use to anyone who finds the file.
	_ = os.Remove(file)
	fmt.Printf("enrolled as %s\n", prov.MachineID)
	return nil
}

func enrolCmd(args []string) error {
	fs := flag.NewFlagSet("enrol", flag.ContinueOnError)
	stateDir := fs.String("state-dir", "", "Daemon state directory (default ~/"+daemon.StateDirName+")")
	server := fs.String("server", "", "The engine's URL")
	id := fs.String("id", "", "The machine's ID")
	token := fs.String("token", "", "The machine's one-time enrollment token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("enrol takes no positional arguments, not %q", fs.Arg(0))
	}
	if *server == "" || *id == "" || *token == "" {
		return errors.New("enrol takes --server, --id and --token")
	}
	prov := daemon.Provision{ServerURL: *server, MachineID: *id, Token: *token}
	if err := daemon.Enrol(context.Background(), folder(*stateDir), prov, nil); err != nil {
		return err
	}
	fmt.Printf("enrolled as %s\n", *id)
	return nil
}

func disconnect(args []string) error {
	fs := flag.NewFlagSet("disconnect", flag.ContinueOnError)
	_ = fs.String("state-dir", "", "Daemon state directory (default ~/"+daemon.StateDirName+")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("disconnect takes no arguments, not %q", fs.Arg(0))
	}
	h, err := home()
	if err != nil {
		return err
	}
	fmt.Println(daemon.DisconnectService(h))
	return nil
}

// atTerminal says whether the command was typed at a terminal: its input is one.
func atTerminal() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func connect(program string, bare bool, args []string) error {
	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	stateDir := fs.String("state-dir", "", "Daemon state directory (default ~/"+daemon.StateDirName+")")
	provisionFile := fs.String("provision", "", "Path to one-time provision JSON file")
	versionFlag := fs.Bool("version", false, "Print the version and exit")
	foreground := fs.Bool("foreground", false, "Run the daemon here, until it is stopped")
	background := fs.Bool("background", false, "Connect in the background, as a service")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *versionFlag {
		printVersion()
		return nil
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("connect takes no arguments, not %q", fs.Arg(0))
	}
	if *background && *foreground {
		return errors.New("connect cannot take both --background and --foreground")
	}
	if bare && *background {
		return errors.New("use `acentric-machine connect --background` to install the background service")
	}
	dir, err := filepath.Abs(folder(*stateDir))
	if err != nil {
		return err
	}
	// In the background, as a service: at a terminal, or asked to. Else the daemon itself.
	if !bare && (*background || (!*foreground && atTerminal())) {
		if !daemon.Enrolled(dir) {
			return errors.New("this machine has not enrolled: run `acentric-machine enrol` with the command the engine gave for it, first")
		}
		h, err := home()
		if err != nil {
			return err
		}
		said, err := daemon.ConnectService(program, dir, h)
		if err == nil {
			fmt.Println(said + "\n`acentric-machine disconnect` disconnects it.")
			return nil
		}
		if !errors.Is(err, daemon.ErrNoServiceManager) {
			return err
		}
		fmt.Println("This system keeps no service of its user's: connected here, until it is stopped.")
	}
	return runHere(program, dir, *provisionFile)
}

// runHere is the daemon, here, until it is stopped: as the new program when its own was replaced.
func runHere(program, dir, provisionFile string) error {
	opts := daemon.Options{StateDir: dir, ProvisionFile: provisionFile, Program: program, BinaryPath: program}
	var err error
	if opts.PingInterval, err = durationFromEnv("ACENTRIC_MACHINE_PING_MS"); err != nil {
		return err
	}
	if opts.SilenceTimeout, err = durationFromEnv("ACENTRIC_MACHINE_SILENCE_MS"); err != nil {
		return err
	}
	if opts.StopGrace, err = durationFromEnv("ACENTRIC_MACHINE_STOP_GRACE_MS"); err != nil {
		return err
	}
	if raw := os.Getenv("ACENTRIC_MACHINE_OUTPUT_LIMIT"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			return errors.New("ACENTRIC_MACHINE_OUTPUT_LIMIT is not a number of bytes")
		}
		opts.OutputLimit = n
	}
	switch shell, set := os.LookupEnv("ACENTRIC_MACHINE_SHELL"); {
	case set && shell == "none":
	case set && shell != "":
		opts.Shell = shell
	default:
		opts.Shell = daemon.UserShell()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var replaced atomic.Bool
	opts.OnReplaced = func() {
		replaced.Store(true)
		stop()
	}
	d, err := daemon.Start(ctx, opts)
	if err != nil {
		return err
	}
	<-ctx.Done()
	_ = d.Close()
	if replaced.Load() {
		// Its program was replaced: it becomes the new one, as the same process.
		return fmt.Errorf("the new program could not be started: %w", daemon.BecomeProgram(program))
	}
	return nil
}

func durationFromEnv(name string) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, nil
	}
	ms, err := strconv.ParseInt(raw, 10, 64)
	const maxMs = math.MaxInt64 / int64(time.Millisecond)
	if err != nil || ms <= 0 || ms > maxMs {
		return 0, fmt.Errorf("%s is not a valid number of milliseconds", name)
	}
	return time.Duration(ms) * time.Millisecond, nil
}
