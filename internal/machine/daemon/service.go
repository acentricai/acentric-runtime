package daemon

// Keeping the daemon connected in the background, as the system keeps a program of its user's
// (machines/daemon.md): a launchd agent on macOS, a systemd user service on Linux. `connect` makes it and
// starts it, and it starts again at login and whenever it stops; `disconnect` stops it and
// removes it.
//
// What the service runs is `connect --foreground`: the daemon itself. A system with neither has
// the daemon run where `connect` was typed.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ServiceLabel is what the service is called: ACENTRIC_MACHINE_SERVICE, for tests, so as not to
// touch the real one.
func ServiceLabel() string {
	if label := os.Getenv("ACENTRIC_MACHINE_SERVICE"); label != "" {
		return label
	}
	return "dev.acentric.machine"
}

// ErrNoServiceManager is a system that keeps no service of its user's: the daemon runs where
// `connect` was typed.
var ErrNoServiceManager = errors.New("this system keeps no service of its user's")

// runs says whether a command runs, and ends well.
func runs(program string, args ...string) bool {
	return exec.Command(program, args...).Run() == nil
}

// runOrSay runs a command for what it does, or says why it did not.
func runOrSay(program string, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.Command(program, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s failed: %s", program, strings.Join(args, " "), strings.TrimSpace(stderr.String()))
	}
	return nil
}

func writeFile(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("%s could not be made: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		return fmt.Errorf("%s could not be written: %w", path, err)
	}
	return nil
}

// xmlText is text with `&`, `<` and `>` as XML has them.
func xmlText(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)
}

func launchdPlist(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", ServiceLabel()+".plist")
}

func systemdUnit(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", ServiceLabel()+".service")
}

func launchdDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

// systemdAnswers says whether the user's systemd answers: not in a container, or a session without one.
func systemdAnswers() bool { return runs("systemctl", "--user", "show-environment") }

// systemdQuoted is an argument of ExecStart, quoted as systemd takes it.
func systemdQuoted(arg string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(arg) + `"`
}

// ConnectService makes the service that keeps program connected with its folder dir, and starts
// it, in place of any before. It says what to tell of it, or ErrNoServiceManager.
func ConnectService(program, dir, home string) (string, error) {
	label := ServiceLabel()
	logPath := filepath.Join(dir, "machine.log")
	if runtime.GOOS == "darwin" {
		plist := launchdPlist(home)
		text := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key>
  <array><string>%s</string><string>connect</string><string>--foreground</string><string>--state-dir</string><string>%s</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ThrottleInterval</key><integer>10</integer>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, xmlText(label), xmlText(program), xmlText(dir), xmlText(logPath), xmlText(logPath))
		if err := writeFile(plist, text); err != nil {
			return "", err
		}
		service := launchdDomain() + "/" + label
		// The one before, if there is one, gives way: launchd ends it after it answers, and takes
		// no other of the same name until it has.
		runs("launchctl", "bootout", service)
		for i := 0; i < 50 && runs("launchctl", "print", service); i++ {
			time.Sleep(200 * time.Millisecond)
		}
		if err := runOrSay("launchctl", "bootstrap", launchdDomain(), plist); err != nil {
			return "", err
		}
		return "Connected. It runs in the background, starts again at login and whenever it stops, and logs to " + logPath + ".", nil
	}
	if !systemdAnswers() {
		return "", ErrNoServiceManager
	}
	unit := fmt.Sprintf("[Unit]\nDescription=Acentric machine\nAfter=network-online.target\n\n"+
		"[Service]\nExecStart=%s connect --foreground --state-dir %s\nRestart=always\nRestartSec=5\n\n"+
		"[Install]\nWantedBy=default.target\n", systemdQuoted(program), systemdQuoted(dir))
	if err := writeFile(systemdUnit(home), unit); err != nil {
		return "", err
	}
	for _, args := range [][]string{
		{"--user", "daemon-reload"},
		{"--user", "enable", label + ".service"},
		{"--user", "restart", label + ".service"},
	} {
		if err := runOrSay("systemctl", args...); err != nil {
			return "", err
		}
	}
	said := "Connected. It runs in the background, starts again whenever it stops, and logs to journalctl --user -u " + label + "."
	// Without lingering, a user's services stop when they log out, and start only at login.
	if name := os.Getenv("USER"); name != "" && !runs("loginctl", "enable-linger", name) {
		said += "\nTo keep it connected while you are logged out: sudo loginctl enable-linger " + name
	}
	return said, nil
}

// DisconnectService stops the service and removes it, and says what to tell of it. The
// enrolment stays, to connect again.
func DisconnectService(home string) string {
	label := ServiceLabel()
	if runtime.GOOS == "darwin" {
		plist := launchdPlist(home)
		was := runs("launchctl", "bootout", launchdDomain()+"/"+label)
		_, statErr := os.Stat(plist)
		_ = os.Remove(plist)
		if was || statErr == nil {
			return "Disconnected."
		}
		return "It was not connected."
	}
	unit := systemdUnit(home)
	_, statErr := os.Stat(unit)
	had := statErr == nil
	answers := systemdAnswers()
	was := answers && runs("systemctl", "--user", "disable", "--now", label+".service")
	_ = os.Remove(unit)
	if had && answers {
		runs("systemctl", "--user", "daemon-reload")
	}
	if was || had {
		return "Disconnected."
	}
	return "It was not connected."
}
