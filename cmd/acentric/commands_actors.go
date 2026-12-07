package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// --- Agents ---

func (a *app) cmdAgents(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: acentric agents <list|get|activate|delete|secrets>")
	}
	sub, rest := args[0], args[1:]
	fs := parseFlags(rest)
	switch sub {
	case "list":
		var res protocol.AgentListResponse
		if err := a.doJSON(http.MethodGet, "/v1/agents", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, ag := range res.Items {
			_, _ = fmt.Fprintf(a.stdout, "%s\t%s\tactive=v%d\tlatest=v%d\n", ag.ID, ag.Name, ag.ActiveDeployment.Version, ag.LatestDeployment.Version)
		}
		return nil
	case "get":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric agents get <agent>")
		}
		var res protocol.Agent
		if err := a.doJSON(http.MethodGet, "/v1/agents/"+url.PathEscape(fs.pos[0]), nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "activate":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric agents activate <agent> <version>")
		}
		ver, err := strconv.Atoi(fs.pos[1])
		if err != nil {
			return fmt.Errorf("invalid version %q", fs.pos[1])
		}
		var res protocol.Agent
		if err := a.doJSON(http.MethodPatch, "/v1/agents/"+url.PathEscape(fs.pos[0]), nil, protocol.UpdateAgentRequest{ActiveVersion: ver}, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Activated %s v%d\n", res.Name, res.ActiveDeployment.Version)
		return nil
	case "delete":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric agents delete <agent> [--force]")
		}
		q := url.Values{}
		if fs.has("force") {
			q.Set("force", "true")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/agents/"+url.PathEscape(fs.pos[0]), q, nil, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[0]})
		}
		_, _ = fmt.Fprintf(a.stdout, "Deleted agent %s\n", fs.pos[0])
		return nil
	case "secrets":
		return a.cmdAgentSecrets(rest)
	default:
		return fmt.Errorf("unknown agents subcommand %q", sub)
	}
}

func (a *app) cmdAgentSecrets(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: acentric agents secrets <list|set|delete> <agent> [name] [value]")
	}
	op, rest := args[0], args[1:]
	fs := parseFlags(rest)
	switch op {
	case "list":
		var res protocol.SecretListResponse
		if err := a.doJSON(http.MethodGet, "/v1/agents/"+url.PathEscape(fs.pos[0])+"/secrets", nil, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, s := range res.Items {
			_, _ = fmt.Fprintln(a.stdout, s.Name)
		}
		return nil
	case "set":
		if len(fs.pos) < 3 {
			return errors.New("usage: acentric agents secrets set <agent> <name> <value>")
		}
		if err := a.doJSON(http.MethodPut, "/v1/agents/"+url.PathEscape(fs.pos[0])+"/secrets/"+url.PathEscape(fs.pos[1]), nil, protocol.SetSecretRequest{Value: fs.pos[2]}, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true, "secret": fs.pos[1]})
		}
		_, _ = fmt.Fprintf(a.stdout, "Set secret %s on %s\n", fs.pos[1], fs.pos[0])
		return nil
	case "delete":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric agents secrets delete <agent> <name>")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/agents/"+url.PathEscape(fs.pos[0])+"/secrets/"+url.PathEscape(fs.pos[1]), nil, nil, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[1]})
		}
		_, _ = fmt.Fprintf(a.stdout, "Deleted secret %s on %s\n", fs.pos[1], fs.pos[0])
		return nil
	default:
		return fmt.Errorf("unknown secrets op %q", op)
	}
}

// --- Actors ---

