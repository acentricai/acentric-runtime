package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/mcp"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

type toolExecResult struct {
	video   *protocol.VideoResult
	text    string
	isError bool
	parts   []protocol.ContentPart
}

// executeToolCalls runs a step's calls, and tells done of each as it finishes.
func (h *Harness) executeToolCalls(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code string, calls []protocol.ToolCall, done func(int, toolExecResult)) []toolExecResult {
	results := make([]toolExecResult, len(calls))

	// Phase 1: run spawn_agent calls first (first: true) so parallel message_agent can target newly spawned children.
	for i, tc := range calls {
		if tc.Name == "spawn_agent" {
			results[i] = h.executeSingleTool(ctx, actor, agent, dep, code, tc)
			if done != nil {
				done(i, results[i])
			}
		}
	}

	// Phase 2: run all remaining tool calls concurrently.
	var wg sync.WaitGroup
	for i, tc := range calls {
		if tc.Name == "spawn_agent" {
			continue
		}
		wg.Add(1)
		go func(idx int, call protocol.ToolCall) {
			defer wg.Done()
			results[idx] = h.executeSingleTool(ctx, actor, agent, dep, code, call)
			if done != nil {
				done(idx, results[idx])
			}
		}(i, tc)
	}
	wg.Wait()
	return results
}

func (h *Harness) executeSingleTool(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code string, call protocol.ToolCall) toolExecResult {
	if ctx.Err() != nil {
		return toolExecResult{text: "Tool call interrupted.", isError: true}
	}
	began := h.now()
	res := h.runTool(ctx, actor, agent, dep, code, call)
	// A call given up as the turn was ended is not told of ([SRV-038]).
	if ctx.Err() == nil {
		kit.Tell(h.actors.observing.Get().ToolFinished, kit.ToolFinished{
			Actor:    actor.ID,
			Agent:    actor.AgentID,
			Name:     call.Name,
			Kind:     toolKind(call.Name),
			IsError:  res.isError,
			Duration: h.now().Sub(began),
		})
	}
	return res
}

func (h *Harness) runTool(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code string, call protocol.ToolCall) toolExecResult {
	if call.NativeVideo {
		return h.videoCall(ctx, actor.ID, call)
	}
	switch call.Name {
	case "spawn_agent":
		return h.toolSpawnAgent(ctx, actor, agent, dep, code, call.ID, call.Arguments)
	case "message_agent":
		return h.toolMessageAgent(ctx, actor, call.ID, call.Arguments)
	case "schedule":
		return h.toolSchedule(ctx, actor, dep, call.Arguments)
	case "stop":
		return h.toolStop(ctx, actor, call.Arguments)
	case "code":
		return h.toolCode(ctx, actor, agent, dep, code, call.ID, call.Arguments)
	case "bash":
		return h.toolBash(ctx, actor, dep, call.Arguments)
	case "web_search":
		if !dep.Definition.WebSearch {
			return toolExecResult{text: "web_search is not enabled for this agent", isError: true}
		}
		return h.toolWebSearch(ctx, call.Arguments)
	default:
		return h.executeAgentBundleTool(ctx, actor, agent, dep, code, call.Name, call.Arguments)
	}
}

// callBundleTool runs the agent's tool name in its bundle and returns the bundle's outcome as is.
func (h *Harness) callBundleTool(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code, name string, args json.RawMessage) (protocol.CallOutcome, error) {
	return h.executor.Call(ctx, executors.BundleCallParams{
		Key:            dep.Hash,
		Code:           code,
		AllowedSecrets: dep.Definition.Secrets,
		Op:             protocol.BundleOp{Op: protocol.BundleOpToolExecute, Name: name, Args: args},
		Context:        buildBundleContext(agent, actor),
		Host:           h.bundleHostFor(actor),
	})
}

func (h *Harness) executeAgentBundleTool(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code, name string, args json.RawMessage) toolExecResult {
	outcome, err := h.callBundleTool(ctx, actor, agent, dep, code, name, args)
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	if !outcome.OK {
		if outcome.Error != nil {
			return toolExecResult{text: outcome.Error.Name + ": " + outcome.Error.Message, isError: true}
		}
		if len(outcome.Issues) > 0 {
			return toolExecResult{text: "invalid arguments: " + outcome.Issues[0].Message, isError: true}
		}
		return toolExecResult{text: "tool failed", isError: true}
	}
	text, parts, err := h.parseContentParts(ctx, actor.ID, outcome.Value)
	if err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	return toolExecResult{text: text, parts: parts}
}

