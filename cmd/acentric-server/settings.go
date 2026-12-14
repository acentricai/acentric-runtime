package main

// What a server is started with, read from its environment ([SRV-037]). Whatever is wrong with
// it is said before anything is started: a server does not run with half of what it was told.
//
//   ACENTRIC_PORT           4000 without it. 0 takes any free port
//   ACENTRIC_HOST           127.0.0.1 without it: only this machine
//   ACENTRIC_DATA           the folder its database is in, and the images and files of
//                           conversations. ./data without it
//   ACENTRIC_PUBLIC_URL     where people and machines reach the server. Without it, where each
//                           request came to
//   ACENTRIC_ADMIN_KEY      an API key that may do everything, of 24 characters or more. Without
//                           it, a server that has no key yet makes one, and writes it to
//                           <ACENTRIC_DATA>/first-admin-key, for its user alone
//   ACENTRIC_SECRET_KEY     the key secrets are sealed with: 32 bytes, as 64 hex characters or
//                           as base64. Without it, the server keeps none
//   ACENTRIC_SECRET_KEYS_OLD  keys secrets were sealed with before, separated by commas
//   ACENTRIC_AGENT_NETWORK  what agents' code, and the MCP servers they name, may reach:
//                           `public` (without it), or `any`
//   ACENTRIC_AGENT_NETWORK_ALLOW  with `public`: private addresses and ranges reached as well
//   ACENTRIC_MAX_TURNS      how many actors are in a turn at once. 1000 without it
//   ACENTRIC_CODE_PROCESSES how many processes agents' code runs in, 1 to 64. 2 without it
//   ACENTRIC_BACKUP_DIR     the folder the server's own backups go in: <ACENTRIC_DATA>/backups
//                           without it, which is on the same disk as what it backs up. Another
//                           disk's is what survives losing that one
//   ACENTRIC_BACKUP_EVERY   how often the server backs itself up, such as 24h (without it), 6h,
//                           30m or 7d; and before a new version changes its database. `off`, for
//                           neither
//   ACENTRIC_BACKUP_KEEP    how many of its backups of each kind it keeps: 3 without it
//   ACENTRIC_BACKUP_URL     a bucket each backup is copied to as well, once it is whole, such as
//                           s3://my-bucket/acentric: at S3, or at a store that speaks its API at
//                           AWS_ENDPOINT_URL_S3. It keeps as many of each kind as the folder
//                           does. Reached with AWS's own credentials: the environment's, a
//                           profile's, or the role of the instance, container or pod. Without
//                           it, they are in the folder only
//   ACENTRIC_UPDATE_CHECK   `off` for a server that does not ask GitHub's releases for a newer
//                           version. On without it
//   ACENTRIC_UPDATER_DIR    the folder the server shares with an updater beside it
//   ACENTRIC_RETAIN_ARCHIVED, ACENTRIC_RETAIN_AUDIT, ACENTRIC_RETAIN_USAGE
//                           how long each is kept, such as 90d or 12h. For ever without them
//   ACENTRIC_LOG_FORMAT     `text` (without it) or `json`
//   ACENTRIC_LOG_LEVEL      the least it writes: debug, info (without it), warn or error
//   ACENTRIC_METRICS_PORT   a port of its own, on ACENTRIC_HOST, Prometheus is answered at
//   ACENTRIC_DOWNLOADS      the folder of the machine programs the server hands out
//   ACENTRIC_BOAT_API_URL   Boat's API, in place of https://boat.dev/api/v1. For tests
//   ACENTRIC_ANTHROPIC_API_URL  Anthropic's API, in place of https://api.anthropic.com. For tests
//   ACENTRIC_CLAUDE         `on` for a server that has Claude plans; ACENTRIC_CLAUDE_IDLE,
//                           ACENTRIC_CLAUDE_SESSIONS and ACENTRIC_CLAUDE_SDK with it
//   ACENTRIC_ANTIGRAVITY    `on` for a server that has Antigravity plans; ACENTRIC_ANTIGRAVITY_IDLE,
//                           ACENTRIC_ANTIGRAVITY_SESSIONS and ACENTRIC_ANTIGRAVITY_BINARY with it
//
// And of this server alone: ACENTRIC_DATABASE_URL, ACENTRIC_STORAGE_BACKEND,
// ACENTRIC_DATABASE_WAIT, ACENTRIC_WORKERD_BIN, ACENTRIC_CHATGPT and ACENTRIC_METRICS_ADDR.
//
// ACENTRIC_SECRET_KEY, ACENTRIC_SECRET_KEYS_OLD and ACENTRIC_ADMIN_KEY are each given in a file
// in place of the environment, by its path in <name>_FILE, as Docker's and Kubernetes' secrets
// are: what is in it is the value, without the line's end. Not both.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/backups"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// invalidSettings is settings that are wrong: the message says which, and how.
type invalidSettings struct{ msg string }

