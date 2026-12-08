package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

type cliConfig struct {
	Server string `json:"server"`
	Token  string `json:"token"`
}

type app struct {
	server     string
	token      string
	configPath string
	jsonOut    bool
	httpClient *http.Client
	stdout     io.Writer
	stderr     io.Writer
	stdin      io.Reader
}

func main() {
	a := &app{
		httpClient: &http.Client{Timeout: 120 * time.Second},
		stdout:     os.Stdout,
		stderr:     os.Stderr,
		stdin:      os.Stdin,
	}
	if err := a.run(os.Args[1:]); err != nil {
		if a.jsonOut {
			_ = json.NewEncoder(a.stderr).Encode(map[string]any{"error": err.Error()})
		} else {
			_, _ = fmt.Fprintf(a.stderr, "error: %v\n", err)
		}
		os.Exit(1)
	}
}

func defaultConfigPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "acentric", "credentials.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "acentric", "credentials.json")
}

func (a *app) extractGlobalFlags(args []string) []string {
	var rest []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--json":
			a.jsonOut = true
		case arg == "--server" && i+1 < len(args):
			i++
			a.server = args[i]
		case strings.HasPrefix(arg, "--server="):
			a.server = strings.TrimPrefix(arg, "--server=")
		case arg == "--token" && i+1 < len(args):
			i++
			a.token = args[i]
		case strings.HasPrefix(arg, "--token="):
			a.token = strings.TrimPrefix(arg, "--token=")
		case arg == "--config" && i+1 < len(args):
			i++
			a.configPath = args[i]
		case strings.HasPrefix(arg, "--config="):
			a.configPath = strings.TrimPrefix(arg, "--config=")
		default:
			rest = append(rest, arg)
		}
	}
	if a.configPath == "" {
		if envCfg := os.Getenv("ACENTRIC_CONFIG"); envCfg != "" {
			a.configPath = envCfg
		} else {
			a.configPath = defaultConfigPath()
		}
	}
	return rest
}

func (a *app) loadAuth() {
	if a.server == "" || a.token == "" {
		if raw, err := os.ReadFile(a.configPath); err == nil {
			var cfg cliConfig
			if json.Unmarshal(raw, &cfg) == nil {
				if a.server == "" {
					a.server = cfg.Server
				}
				if a.token == "" {
					a.token = cfg.Token
				}
			}
		}
	}
	if a.server == "" {
		if env := os.Getenv("ACENTRIC_SERVER"); env != "" {
			a.server = env
		}
	}
	if a.token == "" {
		if env := os.Getenv("ACENTRIC_TOKEN"); env != "" {
			a.token = env
		} else if env := os.Getenv("ACENTRIC_API_KEY"); env != "" {
			a.token = env
		}
	}
	a.server = strings.TrimRight(strings.TrimSpace(a.server), "/")
}

func (a *app) run(rawArgs []string) error {
	args := a.extractGlobalFlags(rawArgs)
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		a.printUsage()
		return nil
	}
	if args[0] == "--version" || args[0] == "version" {
		if a.jsonOut {
			return a.printJSON(map[string]string{"version": protocol.Version, "channel": protocol.Channel})
		}
		_, _ = fmt.Fprintf(a.stdout, "acentric %s (%s)\n", protocol.Version, protocol.Channel)
		return nil
	}

	cmd, sub := args[0], args[1:]
	switch cmd {
	case "login":
		return a.cmdLogin(sub)
	case "init":
		return a.cmdInit(sub)
	case "add":
		return a.cmdAdd(sub)
	}

	a.loadAuth()
	switch cmd {
	case "whoami":
		return a.cmdWhoAmI()
	case "deploy":
		return a.cmdDeploy(sub)
	case "providers":
		return a.cmdProviders(sub)
	case "accounts":
		return a.cmdAccounts(sub)
	case "machines":
		return a.cmdMachines(sub)
	case "sandboxes":
		return a.cmdSandboxes(sub)
	case "agents":
		return a.cmdAgents(sub)
	case "actors":
		return a.cmdActors(sub)
	case "usage":
		return a.cmdUsage(sub)
	case "stats":
		return a.cmdStats()
	case "keys":
		return a.cmdKeys(sub)
	case "settings":
		return a.cmdSettings(sub)
	case "backups":
		return a.cmdBackups(sub)
	case "audit":
		return a.cmdAudit(sub)
	case "updates":
		return a.cmdUpdates(sub)
	default:
		return fmt.Errorf("unknown command %q (run `acentric --help`)", cmd)
	}
}

