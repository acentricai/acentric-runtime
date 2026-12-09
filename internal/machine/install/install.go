// Package install is the script an engine hands out at /install.sh, which installs the machine
// program from that engine, enrols the machine and connects it (machines/daemon.md).
package install

import (
	_ "embed"
	"regexp"
	"strings"
)

//go:embed install.sh
var script string

// serverMark is where the script says the engine is: put in its place when it is served.
const serverMark = "__SERVER__"

// plain is what a shell takes inside single quotes: an address of letters, digits and `:/.-_`.
var plain = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]_-]+(/[A-Za-z0-9._~/-]*)?$`)

// Script is the install script for the engine at server, or false when server is not an
// address the script can carry.
func Script(server string) (string, bool) {
	server = strings.TrimRight(server, "/")
	if !plain.MatchString(server) {
		return "", false
	}
	return strings.ReplaceAll(script, serverMark, server), true
}