func (e *invalidSettings) Error() string { return e.msg }

func invalid(format string, args ...any) error {
	return &invalidSettings{msg: fmt.Sprintf(format, args...)}
}

// secretKey is a key secrets are sealed with, and its ID: the start of its digest.
type secretKey struct {
	ID  string
	Key []byte
}

type claudeSettings struct {
	Idle        time.Duration
	MaxSessions int
	SDK         string
}

type antigravitySettings struct {
	Idle        time.Duration
	MaxSessions int
	Binary      string
}

type settings struct {
	Port      int
	Host      string
	Data      string
	PublicURL string
	AdminKey  string
	// SecretKey is what values are sealed with: nil for a server that keeps none.
	SecretKey *secretKey
	OldKeys   []secretKey

	NetworkAny   bool
	NetworkAllow []string

	MaxTurns int
	// CodeProcesses is how many workerd processes agents' code runs in ([SRV-038]).
	CodeProcesses int
	Downloads     string
	BoatURL       string
	AnthropicURL  string

	UpdateCheck bool
	UpdaterDir  string

	// BackupDir is the folder backups go in, whether the environment has them on or not.
	BackupDir string
	// BackupDirGiven is whether ACENTRIC_BACKUP_DIR said it: without it, it is the data's.
	BackupDirGiven bool
	// Backups is the server's own backups: nil when they are off.
	Backups *backups.Env

	LogFormat string
	LogLevel  string

	MetricsPort *int
	MetricsAddr string

	RetainArchived time.Duration
	RetainAudit    time.Duration
	RetainUsage    time.Duration

	Claude      *claudeSettings
	Antigravity *antigravitySettings
	ChatGPT     bool

	StorageBackend string
	DatabaseURL    string
	DatabaseWait   time.Duration
	WorkerdBin     string
}

// addr is where the server listens.
func (s settings) addr() string {
	return netJoin(s.Host, s.Port)
}

func netJoin(host string, port int) string {
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func isValidHTTPURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	return true
}

var (
	keptFor   = regexp.MustCompile(`^(\d{1,6})(h|d)$`)
	shortTime = regexp.MustCompile(`^(\d{1,6})(s|m|h)$`)
	hexKey    = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	// backupEvery is how often the server backs itself up: 30m, 24h or 7d.
	backupEvery = regexp.MustCompile(`^(\d{1,9})(m|h|d)$`)
)