func (h *Harness) toolStop(ctx context.Context, actor *ActorRecord, rawArgs json.RawMessage) toolExecResult {
	var args struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.ID == "" {
		return toolExecResult{text: "stop requires id", isError: true}
	}
	if rec, err := h.store.GetTask(ctx, actor.ID, args.ID); err == nil {
		if rec.Status == protocol.TaskRunning {
			h.stopDetachedTask(actor.ID, rec.ID)
			if rec.Kind == protocol.TaskBash && h.machines != nil && actor.MachineID != nil && *actor.MachineID != "" {
				h.machines.StopCommandInternal(ctx, *actor.MachineID, actor.ID, rec.ID)
			}
			rec.Status = protocol.TaskStopped
			rec.NextRunAt = nil
			rec.UpdatedAt = h.now().UnixMilli()
			_ = h.store.UpdateTask(ctx, *rec)
		}
		return toolExecResult{text: fmt.Sprintf("Stopped task %s.", rec.ID)}
	}
	// Otherwise try stopping a direct subagent by ParentName, Name, or ID (paginated).
	cursor := ""
	for {
		children, next, err := h.store.ListActors(ctx, ActorListFilter{ParentID: actor.ID}, 200, cursor)
		if err != nil {
			break
		}
		for _, c := range children {
			if (c.ParentName != nil && *c.ParentName == args.ID) || (c.Name != nil && *c.Name == args.ID) || c.ID == args.ID {
				ownerP := protocol.Principal{Kind: protocol.PrincipalOwner}
				_, _ = h.Abort(ctx, ownerP, c.ID)
				return toolExecResult{text: fmt.Sprintf("Stopped subagent %q.", args.ID)}
			}
		}
		if next == nil || *next == "" {
			break
		}
		cursor = *next
	}
	return toolExecResult{text: fmt.Sprintf("no running task or subagent %q found", args.ID), isError: true}
}

// HandleToolProxy serves `tools` CLI requests forwarded from an acentric-machine daemon over WebSocket ([HAR-017]).
func (h *Harness) HandleToolProxy(ctx context.Context, machineID string, req protocol.DaemonToolProxyRequest) (json.RawMessage, error) {
	if strings.TrimSpace(req.ActorID) == "" {
		return nil, fmt.Errorf("%w: actorId is required", kit.ErrInvalidRequest)
	}
	actor, agent, err := h.actors.loadActorAndAgent(ctx, req.ActorID)
	if err != nil {
		return nil, err
	}
	// Strictly bind tool proxy requests to the actor's assigned machine and active capability set.
	if machineID == "" || actor.MachineID == nil || *actor.MachineID != machineID {
		return nil, fmt.Errorf("%w: actor is not assigned to this machine", kit.ErrForbidden)
	}
	if actor.Status == protocol.ActorArchived {
		return nil, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	dep, err := h.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return nil, err
	}
	if !dep.Definition.Machine || !hasProgrammaticTools(dep.Definition) {
		return nil, fmt.Errorf("%w: tools CLI is not enabled for this actor", kit.ErrForbidden)
	}
	bundle, err := h.actors.loadDeploymentCode(ctx, dep)
	if err != nil {
		return nil, err
	}
	host := &actorCodeHost{h: h, actor: actor, agent: agent, dep: dep, bundle: bundle}
	switch req.Op {
	case "servers":
		servers, err := host.ListServers(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(servers)
	case "search":
		tools, err := host.SearchTools(ctx, req.Query, req.Server, req.Limit)
		if err != nil {
			return nil, err
		}
		return json.Marshal(tools)
	case "describe":
		tool, err := host.DescribeTool(ctx, req.Name)
		if err != nil {
			return nil, err
		}
		return json.Marshal(tool)
	case "call":
		args := req.Args
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		return host.CallTool(ctx, req.Name, args)
	default:
		return nil, fmt.Errorf("%w: unsupported tools proxy op %q", kit.ErrInvalidRequest, req.Op)
	}
}

func (h *Harness) toolWebSearch(ctx context.Context, rawArgs json.RawMessage) toolExecResult {
	var args struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Query) == "" {
		return toolExecResult{text: "web_search requires query", isError: true}
	}
	if h.settings == nil || h.search == nil {
		return toolExecResult{text: "fallback web_search is not configured on this server", isError: true}
	}
	prov, key, ok, err := h.settings.ResolveSearch(ctx)
	if err != nil || !ok {
		return toolExecResult{text: "fallback web_search provider is not configured", isError: true}
	}
	results, err := h.search.Search(ctx, prov, key, args.Query)
	if err != nil {
		return toolExecResult{text: "web_search error: " + err.Error(), isError: true}
	}
	raw, _ := json.Marshal(results)
	return toolExecResult{text: string(raw)}
}

