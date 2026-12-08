package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// --- Providers & Accounts ---

func (a *app) cmdProviders(args []string) error {
	if len(args) == 0 || args[0] == "list" {
		var res protocol.ProviderListResponse
		if err := a.doJSON(http.MethodGet, "/v1/providers", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, p := range res.Items {
			_, _ = fmt.Fprintf(a.stdout, "%s\t%s\tauth=%s\tdefault=%s\n", p.ID, p.Name, p.Auth.Type, p.DefaultModel)
		}
		return nil
	}
	if args[0] == "get" && len(args) >= 2 {
		var res protocol.Provider
		if err := a.doJSON(http.MethodGet, "/v1/providers/"+url.PathEscape(args[1]), nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	}
	return errors.New("usage: acentric providers [list | get <provider>]")
}

func (a *app) cmdAccounts(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: acentric accounts <list|add|default|remove>")
	}
	sub, rest := args[0], args[1:]
	fs := parseFlags(rest)
	switch sub {
	case "list":
		q := url.Values{}
		if p := fs.get("provider"); p != "" {
			q.Set("provider", p)
		}
		var res protocol.AccountListResponse
		if err := a.doJSON(http.MethodGet, "/v1/accounts", q, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, acc := range res.Items {
			def := ""
			if acc.Default {
				def = " (default)"
			}
			_, _ = fmt.Fprintf(a.stdout, "%s\t%s\t%s%s\n", acc.ID, acc.Provider, acc.Name, def)
		}
		return nil
	case "add":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric accounts add <provider> <name> --api-key <key> [--base-url <url>] [--default]")
		}
		apiKey := fs.get("api-key")
		if apiKey == "" {
			b, _ := io.ReadAll(a.stdin)
			apiKey = strings.TrimSpace(string(b))
		}
		req := protocol.CreateAccountRequest{
			Provider: fs.pos[0],
			Name:     fs.pos[1],
			APIKey:   apiKey,
			Default:  fs.has("default"),
		}
		if bu := fs.get("base-url"); bu != "" {
			req.BaseURL = &bu
		}
		var res protocol.Account
		if err := a.doJSON(http.MethodPost, "/v1/accounts", nil, req, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Added account %s (%s / %s)\n", res.ID, res.Provider, res.Name)
		return nil
	case "default":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric accounts default <account>")
		}
		t := true
		var res protocol.Account
		if err := a.doJSON(http.MethodPatch, "/v1/accounts/"+url.PathEscape(fs.pos[0]), nil, protocol.UpdateAccountRequest{Default: &t}, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Set %s as default for %s\n", res.Name, res.Provider)
		return nil
	case "remove":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric accounts remove <account>")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/accounts/"+url.PathEscape(fs.pos[0]), nil, nil, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[0]})
		}
		_, _ = fmt.Fprintf(a.stdout, "Removed account %s\n", fs.pos[0])
		return nil
	default:
		return fmt.Errorf("unknown accounts subcommand %q", sub)
	}
}

// --- Machines ---