// readSettings reads a server's settings from its environment.
func readSettings(getenv func(string) string) (settings, error) {
	given := func(name string) string { return strings.TrimSpace(getenv(name)) }
	wholeNumber := func(name string, otherwise, least, most int) (int, error) {
		value := given(name)
		if value == "" {
			return otherwise, nil
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < least || n > most {
			service := ""
			// What Kubernetes gives a pod for a Service named acentric in its namespace.
			if strings.HasPrefix(value, "tcp://") {
				service = ": Kubernetes sets it for a Service named acentric. Set enableServiceLinks: false in the pod"
			}
			return 0, invalid("%s is a whole number from %d to %d, and is %s%s", name, least, most, value, service)
		}
		return n, nil
	}
	list := func(value string) []string {
		var out []string
		for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == '\n' }) {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
		return out
	}
	secret := func(name string) (string, error) {
		value := given(name)
		file := given(name + "_FILE")
		if file == "" {
			return value, nil
		}
		if value != "" {
			return "", invalid("%s and %s_FILE are both given: give one", name, name)
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			code := ""
			var pe *os.PathError
			if errors.As(err, &pe) {
				code = " (" + pe.Err.Error() + ")"
			}
			return "", invalid("%s_FILE is %s, which this server cannot read%s", name, file, code)
		}
		read := strings.TrimSpace(string(raw))
		if read == "" {
			return "", invalid("%s_FILE is %s, which is empty", name, file)
		}
		return read, nil
	}
	var s settings
	var err error

	if s.Port, err = wholeNumber("ACENTRIC_PORT", 4000, 0, 65535); err != nil {
		return s, err
	}
	s.Host = given("ACENTRIC_HOST")
	if s.Host == "" {
		s.Host = "127.0.0.1"
	}
	data := given("ACENTRIC_DATA")
	if data == "" {
		data = "./data"
	}
	if s.Data, err = filepath.Abs(data); err != nil {
		return s, invalid("ACENTRIC_DATA is %s, which is not a folder's path", data)
	}

	s.PublicURL = strings.TrimRight(given("ACENTRIC_PUBLIC_URL"), "/")
	if s.PublicURL != "" && !isValidHTTPURL(s.PublicURL) {
		return s, invalid("ACENTRIC_PUBLIC_URL is where the server is reached, such as https://engine.example.com, and is %s", s.PublicURL)
	}

	if s.AdminKey, err = secret("ACENTRIC_ADMIN_KEY"); err != nil {
		return s, err
	}
	if s.AdminKey != "" && len(s.AdminKey) < 24 {
		return s, invalid("ACENTRIC_ADMIN_KEY is 24 characters or more")
	}

	sealing, err := secret("ACENTRIC_SECRET_KEY")
	if err != nil {
		return s, err
	}
	oldGiven, err := secret("ACENTRIC_SECRET_KEYS_OLD")
	if err != nil {
		return s, err
	}
	before := list(oldGiven)
	if sealing == "" && len(before) > 0 {
		return s, invalid("ACENTRIC_SECRET_KEYS_OLD is given, and ACENTRIC_SECRET_KEY is not")
	}
	if sealing != "" {
		current, err := secretKeyOf("ACENTRIC_SECRET_KEY", sealing)
		if err != nil {
			return s, err
		}
		s.SecretKey = &current
		for _, old := range before {
			key, err := secretKeyOf("Each key of ACENTRIC_SECRET_KEYS_OLD", old)
			if err != nil {
				return s, err
			}
			if key.ID != current.ID {
				s.OldKeys = append(s.OldKeys, key)
			}
		}
	}

	switch reach := given("ACENTRIC_AGENT_NETWORK"); reach {
	case "", "public":
	case "any":
		s.NetworkAny = true
	default:
		return s, invalid("ACENTRIC_AGENT_NETWORK is public or any, and is %s", reach)
	}
	s.NetworkAllow = list(given("ACENTRIC_AGENT_NETWORK_ALLOW"))
	if s.NetworkAny && len(s.NetworkAllow) > 0 {
		return s, invalid("ACENTRIC_AGENT_NETWORK_ALLOW is for ACENTRIC_AGENT_NETWORK=public: with any, everything is reached")
	}
	for _, each := range s.NetworkAllow {
		if _, err := netip.ParsePrefix(each); err != nil {
			if _, err := netip.ParseAddr(each); err != nil {
				return s, invalid("ACENTRIC_AGENT_NETWORK_ALLOW has %s, which is not an address or a range such as 10.0.0.0/8", each)
			}
		}
	}

	if s.MaxTurns, err = wholeNumber("ACENTRIC_MAX_TURNS", 1000, 1, 10000); err != nil {
		return s, err
	}
	if s.CodeProcesses, err = wholeNumber("ACENTRIC_CODE_PROCESSES", 2, 1, 64); err != nil {
		return s, err
	}
	if d := given("ACENTRIC_DOWNLOADS"); d != "" {
		if s.Downloads, err = filepath.Abs(d); err != nil {
			return s, invalid("ACENTRIC_DOWNLOADS is %s, which is not a folder's path", d)
		}
	}
	s.BoatURL = given("ACENTRIC_BOAT_API_URL")
	if s.BoatURL != "" && !isValidHTTPURL(s.BoatURL) {
		return s, invalid("ACENTRIC_BOAT_API_URL is where Boat's API is, such as https://boat.dev/api/v1, and is %s", s.BoatURL)
	}
	s.AnthropicURL = strings.TrimRight(given("ACENTRIC_ANTHROPIC_API_URL"), "/")
	if s.AnthropicURL != "" && !isValidHTTPURL(s.AnthropicURL) {
		return s, invalid("ACENTRIC_ANTHROPIC_API_URL is where Anthropic's API is, such as https://api.anthropic.com, and is %s", s.AnthropicURL)
	}

	every := given("ACENTRIC_BACKUP_EVERY")
	if every == "" {
		every = "24h"
	}
	url := given("ACENTRIC_BACKUP_URL")
	var bucket *backups.Place
	if url != "" {
		place, ok := backups.PlaceOf(url, getenv)
		if !ok {
			return s, invalid("ACENTRIC_BACKUP_URL is a bucket and the folder in it, such as s3://my-bucket/acentric, and is %s", url)
		}
		if every == "off" {
			return s, invalid("ACENTRIC_BACKUP_URL is where the server copies its backups, and ACENTRIC_BACKUP_EVERY=off is for a server that takes none")
		}
		bucket = &place
	}
	backupDir := given("ACENTRIC_BACKUP_DIR")
	s.BackupDirGiven = backupDir != ""
	if backupDir == "" {
		backupDir = filepath.Join(s.Data, "backups")
	}
	if s.BackupDir, err = filepath.Abs(backupDir); err != nil {
		return s, invalid("ACENTRIC_BACKUP_DIR is %s, which is not a folder's path", backupDir)
	}
	if every != "off" {
		m := backupEvery.FindStringSubmatch(every)
		var ms int64
		if m != nil {
			n, _ := strconv.ParseInt(m[1], 10, 64)
			ms = n * map[string]int64{"m": 60_000, "h": 3_600_000, "d": 86_400_000}[m[2]]
		}
		if m == nil || ms < protocol.BackupEveryLeastMs || ms > protocol.BackupEveryMostMs {
			return s, invalid("ACENTRIC_BACKUP_EVERY is a time such as 30m, 24h or 7d, from 10m to a year, or off, and is %s", every)
		}
		keep, err := wholeNumber("ACENTRIC_BACKUP_KEEP", backups.DefaultKeep, protocol.BackupKeepLeast, protocol.BackupKeepMost)
		if err != nil {
			return s, err
		}
		s.Backups = &backups.Env{EveryMs: ms, Keep: keep, Bucket: bucket}
	}

	switch check := given("ACENTRIC_UPDATE_CHECK"); check {
	case "", "on":
		s.UpdateCheck = true
	case "off":
	default:
		return s, invalid("ACENTRIC_UPDATE_CHECK is on or off, and is %s", check)
	}
	if d := given("ACENTRIC_UPDATER_DIR"); d != "" {
		if s.UpdaterDir, err = filepath.Abs(d); err != nil {
			return s, invalid("ACENTRIC_UPDATER_DIR is %s, which is not a folder's path", d)
		}
	}

	s.LogFormat = given("ACENTRIC_LOG_FORMAT")
	if s.LogFormat == "" {
		s.LogFormat = "text"
	}
	if s.LogFormat != "text" && s.LogFormat != "json" {
		return s, invalid("ACENTRIC_LOG_FORMAT is text or json, and is %s", s.LogFormat)
	}
	s.LogLevel = given("ACENTRIC_LOG_LEVEL")
	if s.LogLevel == "" {
		s.LogLevel = "info"
	}
	switch s.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return s, invalid("ACENTRIC_LOG_LEVEL is debug, info, warn, error, and is %s", s.LogLevel)
	}

	if given("ACENTRIC_METRICS_PORT") != "" {
		port, err := wholeNumber("ACENTRIC_METRICS_PORT", 0, 0, 65535)
		if err != nil {
			return s, err
		}
		if port != 0 && port == s.Port {
			return s, invalid("ACENTRIC_METRICS_PORT is a port of its own: not ACENTRIC_PORT, which people reach")
		}
		s.MetricsPort = &port
	}
	s.MetricsAddr = given("ACENTRIC_METRICS_ADDR")
	if s.MetricsAddr != "" && s.MetricsPort != nil {
		return s, invalid("ACENTRIC_METRICS_ADDR and ACENTRIC_METRICS_PORT are both given: give one")
	}

	for _, each := range []struct {
		name string
		to   *time.Duration
	}{
		{"ACENTRIC_RETAIN_ARCHIVED", &s.RetainArchived},
		{"ACENTRIC_RETAIN_AUDIT", &s.RetainAudit},
		{"ACENTRIC_RETAIN_USAGE", &s.RetainUsage},
	} {
		value := given(each.name)
		if value == "" {
			continue
		}
		m := keptFor.FindStringSubmatch(value)
		var d time.Duration
		ok := false
		if m != nil {
			n, pErr := strconv.Atoi(m[1])
			if pErr == nil && n > 0 {
				if m[2] == "d" && n <= 36500 {
					d = time.Duration(n) * 24 * time.Hour
					ok = true
				} else if m[2] == "h" && n <= 36500*24 {
					d = time.Duration(n) * time.Hour
					ok = true
				}
			}
		}
		if !ok || d < time.Hour || d > 36500*24*time.Hour {
			return s, invalid("%s is how long it is kept, such as 90d or 12h, from 1h to 36500d, and is %s", each.name, value)
		}
		*each.to = d
	}

	claudeOn := given("ACENTRIC_CLAUDE")
	if claudeOn != "" && claudeOn != "on" && claudeOn != "off" {
		return s, invalid("ACENTRIC_CLAUDE is on or off, and is %s", claudeOn)
	}
	if claudeOn != "on" {
		for _, name := range []string{"ACENTRIC_CLAUDE_IDLE", "ACENTRIC_CLAUDE_SESSIONS", "ACENTRIC_CLAUDE_SDK"} {
			if given(name) != "" {
				return s, invalid("%s is for a server that has ACENTRIC_CLAUDE=on", name)
			}
		}
	} else {
		c := &claudeSettings{Idle: 2 * time.Minute}
		if idle := given("ACENTRIC_CLAUDE_IDLE"); idle != "" {
			if c.Idle, err = idleTime("ACENTRIC_CLAUDE_IDLE", idle); err != nil {
				return s, err
			}
		}
		if given("ACENTRIC_CLAUDE_SESSIONS") != "" {
			if c.MaxSessions, err = wholeNumber("ACENTRIC_CLAUDE_SESSIONS", 0, 1, 1000); err != nil {
				return s, err
			}
		}
		if sdk := given("ACENTRIC_CLAUDE_SDK"); sdk != "" {
			if c.SDK, err = filepath.Abs(sdk); err != nil {
				return s, invalid("ACENTRIC_CLAUDE_SDK is %s, which is not a folder's path", sdk)
			}
		}
		s.Claude = c
	}
	agyOn := given("ACENTRIC_ANTIGRAVITY")
	if agyOn != "" && agyOn != "on" && agyOn != "off" {
		return s, invalid("ACENTRIC_ANTIGRAVITY is on or off, and is %s", agyOn)
	}
	if agyOn != "on" {
		for _, name := range []string{"ACENTRIC_ANTIGRAVITY_IDLE", "ACENTRIC_ANTIGRAVITY_SESSIONS", "ACENTRIC_ANTIGRAVITY_BINARY"} {
			if given(name) != "" {
				return s, invalid("%s is for a server that has ACENTRIC_ANTIGRAVITY=on", name)
			}
		}
	} else {
		a := &antigravitySettings{Idle: 2 * time.Minute}
		if idle := given("ACENTRIC_ANTIGRAVITY_IDLE"); idle != "" {
			if a.Idle, err = idleTime("ACENTRIC_ANTIGRAVITY_IDLE", idle); err != nil {
				return s, err
			}
		}
		if given("ACENTRIC_ANTIGRAVITY_SESSIONS") != "" {
			if a.MaxSessions, err = wholeNumber("ACENTRIC_ANTIGRAVITY_SESSIONS", 0, 1, 1000); err != nil {
				return s, err
			}
		}
		if bin := given("ACENTRIC_ANTIGRAVITY_BINARY"); bin != "" {
			if a.Binary, err = filepath.Abs(bin); err != nil {
				return s, invalid("ACENTRIC_ANTIGRAVITY_BINARY is %s, which is not a file's path", bin)
			}
		}
		s.Antigravity = a
	}
	switch chatgpt := given("ACENTRIC_CHATGPT"); chatgpt {
	case "", "off":
	case "on":
		s.ChatGPT = true
	default:
		return s, invalid("ACENTRIC_CHATGPT is on or off, and is %s", chatgpt)
	}

	s.StorageBackend = strings.ToLower(given("ACENTRIC_STORAGE_BACKEND"))
	if s.StorageBackend != "" && s.StorageBackend != string(kit.StorageSQLite) && s.StorageBackend != string(kit.StoragePostgres) {
		return s, invalid("ACENTRIC_STORAGE_BACKEND is sqlite or postgres, and is %s", s.StorageBackend)
	}
	s.DatabaseURL = given("ACENTRIC_DATABASE_URL")
	s.DatabaseWait = 30 * time.Second
	if wait := given("ACENTRIC_DATABASE_WAIT"); wait != "" {
		d, err := time.ParseDuration(wait)
		if err != nil || d < 0 {
			return s, invalid("ACENTRIC_DATABASE_WAIT is a length of time such as 30s or 2m, and is %s", wait)
		}
		s.DatabaseWait = d
	}
	s.WorkerdBin = given("ACENTRIC_WORKERD_BIN")
	return s, nil
}

