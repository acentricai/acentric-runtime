package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func (a *app) cmdUsage(args []string) error {
	fs := parseFlags(args)
	q := url.Values{}
	for _, k := range []string{"from", "to", "agent", "actor", "root", "account", "provider", "model", "kind", "failed", "by", "split", "tz"} {
		if v := fs.get(k); v != "" {
			q.Set(k, v)
		}
	}
	var res protocol.UsageReport
	if err := a.doJSON(http.MethodGet, "/v1/usage", q, nil, &res); err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(res)
	}
	_, _ = fmt.Fprintf(a.stdout, "calls=%d failed=%d input=%d output=%d\n",
		res.Totals.Calls, res.Totals.FailedCalls, res.Totals.Input, res.Totals.Output)
	return nil
}

func (a *app) cmdStats() error {
	var res protocol.EngineStats
	if err := a.doJSON(http.MethodGet, "/v1/stats", nil, nil, &res); err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(res)
	}
	_, _ = fmt.Fprintf(a.stdout, "version=%s actors=%d (working=%d idle=%d archived=%d) tasks=%d machines=%d/%d\n",
		res.Version, res.Actors.Total, res.Actors.Working, res.Actors.Idle, res.Actors.Archived,
		res.Tasks.Total, res.Machines.Connected.Online+res.Machines.Sandbox.Online, res.Machines.Connected.Total+res.Machines.Sandbox.Total)
	return nil
}

func (a *app) cmdKeys(args []string) error {
	if len(args) == 0 || args[0] == "list" {
		var res protocol.KeyListResponse
		if err := a.doJSON(http.MethodGet, "/v1/keys", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, k := range res.Items {
			_, _ = fmt.Fprintf(a.stdout, "%s\t%s\t%s\tscope=%s\n", k.ID, k.Name, k.Prefix, k.Scope.Kind)
		}
		return nil
	}
	sub, fs := args[0], parseFlags(args[1:])
	switch sub {
	case "create":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric keys create <name> [--scope engine|agent|actor] [--agent <a>] [--actor <id>] [--perm <p>...]")
		}
		scope := protocol.KeyScope{
			Kind:  protocol.KeyScopeKind(firstNonEmpty(fs.get("scope"), string(protocol.ScopeEngine))),
			Agent: fs.get("agent"),
			Actor: fs.get("actor"),
		}
		var perms []protocol.Permission
		for _, p := range fs.getAll("perm") {
			for _, part := range strings.Split(p, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					perms = append(perms, protocol.Permission(trimmed))
				}
			}
		}
		var res protocol.CreateKeyResponse
		if err := a.doJSON(http.MethodPost, "/v1/keys", nil, protocol.CreateKeyRequest{
			Name: fs.pos[0], Scope: scope, Permissions: perms,
		}, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Created key %s (%s)\nToken: %s\n", res.Key.ID, res.Key.Name, res.Token)
		return nil
	case "revoke":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric keys revoke <key-id>")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/keys/"+url.PathEscape(fs.pos[0]), nil, nil, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true, "revoked": fs.pos[0]})
		}
		_, _ = fmt.Fprintf(a.stdout, "Revoked key %s\n", fs.pos[0])
		return nil
	default:
		return fmt.Errorf("unknown keys subcommand %q", sub)
	}
}

func (a *app) cmdSettings(args []string) error {
	if len(args) < 2 || args[0] != "search" {
		return errors.New("usage: acentric settings search <get|set|delete>")
	}
	op, fs := args[1], parseFlags(args[2:])
	switch op {
	case "get":
		var res protocol.SearchSettings
		if err := a.doJSON(http.MethodGet, "/v1/settings/search", nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "set":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric settings search set <exa|tavily|brave> --api-key <key>")
		}
		var res protocol.SearchSettings
		if err := a.doJSON(http.MethodPut, "/v1/settings/search", nil, protocol.UpdateSearchSettingsRequest{
			Provider: fs.pos[0], APIKey: fs.get("api-key"),
		}, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "delete":
		if err := a.doJSON(http.MethodDelete, "/v1/settings/search", nil, nil, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true})
		}
		_, _ = fmt.Fprintln(a.stdout, "Cleared search settings")
		return nil
	default:
		return fmt.Errorf("unknown settings search op %q", op)
	}
}

func (a *app) cmdBackups(args []string) error {
	if len(args) == 0 || args[0] == "list" {
		var res protocol.BackupsResponse
		if err := a.doJSON(http.MethodGet, "/v1/backups", nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	}
	sub, fs := args[0], parseFlags(args[1:])
	switch sub {
	case "create":
		var res protocol.Backup
		if err := a.doJSON(http.MethodPost, "/v1/backups", nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "settings":
		if dest := fs.get("destination"); dest != "" {
			req := protocol.UpdateBackupSettingsRequest{
				Destination: dest,
				Cron:        fs.get("cron"),
				TZ:          fs.get("tz"),
			}
			if ret := fs.get("retention"); ret != "" {
				req.Retention, _ = strconv.Atoi(ret)
			}
			if dest == "local" {
				req.Local = &protocol.BackupLocalConfig{Dir: fs.get("dir")}
			}
			var res protocol.BackupSettings
			if err := a.doJSON(http.MethodPut, "/v1/backups/settings", nil, req, &res); err != nil {
				return err
			}
			return a.printJSON(res)
		}
		var res protocol.BackupSettings
		if err := a.doJSON(http.MethodGet, "/v1/backups/settings", nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	default:
		return fmt.Errorf("unknown backups subcommand %q", sub)
	}
}

func (a *app) cmdAudit(args []string) error {
	rest := args
	if len(rest) > 0 && rest[0] == "list" {
		rest = rest[1:]
	}
	fs := parseFlags(rest)
	q := url.Values{}
	if act := fs.get("action"); act != "" {
		q.Set("action", act)
	}
	if res := fs.get("resource"); res != "" {
		q.Set("resource", res)
	}
	if lim := fs.get("limit"); lim != "" {
		q.Set("limit", lim)
	}
	var out protocol.AuditEventListResponse
	if err := a.doJSON(http.MethodGet, "/v1/audit-events", q, nil, &out); err != nil {
		return err
	}
	return a.printJSON(out)
}

func (a *app) cmdUpdates(args []string) error {
	if len(args) == 0 || args[0] == "status" {
		fs := parseFlags(args)
		q := url.Values{}
		if fs.has("refresh") {
			q.Set("refresh", "true")
		}
		var res protocol.UpdatesResponse
		if err := a.doJSON(http.MethodGet, "/v1/updates", q, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	}
	sub, fs := args[0], parseFlags(args[1:])
	switch sub {
	case "apply":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric updates apply <version>")
		}
		var res protocol.UpdatesResponse
		if err := a.doJSON(http.MethodPost, "/v1/updates/request", nil, protocol.RequestUpdateBody{Version: fs.pos[0]}, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "cancel":
		var res protocol.UpdatesResponse
		if err := a.doJSON(http.MethodDelete, "/v1/updates/request", nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	default:
		return fmt.Errorf("unknown updates subcommand %q", sub)
	}
}