func (h *Harness) buildSystemPrompt(actor *ActorRecord, dep *agents.DeploymentRecord, prov providers.ModelProvider) string {
	scaffold := BuildScaffold(ScaffoldParams{
		HasCode:        hasCodeMode(dep.Definition),
		HasBash:        dep.Definition.Machine,
		HasMCP:         dep.Definition.MCP,
		HasToolsCLI:    hasProgrammaticTools(dep.Definition),
		HasSubagents:   len(dep.Definition.Subagents) > 0,
		IsSpawnedChild: actor.ParentID != nil,
		HasImages:      modelTakes(prov, actor.Model.ID, protocol.InputImage),
		MachineCwd:     derefStr(actor.MachineCwd),
	})
	if strings.TrimSpace(actor.CachedInstructions) == "" {
		return scaffold
	}
	return scaffold + "\n\n" + actor.CachedInstructions
}

func (h *Harness) buildOfferedTools(dep *agents.DeploymentRecord, prov providers.ModelProvider, actor *ActorRecord) []providers.ToolSpec {
	var tools []providers.ToolSpec
	for _, t := range dep.Definition.Tools {
		if t.Codemode {
			continue
		}
		tools = append(tools, providers.ToolSpec{Name: t.Name, Description: t.Description, Schema: t.Schema})
	}
	if dep.Definition.Machine {
		desc := "Run a non-interactive bash command on the actor's machine. Persistent scratch directory is $ACTOR_DIR. Use `show <image>` to return PNG/JPEG/GIF/WebP images."
		if hasProgrammaticTools(dep.Definition) {
			if cmList := codemodeToolNamesSummary(dep.Definition.Tools, "`tools search <q>`"); cmList != "" {
				desc += " Programmatic agent tools available via `tools call <name>` (JSON inline, stdin/`<<'EOF'`, or `--in <file>`; use `tools batch` for parallel calls; inspect with `tools describe <name>`): " + cmList + "."
			}
			if dep.Definition.MCP {
				desc += " Discover and call attached MCP tools via `tools servers`, `tools search <q>`, `tools describe <name>`, `tools call`, and `tools batch`."
			}
		}
		tools = append(tools, providers.ToolSpec{
			Name:        "bash",
			Description: desc,
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string"},
					"cwd":     map[string]any{"type": "string"},
					"wait":    map[string]any{"type": "integer"},
					"timeout": map[string]any{"type": "integer"},
				},
				"required": []string{"command"},
			},
		})
	} else if hasCodeMode(dep.Definition) {
		desc := "Run isolated JavaScript with tools.*, store.get/set/delete/list, searchTools(), and describeTool()."
		if cmList := codemodeToolNamesSummary(dep.Definition.Tools, "`searchTools()`"); cmList != "" {
			desc += " Programmatic agent tools available via `tools.<name>(args)` (inspect with `describeTool(name)`): " + cmList + "."
		}
		if dep.Definition.MCP {
			desc += " Discover and call attached MCP tools via `listServers()`, `searchTools()`, `describeTool()`, and `tools.mcp__<server>__<tool>(args)`."
		}
		tools = append(tools, providers.ToolSpec{
			Name:        "code",
			Description: desc,
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"code": map[string]any{"type": "string"}},
				"required":   []string{"code"},
			},
		})
	}
	tools = append(tools,
		scheduleTool(dep.Definition),
		providers.ToolSpec{
			Name:        "stop",
			Description: "Stop a running task (s*, b*, t*) or spawned subagent by ID or name.",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"id": map[string]any{"type": "string"}},
				"required":   []string{"id"},
			},
		},
	)
	if len(dep.Definition.Subagents) > 0 {
		tools = append(tools, spawnAgentTool(dep.Definition.Subagents))
	}
	if len(dep.Definition.Subagents) > 0 || actor.ParentID != nil {
		tools = append(tools, messageAgentTool(len(dep.Definition.Subagents) > 0, actor.ParentID != nil))
	}
	if dep.Definition.WebSearch && !prov.Describe().WebSearch {
		tools = append(tools, providers.ToolSpec{
			Name:        "web_search",
			Description: "Search the web using the server's configured fallback search backend.",
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": map[string]any{"type": "string"}},
				"required":   []string{"query"},
			},
		})
	}
	return tools
}