func (a *app) cmdActors(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: acentric actors <create|list|get|update|send|follow|messages|tasks|store|secrets|mcps|env|interrupt|abort|retry|compact|archive|unarchive|delete>")
	}
	sub, rest := args[0], args[1:]
	fs := parseFlags(rest)
	switch sub {
	case "create":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric actors create <agent> --provider <p> --model <m> [--reasoning <r>] ...")
		}
		reasoning := protocol.Reasoning(firstNonEmpty(fs.get("reasoning"), string(protocol.ReasoningMedium)))
		req := protocol.CreateActorRequest{
			Model: protocol.ActorModel{
				Provider:  fs.get("provider"),
				ID:        fs.get("model"),
				Reasoning: reasoning,
			},
		}
		if n := fs.get("name"); n != "" {
			req.Name = &n
		}
		if ext := fs.get("external-id"); ext != "" {
			req.ExternalID = &ext
		}
		if v := fs.get("version"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return fmt.Errorf("invalid --version %q", v)
			}
			req.Version = &n
		}
		if cfg := fs.get("configuration"); cfg != "" {
			if err := json.Unmarshal([]byte(cfg), &req.Configuration); err != nil {
				return fmt.Errorf("invalid --configuration JSON: %w", err)
			}
		}
		if mid := fs.get("machine"); mid != "" {
			req.Machine = &protocol.CreateActorMachine{
				ID:  mid,
				Cwd: firstNonEmpty(fs.get("cwd"), "/"),
				Env: parseKVMap(fs.getAll("env")),
			}
		}
		if secs := parseKVMap(fs.getAll("secret")); len(secs) > 0 {
			req.Secrets = secs
		}
		if accs := parseKVMap(fs.getAll("account")); len(accs) > 0 {
			req.Accounts = accs
		}
		var res protocol.CreateActorResponse
		if err := a.doJSON(http.MethodPost, "/v1/agents/"+url.PathEscape(fs.pos[0])+"/actors", nil, req, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Actor %s (created=%v, status=%s)\n", res.Actor.ID, res.Created, res.Actor.Status)
		return nil
	case "list":
		q := url.Values{}
		if ag := fs.get("agent"); ag != "" {
			q.Set("agent", ag)
		}
		if st := fs.get("status"); st != "" {
			q.Set("status", st)
		}
		var res protocol.ActorListResponse
		if err := a.doJSON(http.MethodGet, "/v1/actors", q, nil, &res); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		for _, ac := range res.Items {
			_, _ = fmt.Fprintf(a.stdout, "%s\t%s\t%s\t%s/%s\n", ac.ID, ac.Agent, ac.Status, ac.Model.Provider, ac.Model.ID)
		}
		return nil
	case "get":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric actors get <actor>")
		}
		var res protocol.Actor
		if err := a.doJSON(http.MethodGet, "/v1/actors/"+url.PathEscape(fs.pos[0]), nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "update":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric actors update <actor> [--name <n>] [--provider <p>] [--model <m>] [--reasoning <r>]")
		}
		body := map[string]any{}
		if n := fs.get("name"); n != "" {
			body["name"] = n
		}
		modelPatch := map[string]any{}
		if p := fs.get("provider"); p != "" {
			modelPatch["provider"] = p
		}
		if m := fs.get("model"); m != "" {
			modelPatch["id"] = m
		}
		if r := fs.get("reasoning"); r != "" {
			modelPatch["reasoning"] = r
		}
		if len(modelPatch) > 0 {
			body["model"] = modelPatch
		}
		if cfg := fs.get("configuration"); cfg != "" {
			body["configuration"] = json.RawMessage(cfg)
		}
		var res protocol.Actor
		if err := a.doJSON(http.MethodPatch, "/v1/actors/"+url.PathEscape(fs.pos[0]), nil, body, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "send":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric actors send <actor> --type <type> --payload <json> [--external-id <id>] [--follow]")
		}
		actorID := fs.pos[0]
		inType := firstNonEmpty(fs.get("type"), "message")
		rawPayload := firstNonEmpty(fs.get("payload"), "{}")
		if !json.Valid([]byte(rawPayload)) {
			return fmt.Errorf("invalid --payload JSON: %s", rawPayload)
		}
		req := protocol.SendInputRequest{
			Type:    inType,
			Payload: json.RawMessage(rawPayload),
		}
		if ext := fs.get("external-id"); ext != "" {
			req.ExternalID = &ext
		}
		var res protocol.SendInputResponse
		if err := a.doJSON(http.MethodPost, "/v1/actors/"+url.PathEscape(actorID)+"/inputs", nil, req, &res); err != nil {
			return err
		}
		if fs.has("follow") {
			return a.followActorSSE(actorID, fs.get("after"), true, true)
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		_, _ = fmt.Fprintf(a.stdout, "Queued input %s (status=%s)\n", res.Input.ID, res.Status)
		return nil
	case "follow":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric actors follow <actor> [--after <seq>]")
		}
		return a.followActorSSE(fs.pos[0], fs.get("after"), true, false)
	case "messages":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric actors messages <actor>")
		}
		var res protocol.MessageListResponse
		if err := a.doJSON(http.MethodGet, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/messages", nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "tasks":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric actors tasks <actor> [--running]")
		}
		q := url.Values{}
		if fs.has("running") {
			q.Set("running", "true")
		}
		var res protocol.TaskListResponse
		if err := a.doJSON(http.MethodGet, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/tasks", q, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "store":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric actors store <actor>")
		}
		var res protocol.StoreListResponse
		if err := a.doJSON(http.MethodGet, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/store", nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "secrets":
		return a.cmdActorSecrets(rest)
	case "mcps":
		return a.cmdActorMCPs(rest)
	case "env":
		return a.cmdActorEnv(rest)
	case "interrupt", "abort", "retry", "compact", "archive", "unarchive":
		if len(fs.pos) < 1 {
			return fmt.Errorf("usage: acentric actors %s <actor>", sub)
		}
		var out any
		if err := a.doJSON(http.MethodPost, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/"+sub, nil, nil, &out); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(out)
		}
		_, _ = fmt.Fprintf(a.stdout, "actor %s: %s ok\n", fs.pos[0], sub)
		return nil
	case "delete":
		if len(fs.pos) < 1 {
			return errors.New("usage: acentric actors delete <actor> [--force]")
		}
		q := url.Values{}
		if fs.has("force") {
			q.Set("force", "true")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/actors/"+url.PathEscape(fs.pos[0]), q, nil, nil); err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[0]})
		}
		_, _ = fmt.Fprintf(a.stdout, "Deleted actor %s\n", fs.pos[0])
		return nil
	default:
		return fmt.Errorf("unknown actors subcommand %q", sub)
	}
}