func (a *app) cmdMachines(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: acentric machines <add|list|get|exec|read|write|upgrade|remove>")
	}
	sub, rest := args[0], args[1:]
	fs := parseFlags(rest)
	switch sub {
	case "add":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric machines add <name> --agent <agent>... | --all-agents")
		}
		agents, err := agentsFlags(fs, true)
		if err != nil {
			return err
		}
		var res protocol.MachineTokenResponse
		if err := a.doJSON(http.MethodPost, "/v1/machines", nil, protocol.CreateMachineRequest{Name: fs.pos[0], Agents: agents}, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		// What is run on the computer that is to be the machine: install the machine program,
		// enrol it with its token, and connect it, in the background ([MACH-020]).
		minutes := max(0, (res.ExpiresAt-time.Now().UnixMilli()+30_000)/60_000)
		forWhom := "every agent"
		if !agents.All {
			forWhom = strings.Join(fs.getAll("agent"), ", ")
		}
		_, _ = fmt.Fprintf(a.stdout, "Added the machine %s (%s), for %s.\n\nOn the computer it is, run:\n\n", res.Machine.Name, res.Machine.ID, forWhom)
		_, _ = fmt.Fprintf(a.stdout, "  curl -fsSL %s/install.sh | sh\n", a.server)
		_, _ = fmt.Fprintf(a.stdout, "  acentric-machine enrol --server %s --id %s --token %s\n", a.server, res.Machine.ID, res.Token)
		_, _ = fmt.Fprintf(a.stdout, "  acentric-machine connect\n\n")
		_, _ = fmt.Fprintf(a.stdout, "They install the machine program, enrol it, and connect it in the background: `acentric-machine disconnect` disconnects it. The token works once, for %d minutes.\n", minutes)
		return nil
	case "list":
		q := url.Values{}
		if k := fs.get("kind"); k != "" {
			q.Set("kind", k)
		}
		if agents := fs.getAll("agent"); len(agents) > 0 {
			q.Set("agent", strings.Join(agents, ","))
		}
		if actors := fs.getAll("actor"); len(actors) > 0 {
			q.Set("actor", strings.Join(actors, ","))
		}
		if n := fs.get("name"); n != "" {
			q.Set("name", n)
		}
		var res protocol.MachineListResponse
		if err := a.doJSON(http.MethodGet, "/v1/machines", q, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, m := range res.Items {
			_, _ = fmt.Fprintf(a.stdout, "%s\t%s\tkind=%s\tonline=%v\n", m.ID, m.Name, m.Kind, m.Online)
		}
		return nil
	case "get":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric machines get <machine>")
		}
		var res protocol.Machine
		if err := a.doJSON(http.MethodGet, "/v1/machines/"+url.PathEscape(fs.pos[0]), nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "exec":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric machines exec <machine> <command...> [--cwd <dir>] [--timeout <s>] [--wait <s>]")
		}
		req := protocol.RunMachineCommandRequest{
			Command: strings.Join(fs.pos[1:], " "),
			Cwd:     fs.get("cwd"),
		}
		if t := fs.get("timeout"); t != "" {
			req.Timeout, _ = strconv.Atoi(t)
		}
		if t := fs.get("wait"); t != "" {
			wait, err := strconv.Atoi(t)
			if err != nil {
				return errors.New("--wait is a number of seconds")
			}
			req.Wait = &wait
		}
		var res protocol.MachineCommand
		if err := a.doJSON(http.MethodPost, "/v1/machines/"+url.PathEscape(fs.pos[0])+"/commands", nil, req, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		if res.Status == "starting" || res.Status == "running" {
			if res.Output != nil && *res.Output != "" {
				_, _ = fmt.Fprintln(a.stdout, *res.Output)
			}
			where := ""
			if res.Log != "" {
				where = " Its output is in " + res.Log + " there."
			}
			_, _ = fmt.Fprintf(a.stderr, "%s is still running on the machine.%s\n", res.ID, where)
			return nil
		}
		if res.Tail != "" {
			_, _ = fmt.Fprintln(a.stdout, res.Tail)
		}
		return nil
	case "read":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric machines read <machine> <path>")
		}
		q := url.Values{"path": {fs.pos[1]}}
		if from := fs.get("from"); from != "" {
			q.Set("from", from)
		}
		if max := fs.get("max"); max != "" {
			q.Set("max", max)
		}
		data, hdr, err := a.doRaw(http.MethodGet, "/v1/machines/"+url.PathEscape(fs.pos[0])+"/files", q, nil)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"path": fs.pos[1], "size": hdr.Get("x-file-size"), "content": string(data)})
		}
		_, err = a.stdout.Write(data)
		return err
	case "write":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric machines write <machine> <path> [--content <str>]")
		}
		var payload []byte
		if c := fs.get("content"); c != "" {
			payload = []byte(c)
		} else {
			var err error
			payload, err = io.ReadAll(a.stdin)
			if err != nil {
				return err
			}
		}
		q := url.Values{"path": {fs.pos[1]}}
		if from := fs.get("from"); from != "" {
			q.Set("from", from)
		}
		raw, _, err := a.doRaw(http.MethodPut, "/v1/machines/"+url.PathEscape(fs.pos[0])+"/files", q, payload)
		if err != nil {
			return err
		}
		if a.jsonOut {
			_, _ = fmt.Fprintln(a.stdout, string(raw))
			return nil
		}
		_, _ = fmt.Fprintf(a.stdout, "Wrote %d bytes to %s\n", len(payload), fs.pos[1])
		return nil
	case "upgrade":
		if fs.has("all") || len(fs.pos) == 0 {
			var res protocol.BulkMachineUpgradeResponse
			if err := a.doJSON(http.MethodPost, "/v1/machines/upgrade", nil, nil, &res); err != nil {
				return err
			}
			if a.jsonOut {
				return a.printJSON(res)
			}
			for _, it := range res.Items {
				_, _ = fmt.Fprintf(a.stdout, "%s\t%s\t%s -> %s\n", it.Name, it.Status, it.FromVersion, it.ToVersion)
			}
			return nil
		}
		var res protocol.MachineUpdate
		if err := a.doJSON(http.MethodPost, "/v1/machines/"+url.PathEscape(fs.pos[0])+"/upgrade", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "%s: %s (%s -> %s)\n", res.Name, res.Status, res.FromVersion, res.ToVersion)
		return nil
	case "remove":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric machines remove <machine> [--force]")
		}
		q := url.Values{}
		if fs.has("force") {
			q.Set("force", "true")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/machines/"+url.PathEscape(fs.pos[0]), q, nil, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[0]})
		}
		_, _ = fmt.Fprintf(a.stdout, "Removed machine %s. Its program is still on that computer: `acentric-machine disconnect` stops it there, and `curl -fsSL %s/install.sh | sh -s -- --uninstall` removes it.\n", fs.pos[0], a.server)
		return nil
	default:
		return fmt.Errorf("unknown machines subcommand %q", sub)
	}
}