func (a *app) printUsage() {
	_, _ = fmt.Fprintln(a.stdout, `acentric — CLI for the Acentric runtime

Global flags:
  --server <url>     Engine base URL (or ACENTRIC_SERVER)
  --token <key>      API key Bearer token (or ACENTRIC_TOKEN / ACENTRIC_API_KEY)
  --config <path>    Credentials file path (default ~/.config/acentric/credentials.json)
  --json             Emit machine-readable JSON

Commands:
  login              Store server URL and API key locally
  whoami             Print current authenticated principal
  init [dir]         Scaffold a new Acentric agents project
  add <name>         Add a new starter agent to acentric.json
  deploy [agent...]  Bundle and deploy agents from acentric.json
  providers          List or inspect LLM providers
  accounts           Manage LLM provider accounts
  machines           Manage connected machines, commands, files, and upgrades
  sandboxes          Manage sandbox providers, accounts, templates, and sandboxes
  agents             Manage deployed agents and agent secrets
  actors             Create, message, follow (SSE), and control durable actors
  usage              Query aggregated model usage and raw call logs
  stats              Show live engine actor, task, and machine stats
  keys               Manage scoped API keys
  settings           Manage server settings (search)
  backups            Configure and trigger database + blob backups
  audit              Query immutable control-plane audit events
  updates            Check, request, or cancel server updates`)
}

// --- Auth commands ---

func (a *app) cmdLogin(args []string) error {
	fs := parseFlags(args)
	srvURL := firstNonEmpty(fs.get("url"), fs.get("server"), a.server)
	tok := firstNonEmpty(fs.get("token"), a.token)
	if srvURL == "" || tok == "" {
		return errors.New("usage: acentric login --url <server-url> --token <api-key>")
	}
	srvURL = strings.TrimRight(strings.TrimSpace(srvURL), "/")
	if err := os.MkdirAll(filepath.Dir(a.configPath), 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(cliConfig{Server: srvURL, Token: tok}, "", "  ")
	if err := os.WriteFile(a.configPath, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(map[string]any{"ok": true, "server": srvURL, "config": a.configPath})
	}
	_, _ = fmt.Fprintf(a.stdout, "Saved credentials for %s to %s\n", srvURL, a.configPath)
	return nil
}

func (a *app) cmdWhoAmI() error {
	var p protocol.Principal
	if err := a.doJSON(http.MethodGet, "/v1/me", nil, nil, &p); err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(p)
	}
	if p.Kind == protocol.PrincipalOwner {
		_, _ = fmt.Fprintf(a.stdout, "owner %s (session %s)\n", p.Email, p.Session)
		return nil
	}
	scopeKind := ""
	if p.Scope != nil {
		scopeKind = string(p.Scope.Kind)
	}
	_, _ = fmt.Fprintf(a.stdout, "key %s (%s, scope=%s)\n", p.ID, p.Name, scopeKind)
	return nil
}

// --- HTTP / SSE / Binary Helpers ---

func (a *app) requireServer() error {
	if a.server == "" {
		return errors.New("server URL not configured; run `acentric login --url <url> --token <key>` or pass --server")
	}
	return nil
}

func (a *app) buildURL(path string, q url.Values) (string, error) {
	if err := a.requireServer(); err != nil {
		return "", err
	}
	u := a.server + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u, nil
}

func (a *app) doJSON(method, path string, q url.Values, body any, out any) error {
	u, err := a.buildURL(path, q)
	if err != nil {
		return err
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, respBytes)
	}
	if out != nil && len(respBytes) > 0 {
		return json.Unmarshal(respBytes, out)
	}
	return nil
}