func (a *app) cmdActorSecrets(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: acentric actors secrets <list|set|delete> <actor> [name] [value]")
	}
	op, fs := args[0], parseFlags(args[1:])
	switch op {
	case "list":
		var res protocol.SecretListResponse
		if err := a.doJSON(http.MethodGet, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/secrets", nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "set":
		if len(fs.pos) < 3 {
			return errors.New("usage: acentric actors secrets set <actor> <name> <value>")
		}
		if err := a.doJSON(http.MethodPut, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/secrets/"+url.PathEscape(fs.pos[1]), nil, protocol.SetSecretRequest{Value: fs.pos[2]}, nil); err != nil {
			return err
		}
		return a.printJSON(map[string]any{"ok": true, "secret": fs.pos[1]})
	case "delete":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric actors secrets delete <actor> <name>")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/secrets/"+url.PathEscape(fs.pos[1]), nil, nil, nil); err != nil {
			return err
		}
		return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[1]})
	default:
		return fmt.Errorf("unknown actors secrets op %q", op)
	}
}

func (a *app) cmdActorMCPs(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: acentric actors mcps <list|set|delete> <actor> [name] [--url <url>]")
	}
	op, fs := args[0], parseFlags(args[1:])
	switch op {
	case "list":
		var res protocol.ActorMCPListResponse
		if err := a.doJSON(http.MethodGet, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/mcps", nil, nil, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "set":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric actors mcps set <actor> <name> --url <url> [--header K=V]")
		}
		req := protocol.UpsertMCPRequest{
			URL:     fs.get("url"),
			Headers: parseKVMap(fs.getAll("header")),
		}
		if desc := fs.get("description"); desc != "" {
			req.Description = &desc
		}
		var res protocol.ActorMCP
		if err := a.doJSON(http.MethodPut, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/mcps/"+url.PathEscape(fs.pos[1]), nil, req, &res); err != nil {
			return err
		}
		return a.printJSON(res)
	case "delete":
		if len(fs.pos) < 2 {
			return errors.New("usage: acentric actors mcps delete <actor> <name>")
		}
		if err := a.doJSON(http.MethodDelete, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/mcps/"+url.PathEscape(fs.pos[1]), nil, nil, nil); err != nil {
			return err
		}
		return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[1]})
	default:
		return fmt.Errorf("unknown actors mcps op %q", op)
	}
}

func (a *app) cmdActorEnv(args []string) error {
	if len(args) < 3 {
		return errors.New("usage: acentric actors env <set|delete> <actor> <name> [value]")
	}
	op, fs := args[0], parseFlags(args[1:])
	switch op {
	case "set":
		if len(fs.pos) < 3 {
			return errors.New("usage: acentric actors env set <actor> <name> <value>")
		}
		if err := a.doJSON(http.MethodPut, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/env/"+url.PathEscape(fs.pos[1]), nil, protocol.SetSecretRequest{Value: fs.pos[2]}, nil); err != nil {
			return err
		}
		return a.printJSON(map[string]any{"ok": true, "env": fs.pos[1]})
	case "delete":
		if err := a.doJSON(http.MethodDelete, "/v1/actors/"+url.PathEscape(fs.pos[0])+"/env/"+url.PathEscape(fs.pos[1]), nil, nil, nil); err != nil {
			return err
		}
		return a.printJSON(map[string]any{"ok": true, "deleted": fs.pos[1]})
	default:
		return fmt.Errorf("unknown actors env op %q", op)
	}
}

func parseKVMap(pairs []string) map[string]string {
	if len(pairs) == 0 {
		return nil
	}
	out := make(map[string]string, len(pairs))
	for _, p := range pairs {
		if k, v, ok := strings.Cut(p, "="); ok && k != "" {
			out[k] = v
		}
	}
	return out
}