// --- Sandboxes ---

func (a *app) cmdSandboxes(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: acentric sandboxes <providers|accounts|templates|create|start|stop>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "providers":
		var res protocol.SandboxProviderListResponse
		if err := a.doJSON(http.MethodGet, "/v1/sandbox-providers", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, p := range res.Items {
			_, _ = fmt.Fprintf(a.stdout, "%s\t%s\tauth=%s\ttemplates=%s\n", p.ID, p.Name, p.Auth, p.Templates)
		}
		return nil
	case "accounts":
		return a.cmdSandboxAccounts(rest)
	case "templates":
		return a.cmdSandboxTemplates(rest)
	case "create":
		fs := parseFlags(rest)
		req := protocol.CreateSandboxRequest{
			Account:  fs.get("account"),
			Name:     fs.get("name"),
			Template: fs.get("template"),
			Size:     protocol.SandboxSizeSpec{Preset: fs.get("preset")},
		}
		if v := fs.get("vcpu"); v != "" {
			req.Size.VCPU, _ = strconv.Atoi(v)
		}
		if v := fs.get("memory"); v != "" {
			req.Size.MemoryGB, _ = strconv.Atoi(v)
		}
		if v := fs.get("idle"); v != "" {
			req.IdleTimeoutSeconds, _ = strconv.Atoi(v)
		}
		if v := fs.get("wait"); v != "" {
			wait, err := strconv.Atoi(v)
			if err != nil {
				return errors.New("--wait is a number of seconds")
			}
			req.Wait = &wait
		}
		agents, err := agentsFlags(fs, false)
		if err != nil {
			return err
		}
		req.Agents = agents
		var res protocol.Machine
		if err := a.doJSON(http.MethodPost, "/v1/sandboxes", nil, req, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Created sandbox %s (%s)\n", res.Name, res.ID)
		return nil
	case "start":
		fs := parseFlags(rest)
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric sandboxes start <machine>")
		}
		var res protocol.Machine
		if err := a.doJSON(http.MethodPost, "/v1/machines/"+url.PathEscape(fs.pos[0])+"/start", nil, protocol.StartSandboxRequest{Wait: 10}, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Started sandbox %s (online=%v)\n", res.Name, res.Online)
		return nil
	case "stop":
		fs := parseFlags(rest)
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric sandboxes stop <machine>")
		}
		var res protocol.Machine
		if err := a.doJSON(http.MethodPost, "/v1/machines/"+url.PathEscape(fs.pos[0])+"/stop", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Stopped sandbox %s\n", res.Name)
		return nil
	default:
		return fmt.Errorf("unknown sandboxes subcommand %q", sub)
	}
}

func (a *app) cmdSandboxAccounts(args []string) error {
	if len(args) == 0 || args[0] == "list" {
		var res protocol.SandboxAccountListResponse
		if err := a.doJSON(http.MethodGet, "/v1/sandbox-accounts", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, acc := range res.Items {
			_, _ = fmt.Fprintf(a.stdout, "%s\t%s\t%s\tsandboxes=%d\n", acc.ID, acc.Provider, acc.Name, acc.Sandboxes)
		}
		return nil
	}
	sub, rest := args[0], args[1:]
	fs := parseFlags(rest)
	switch sub {
	case "add":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric sandboxes accounts add <provider> <name> [--api-key <key>]")
		}
		var res protocol.SandboxAccount
		if err := a.doJSON(http.MethodPost, "/v1/sandbox-accounts", nil, protocol.CreateSandboxAccountRequest{
			Provider: fs.pos[0], Name: fs.pos[1], APIKey: fs.get("api-key"),
		}, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Added sandbox account %s (%s)\n", res.Name, res.ID)
		return nil
	case "remove":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric sandboxes accounts remove <account>")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/sandbox-accounts/"+url.PathEscape(fs.pos[0]), nil, nil, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[0]})
		}
		_, _ = fmt.Fprintf(a.stdout, "Removed sandbox account %s\n", fs.pos[0])
		return nil
	default:
		return fmt.Errorf("unknown sandboxes accounts subcommand %q", sub)
	}
}

