package main

import (
	"fmt"
	"os"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func main() {
	fmt.Printf("acentric %s (%s)\n", protocol.Version, protocol.Channel)
	if len(os.Args) > 1 && os.Args[1] == "version" {
		return
	}
	fmt.Fprintln(os.Stderr, "CLI commands will layer over /v1 API as specs are implemented")
	os.Exit(0)
}