// --- CodeHost & executors.BundleHost bridges ---

func (h *Harness) bundleHostFor(actor *ActorRecord) *actorBundleHost {
	return &actorBundleHost{actors: h.actors, machines: h.machines, actor: actor}
}

type actorBundleHost struct {
	actors   *ActorService
	machines MachineRunner
	actor    *ActorRecord
}

func (h *actorBundleHost) Secret(ctx context.Context, name string) (string, bool, error) {
	return h.actors.ResolveSecret(ctx, h.actor.ID, name)
}

func (h *actorBundleHost) File(ctx context.Context, req protocol.MachineFileRequest) (*protocol.MachineFilePart, error) {
	if h.machines == nil || h.actor == nil || h.actor.MachineID == nil || *h.actor.MachineID == "" {
		return nil, fmt.Errorf("%w: machine daemon not connected", kit.ErrUnavailable)
	}
	target := strings.TrimSpace(req.Path)
	if target == "" {
		return nil, fmt.Errorf("%w: path is required", kit.ErrInvalidRequest)
	}
	if !strings.HasPrefix(target, "/") && !strings.HasPrefix(target, "~") && h.actor.MachineCwd != nil && *h.actor.MachineCwd != "" {
		target = path.Join(*h.actor.MachineCwd, target)
	}
	switch req.Op {
	case "read":
		data, total, err := h.machines.ReadFileInternal(ctx, *h.actor.MachineID, target, req.From, req.Size)
		if err != nil {
			return nil, err
		}
		return &protocol.MachineFilePart{
			Size: total,
			Data: base64.StdEncoding.EncodeToString(data),
		}, nil
	case "write":
		raw, err := base64.StdEncoding.DecodeString(req.Data)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid base64 file payload", kit.ErrInvalidRequest)
		}
		written, err := h.machines.WriteFileInternal(ctx, *h.actor.MachineID, target, req.From, raw)
		if err != nil {
			return nil, err
		}
		return &protocol.MachineFilePart{Size: written}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported machine file op %q", kit.ErrInvalidRequest, req.Op)
	}
}

type actorCodeHost struct {
	h      *Harness
	actor  *ActorRecord
	agent  *agents.AgentRecord
	dep    *agents.DeploymentRecord
	bundle string
}

func (c *actorCodeHost) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	// MCP tool: mcp__<server>__<tool>
	if strings.HasPrefix(name, "mcp__") {
		if !c.dep.Definition.MCP {
			return nil, errors.New("MCP is not enabled for this agent")
		}
		rest := strings.TrimPrefix(name, "mcp__")
		serverName, toolName, ok := strings.Cut(rest, "__")
		if !ok || serverName == "" || toolName == "" {
			return nil, fmt.Errorf("invalid MCP tool name %q", name)
		}
		if c.h.mcp == nil {
			return nil, errors.New("MCP client unavailable")
		}
		mcps, err := c.h.store.ListActorMCPs(ctx, c.actor.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range mcps {
			if m.Name == serverName {
				headers := c.unsealHeaders(m.SealedHeaders)
				return c.h.mcp.CallTool(ctx, m.URL, headers, toolName, args)
			}
		}
		return nil, fmt.Errorf("MCP server %q is not attached to this actor", serverName)
	}

	// Agent tool (both codemode:true and codemode:false!)
	res := c.h.executeAgentBundleTool(ctx, c.actor, c.agent, c.dep, c.bundle, name, args)
	if res.isError {
		return nil, errors.New(res.text)
	}
	if json.Valid([]byte(res.text)) {
		return json.RawMessage(res.text), nil
	}
	b, _ := json.Marshal(res.text)
	return b, nil
}