func (a *app) cmdSandboxTemplates(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: acentric sandboxes templates <list|create|rebuild|delete>")
	}
	sub, rest := args[0], args[1:]
	fs := parseFlags(rest)
	switch sub {
	case "list":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric sandboxes templates list <account>")
		}
		var res protocol.SandboxTemplateListResponse
		if err := a.doJSON(http.MethodGet, "/v1/sandbox-accounts/"+url.PathEscape(fs.pos[0])+"/templates", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, t := range res.Items {
			_, _ = fmt.Fprintf(a.stdout, "%s\t%s\tstatus=%s\tbase=%v\n", t.ID, t.Name, t.Status, t.Base)
		}
		return nil
	case "create":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric sandboxes templates create <account> <name> --script <script> | --image <image>")
		}
		var res protocol.SandboxTemplate
		if err := a.doJSON(http.MethodPost, "/v1/sandbox-accounts/"+url.PathEscape(fs.pos[0])+"/templates", nil, protocol.CreateSandboxTemplateRequest{
			Name: fs.pos[1], Script: fs.get("script"), Image: fs.get("image"),
		}, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Template %s (%s): %s\n", res.Name, res.ID, res.Status)
		return nil
	case "rebuild":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric sandboxes templates rebuild <account> <template>")
		}
		var res protocol.SandboxTemplate
		if err := a.doJSON(http.MethodPost, "/v1/sandbox-accounts/"+url.PathEscape(fs.pos[0])+"/templates/"+url.PathEscape(fs.pos[1])+"/rebuild", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Rebuilt template %s: %s\n", res.Name, res.Status)
		return nil
	case "delete":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric sandboxes templates delete <account> <template>")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/sandbox-accounts/"+url.PathEscape(fs.pos[0])+"/templates/"+url.PathEscape(fs.pos[1]), nil, nil, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[1]})
		}
		_, _ = fmt.Fprintf(a.stdout, "Deleted template %s\n", fs.pos[1])
		return nil
	default:
		return fmt.Errorf("unknown sandboxes templates subcommand %q", sub)
	}
}

// agentsFlags is the agents a machine is for, from `--agent <agent>`, once for each, or
// `--all-agents`: nil when neither is given and they are not needed.
func agentsFlags(fs *parsedFlags, needed bool) (*protocol.MachineAgents, error) {
	named := fs.getAll("agent")
	all := fs.has("all-agents")
	switch {
	case all && len(named) > 0:
		return nil, errors.New("say which agents the machine is for: `--agent <agent>`, once for each, or `--all-agents`, not both")
	case all:
		return protocol.AllAgents(), nil
	case len(named) > 0:
		return &protocol.MachineAgents{IDs: named}, nil
	case needed:
		return nil, errors.New("say which agents the machine is for: `--agent <agent>`, once for each, or `--all-agents`")
	}
	return nil, nil
}
