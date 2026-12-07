package main

import (
	"fmt"
	"os"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func main() {
	fmt.Printf("acentric-machine %s (%s)\n", protocol.Version, protocol.Channel)
	if len(os.Args) > 1 && os.Args[1] == "version" {
		return
	}
	fmt.Fprintln(os.Stderr, "daemon runtime not yet migrated; see specs/machines.md")
	os.Exit(1)
}