func (c *actorCodeHost) ListServers(ctx context.Context) ([]mcp.ServerInfo, error) {
	if !c.dep.Definition.MCP {
		return []mcp.ServerInfo{}, nil
	}
	mcps, err := c.h.store.ListActorMCPs(ctx, c.actor.ID)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.ServerInfo, 0, len(mcps))
	for _, m := range mcps {
		out = append(out, mcp.ServerInfo{Name: m.Name, Description: derefStr(m.Description)})
	}
	return out, nil
}

func (c *actorCodeHost) SearchTools(ctx context.Context, query, server string, limit int) ([]mcp.Tool, error) {
	if limit <= 0 {
		limit = 20
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var all []mcp.Tool
	if server == "" {
		for _, t := range c.dep.Definition.Tools {
			all = append(all, mcp.Tool{Name: t.Name, Description: t.Description, Schema: t.Schema})
		}
	}
	if c.h.mcp != nil && c.dep.Definition.MCP {
		mcps, _ := c.h.store.ListActorMCPs(ctx, c.actor.ID)
		for _, m := range mcps {
			if server != "" && m.Name != server {
				continue
			}
			tools, err := c.h.mcp.ListTools(ctx, m.URL, c.unsealHeaders(m.SealedHeaders))
			if err != nil {
				continue
			}
			for _, mt := range tools {
				all = append(all, mcp.Tool{
					Name:        "mcp__" + m.Name + "__" + mt.Name,
					Server:      m.Name,
					Description: mt.Description,
					Schema:      mt.Schema,
				})
			}
		}
	}
	var matched []mcp.Tool
	for _, t := range all {
		if q == "" || strings.Contains(strings.ToLower(t.Name), q) || strings.Contains(strings.ToLower(t.Description), q) {
			matched = append(matched, t)
			if len(matched) >= limit {
				break
			}
		}
	}
	return matched, nil
}

func (c *actorCodeHost) DescribeTool(ctx context.Context, name string) (*mcp.Tool, error) {
	for _, t := range c.dep.Definition.Tools {
		if t.Name == name {
			return &mcp.Tool{Name: t.Name, Description: t.Description, Schema: t.Schema}, nil
		}
	}
	if strings.HasPrefix(name, "mcp__") && c.h.mcp != nil && c.dep.Definition.MCP {
		rest := strings.TrimPrefix(name, "mcp__")
		serverName, toolName, ok := strings.Cut(rest, "__")
		if ok && serverName != "" && toolName != "" {
			mcps, err := c.h.store.ListActorMCPs(ctx, c.actor.ID)
			if err != nil {
				return nil, err
			}
			for _, m := range mcps {
				if m.Name != serverName {
					continue
				}
				tools, err := c.h.mcp.ListTools(ctx, m.URL, c.unsealHeaders(m.SealedHeaders))
				if err != nil {
					return nil, err
				}
				for _, mt := range tools {
					if mt.Name == toolName {
						return &mcp.Tool{
							Name:        name,
							Server:      m.Name,
							Description: mt.Description,
							Schema:      mt.Schema,
						}, nil
					}
				}
			}
		}
	}
	return nil, kit.ErrNotFound
}

func (c *actorCodeHost) StoreGet(ctx context.Context, key string) (json.RawMessage, bool, error) {
	items, err := c.h.store.ListActorStoreKV(ctx, c.actor.ID, key)
	if err != nil || len(items) == 0 {
		return nil, false, err
	}
	// ListActorStoreKV treats "" as no filter; verify exact key match.
	for _, it := range items {
		if it.Key == key {
			return it.Value, true, nil
		}
	}
	return nil, false, nil
}

func (c *actorCodeHost) StoreSet(ctx context.Context, key string, value json.RawMessage) error {
	c.h.storeMu.Lock()
	defer c.h.storeMu.Unlock()

	total, err := c.h.store.ActorStoreTotalBytes(ctx, c.actor.ID)
	if err != nil {
		return err
	}
	// Subtract existing key bytes on overwrite so in-place updates near the 10 MiB cap succeed.
	var prevBytes int64
	if prev, ok, err := c.StoreGet(ctx, key); err == nil && ok {
		prevBytes = int64(len(key) + len(prev))
	}
	if total-prevBytes+int64(len(key)+len(value)) > actorStoreMaxBytes {
		return fmt.Errorf("actor store exceeds 10 MiB cap")
	}
	return c.h.store.SetActorStoreKV(ctx, c.actor.ID, key, value, c.h.now().UnixMilli())
}

func (c *actorCodeHost) StoreDelete(ctx context.Context, key string) error {
	return c.h.store.DeleteActorStoreKV(ctx, c.actor.ID, key)
}

func (c *actorCodeHost) StoreList(ctx context.Context) ([]string, error) {
	items, err := c.h.store.ListActorStoreKV(ctx, c.actor.ID, "")
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(items))
	for _, it := range items {
		keys = append(keys, it.Key)
	}
	return keys, nil
}

