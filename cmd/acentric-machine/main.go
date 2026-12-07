// The daemon's command line.
//
//	acentric-machine provision <file>
//	                      enrols with the file an engine put in a sandbox it made:
//	                      { serverUrl, machineId, token }. The file is removed
//	acentric-machine enrol --server <url> --id <id> --token <token>
//	                      enrols this machine with an engine, once
//	acentric-machine connect [--foreground]
//	                      the daemon: connected until it is stopped. It enrols first from
//	                      ACENTRIC_PROVISION or the provision file when it has not
//	acentric-machine --version
//	show <file>...        run by a command, as the link the daemon puts on its PATH
//	tools <...>           the same, for the agent's tools
//
// Its folder is ~/.acentric-machine, or --state-dir. ACENTRIC_MACHINE_PING_MS and
// ACENTRIC_MACHINE_SILENCE_MS change how it keeps its connection, for tests.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/acentricai/acentric-runtime/internal/machine/daemon"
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

	args := os.Args[1:]
	command := ""
	if len(args) > 0 && (len(args[0]) == 0 || args[0][0] != '-') {
		command, args = args[0], args[1:]
	}
	switch command {
	case "version":
		printVersion()
	case "show":
		exit(daemon.RunShowCLI(args))
	case "tools":
		exit(daemon.RunToolsCLI(args, os.Stdout))
	case "provision":
		exit(provision(args))
	case "enrol":
		exit(enrolCmd(args))
	// Run with no command, the daemon itself, as before there were commands.
	case "connect", "":
		exit(connect(args))
	default:
		fmt.Fprintf(os.Stderr, "acentric-machine: unknown command %q: it takes provision, enrol, connect or --version\n", command)
		os.Exit(2)
	}
}

func exit(err error) {
	if err == nil {
		os.Exit(0)
	}
	fmt.Fprintf(os.Stderr, "acentric-machine: %v\n", err)
	os.Exit(1)
}

func printVersion() {
	fmt.Printf("acentric-machine %s (%s)\n", protocol.Version, protocol.Channel)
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
	if err := daemon.Enrol(context.Background(), dirOr(*stateDir), prov, nil); err != nil {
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
	if *server == "" || *id == "" || *token == "" {
		return errors.New("enrol takes --server, --id and --token")
	}
	prov := daemon.Provision{ServerURL: *server, MachineID: *id, Token: *token}
	if err := daemon.Enrol(context.Background(), dirOr(*stateDir), prov, nil); err != nil {
		return err
	}
	fmt.Printf("enrolled as %s\n", *id)
	return nil
}

func connect(args []string) error {
	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	stateDir := fs.String("state-dir", "", "Daemon state directory (default ~/"+daemon.StateDirName+")")
	provisionFile := fs.String("provision", "", "Path to one-time provision JSON file")
	versionFlag := fs.Bool("version", false, "Print the version and exit")
	// The daemon runs where it is started: a service or a sandbox's start-up runs it so.
	_ = fs.Bool("foreground", true, "Run the daemon here, until it is stopped")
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
	ping, err := durationFromEnv("ACENTRIC_MACHINE_PING_MS")
	if err != nil {
		return err
	}
	silence, err := durationFromEnv("ACENTRIC_MACHINE_SILENCE_MS")
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	d, err := daemon.Start(ctx, daemon.Options{
		StateDir:       *stateDir,
		ProvisionFile:  *provisionFile,
		PingInterval:   ping,
		SilenceTimeout: silence,
	})
	if err != nil {
		return err
	}
	defer d.Close()
	<-ctx.Done()
	return nil
}

func dirOr(stateDir string) string {
	if stateDir != "" {
		return stateDir
	}
	return daemon.DefaultStateDir()
}

func durationFromEnv(name string) (time.Duration, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return 0, nil
	}
	ms, err := strconv.Atoi(raw)
	if err != nil || ms <= 0 {
		return 0, fmt.Errorf("%s is not a number of milliseconds", name)
	}
	return time.Duration(ms) * time.Millisecond, nil
}
