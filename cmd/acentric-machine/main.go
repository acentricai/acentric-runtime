package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/acentricai/acentric-runtime/internal/machine/daemon"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func main() {
	// Multi-call symlink dispatch: `show` and `tools` symlinks on PATH invoke this binary directly.
	base := filepath.Base(os.Args[0])
	switch base {
	case "show":
		if err := daemon.RunShowCLI(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	case "tools":
		if err := daemon.RunToolsCLI(os.Args[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version":
			fmt.Printf("acentric-machine %s (%s)\n", protocol.Version, protocol.Channel)
			return
		case "show":
			if err := daemon.RunShowCLI(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "tools":
			if err := daemon.RunToolsCLI(os.Args[2:], os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		}
	}

	stateDir := flag.String("state-dir", "", "Daemon state directory (default ~/.acentric-machine)")
	provisionFile := flag.String("provision", "", "Path to one-time provision JSON file")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	d, err := daemon.Start(ctx, daemon.Options{
		StateDir:      *stateDir,
		ProvisionFile: *provisionFile,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "acentric-machine: %v\n", err)
		os.Exit(1)
	}
	defer d.Close()

	<-ctx.Done()
}