// secretKeyOf is a key from how it was given: 32 bytes, as 64 hex characters or as base64.
func secretKeyOf(name, given string) (secretKey, error) {
	var key []byte
	var err error
	if hexKey.MatchString(given) {
		key, err = hex.DecodeString(given)
	} else {
		key, err = base64.StdEncoding.DecodeString(given)
	}
	if err != nil || len(key) != 32 {
		return secretKey{}, invalid("%s is 32 bytes, as 64 hex characters or as base64", name)
	}
	sum := sha256.Sum256(key)
	return secretKey{ID: hex.EncodeToString(sum[:])[:12], Key: key}, nil
}

// idleTime is a time a plan's process with nothing to do is kept: such as 90s, 2m or 1h, from
// 10 seconds to a day.
func idleTime(name, idle string) (time.Duration, error) {
	m := shortTime.FindStringSubmatch(idle)
	var d time.Duration
	ok := false
	if m != nil {
		n, pErr := strconv.Atoi(m[1])
		if pErr == nil && n > 0 {
			switch m[2] {
			case "s":
				if n <= 86400 {
					d = time.Duration(n) * time.Second
					ok = true
				}
			case "m":
				if n <= 1440 {
					d = time.Duration(n) * time.Minute
					ok = true
				}
			case "h":
				if n <= 24 {
					d = time.Duration(n) * time.Hour
					ok = true
				}
			}
		}
	}
	if !ok || d < 10*time.Second || d > 24*time.Hour {
		return 0, invalid("%s is a time such as 90s, 2m or 1h, from 10s to a day, and is %s", name, idle)
	}
	return d, nil
}