func (a *app) doRaw(method, path string, q url.Values, body []byte) ([]byte, http.Header, error) {
	u, err := a.buildURL(path, q)
	if err != nil {
		return nil, nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, u, reader)
	if err != nil {
		return nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.Header, parseAPIError(resp.StatusCode, data)
	}
	return data, resp.Header, nil
}

func (a *app) followActorSSE(actorID, after string, stopOnIdle, waitForTurn bool) error {
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	u, err := a.buildURL("/v1/actors/"+url.PathEscape(actorID)+"/events", q)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return parseAPIError(resp.StatusCode, b)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 16<<20)
	var eventName string
	var dataLines []string
	sawActivity := false

	flush := func() bool {
		if len(dataLines) == 0 {
			eventName = ""
			return false
		}
		raw := strings.Join(dataLines, "\n")
		evType := eventName
		if evType == "" {
			evType = "message"
		}
		eventName = ""
		dataLines = nil

		var parsed map[string]any
		_ = json.Unmarshal([]byte(raw), &parsed)
		if evType == "message" {
			sawActivity = true
		}
		if a.jsonOut {
			if parsed != nil {
				if _, ok := parsed["type"]; !ok {
					parsed["type"] = evType
				}
				b, _ := json.Marshal(parsed)
				_, _ = fmt.Fprintln(a.stdout, string(b))
			} else {
				_, _ = fmt.Fprintln(a.stdout, raw)
			}
		} else {
			_, _ = fmt.Fprintf(a.stdout, "[%s] %s\n", evType, raw)
		}
		if stopOnIdle && evType == "status" && parsed != nil {
			st, _ := parsed["status"].(string)
			pending, _ := parsed["pendingInputs"].(float64)
			if st == "working" {
				sawActivity = true
			}
			if (st == "idle" && pending == 0 && (!waitForTurn || sawActivity)) || st == "archived" {
				return true
			}
		}
		return false
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if flush() {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimLeft(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flush()
	return scanner.Err()
}

func parseAPIError(status int, body []byte) error {
	var env protocol.ErrorEnvelope
	if json.Unmarshal(body, &env) == nil && env.Error.Code != "" {
		return fmt.Errorf("%s (%d): %s", env.Error.Code, status, env.Error.Message)
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return fmt.Errorf("HTTP %d: %s", status, msg)
}

func (a *app) printJSON(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// --- Lightweight Flag Parser (supports flags anywhere in subcommand args) ---

type parsedFlags struct {
	values map[string][]string
	bools  map[string]bool
	pos    []string
}

func parseFlags(args []string) *parsedFlags {
	pf := &parsedFlags{
		values: make(map[string][]string),
		bools:  make(map[string]bool),
	}
	boolOnly := map[string]bool{
		"force": true, "default": true, "dry-run": true, "no-activate": true,
		"all": true, "all-agents": true, "follow": true, "refresh": true, "quiet": true, "running": true,
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pf.pos = append(pf.pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "--") && len(arg) > 2 {
			body := arg[2:]
			if k, v, ok := strings.Cut(body, "="); ok {
				pf.values[k] = append(pf.values[k], v)
				pf.bools[k] = v != "false" && v != "0"
			} else if boolOnly[body] {
				pf.bools[body] = true
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				i++
				pf.values[body] = append(pf.values[body], args[i])
				pf.bools[body] = true
			} else {
				pf.bools[body] = true
			}
			continue
		}
		pf.pos = append(pf.pos, arg)
	}
	return pf
}

func (pf *parsedFlags) get(name string) string {
	vals := pf.values[name]
	if len(vals) == 0 {
		return ""
	}
	return vals[len(vals)-1]
}

func (pf *parsedFlags) getAll(name string) []string {
	return pf.values[name]
}

func (pf *parsedFlags) has(name string) bool {
	return pf.bools[name] || len(pf.values[name]) > 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