func (c *actorCodeHost) unsealHeaders(sealed []byte) map[string]string {
	if len(sealed) == 0 {
		return nil
	}
	raw, err := c.h.sealer.Open(sealed)
	if err != nil {
		return nil
	}
	var out map[string]string
	_ = json.Unmarshal(raw, &out)
	return out
}

// --- Pure helpers ---

func hasCodeMode(def protocol.AgentDefinition) bool {
	if def.Machine {
		return false
	}
	return hasProgrammaticTools(def)
}

const maxListedCodemodeTools = 50

func codemodeToolNamesSummary(tools []protocol.AgentToolDef, searchHint string) string {
	var names []string
	for _, t := range tools {
		if t.Codemode {
			names = append(names, t.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	if len(names) <= maxListedCodemodeTools {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s (and %d more; use %s)", strings.Join(names[:maxListedCodemodeTools], ", "), len(names)-maxListedCodemodeTools, searchHint)
}

func hasProgrammaticTools(def protocol.AgentDefinition) bool {
	if def.MCP {
		return true
	}
	for _, t := range def.Tools {
		if t.Codemode {
			return true
		}
	}
	return false
}

func isToolRetrySafe(def protocol.AgentDefinition, name string) bool {
	for _, t := range def.Tools {
		if t.Name == name {
			return t.RetrySafe
		}
	}
	return false
}

func buildBundleContext(agent *agents.AgentRecord, actor *ActorRecord) protocol.BundleContext {
	var mach *protocol.BundleMachineRef
	if actor.MachineID != nil && actor.MachineCwd != nil {
		mach = &protocol.BundleMachineRef{ID: *actor.MachineID, Cwd: *actor.MachineCwd}
	}
	return protocol.BundleContext{
		Agent:         protocol.BundleAgentRef{ID: agent.ID, Name: agent.Name},
		Actor:         protocol.BundleActorRef{ID: actor.ID, Name: actor.Name, ExternalID: actor.ExternalID},
		Model:         protocol.BundleModelRef{Provider: actor.Model.Provider, ID: actor.Model.ID, Reasoning: actor.Model.Reasoning, ReasoningMode: actor.Model.ReasoningMode},
		Configuration: actor.Configuration,
		Machine:       mach,
	}
}

func formatContentJSON(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return string(raw)
}

func toTaskDTO(r TaskRecord) protocol.Task {
	return protocol.Task{
		ID:                r.ID,
		Actor:             r.ActorID,
		Kind:              r.Kind,
		Label:             r.Label,
		Status:            r.Status,
		Runs:              r.Runs,
		MaxRuns:           r.MaxRuns,
		NextRunAt:         r.NextRunAt,
		ConsecutiveErrors: r.ConsecutiveErrors,
		Error:             r.Error,
		CreatedAt:         r.CreatedAt,
		UpdatedAt:         r.UpdatedAt,
	}
}

func toCompactionDTO(r CompactionRecord) protocol.Compaction {
	return protocol.Compaction{
		ID:          r.ID,
		Actor:       r.ActorID,
		AtSeq:       r.AtSeq,
		Kind:        r.Kind,
		Replacement: r.Replacement,
		KeepFromSeq: r.KeepFromSeq,
		CreatedAt:   r.CreatedAt,
	}
}

func firstLineLabel(s, fallback string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(line) > 80 {
		line = line[:80]
	}
	if line == "" {
		return fallback
	}
	return line
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
