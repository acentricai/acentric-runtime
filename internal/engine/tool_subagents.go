package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// maxSubagentDepth bounds subagent nesting to prevent runaway recursive spawning.
const maxSubagentDepth = 16

// spawnNameRe is what a subagent may be called by its parent.
var spawnNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// toolSpawnAgent creates a subagent of one of the agent's declared kinds ([HAR-007]). Made again
// after a restart cut it off, the call finds the child it made.
func (h *Harness) toolSpawnAgent(ctx context.Context, parent *ActorRecord, parentAgent *agents.AgentRecord, dep *agents.DeploymentRecord, code, callID string, rawArgs json.RawMessage) toolExecResult {
	failed := func(format string, a ...any) toolExecResult {
		return toolExecResult{text: fmt.Sprintf(format, a...), isError: true}
	}
	if h.actorDepth(ctx, parent) >= maxSubagentDepth {
		return failed("subagent nesting limit (%d) reached", maxSubagentDepth)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rawArgs, &raw); err != nil || raw == nil {
		return failed("The arguments of spawn_agent are an object")
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if k != "agent" && k != "name" && k != "params" {
			return failed("%s is not known", k)
		}
	}
	var asked, name string
	_ = json.Unmarshal(raw["agent"], &asked)
	var subDef *protocol.AgentSubagentDef
	aliases := make([]string, 0, len(dep.Definition.Subagents))
	for i := range dep.Definition.Subagents {
		aliases = append(aliases, dep.Definition.Subagents[i].Alias)
		if dep.Definition.Subagents[i].Alias == asked {
			subDef = &dep.Definition.Subagents[i]
		}
	}
	if subDef == nil {
		verb := "are"
		if len(aliases) == 1 {
			verb = "is"
		}
		return failed("There is no agent %s for you to create one of. There %s: %s", asked, verb, strings.Join(aliases, ", "))
	}
	kind := subDef.Alias
	if err := json.Unmarshal(raw["name"], &name); err != nil || !spawnNameRe.MatchString(name) {
		return failed("name is 1 to 64 letters, digits, _ or -, starting with a letter or a digit")
	}
	if name == "parent" {
		return failed("parent is what a subagent calls you: it cannot be one's name")
	}
	params, hasParams := raw["params"]
	if hasParams && (len(bytes.TrimSpace(params)) == 0 || bytes.TrimSpace(params)[0] != '{') {
		return failed("params is an object")
	}
	created := func(id string) toolExecResult {
		return toolExecResult{text: fmt.Sprintf("Created %s, one of %s (%s). It is idle until it is sent a message.", name, kind, id)}
	}
	existing := func() (toolExecResult, bool) {
		child, err := h.childNamed(ctx, parent.ID, name)
		if err != nil || child == nil {
			return toolExecResult{}, false
		}
		// The same call, made again after it was cut off.
		if child.ParentCall != nil && *child.ParentCall == callID {
			return created(child.ID), true
		}
		return failed("You have a subagent %s already. Send it a message with message_agent.", name), true
	}
	if res, ok := existing(); ok {
		return res
	}

	// What it is created with is the spawning agent's to say.
	var spawned struct {
		Model         *protocol.ActorModel                 `json:"model"`
		Configuration map[string]any                       `json:"configuration"`
		Secrets       map[string]string                    `json:"secrets"`
		MCPs          map[string]protocol.UpsertMCPRequest `json:"mcps"`
		InheritMCPs   json.RawMessage                      `json:"inheritMcps"`
		Machine       json.RawMessage                      `json:"machine"`
	}
	if subDef.Creates || hasParams {
		if !hasParams {
			params = json.RawMessage("{}")
		}
		outcome, err := h.executor.Call(ctx, executors.BundleCallParams{
			Key:            dep.Hash,
			Code:           code,
			AllowedSecrets: dep.Definition.Secrets,
			Op:             protocol.BundleOp{Op: protocol.BundleOpSubagentCreate, Alias: subDef.Alias, Params: params},
			Context:        buildBundleContext(parentAgent, parent),
			Host:           h.bundleHostFor(parent),
		})
		if err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
		if !outcome.OK {
			if len(outcome.Issues) > 0 {
				lines := make([]string, len(outcome.Issues))
				for i, is := range outcome.Issues {
					lines[i] = is.Message
				}
				return failed("The params of %s are not valid:\n%s", kind, strings.Join(lines, "\n"))
			}
			why := "it failed"
			if outcome.Error != nil {
				why = outcome.Error.Message
			}
			return failed("%s could not be created: %s", kind, why)
		}
		if err := json.Unmarshal(outcome.Value, &spawned); err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
	}

	notDeployed := failed("The agent %s is not deployed, so none can be created", subDef.Agent)
	childAgent, err := h.store.GetAgent(ctx, subDef.Agent)
	if err != nil || childAgent.ActiveDeployID == "" {
		return notDeployed
	}
	childDep, err := h.store.GetDeployment(ctx, childAgent.ID, childAgent.ActiveDeployID)
	if err != nil {
		return notDeployed
	}
	def := childDep.Definition
	if len(def.Providers) == 0 {
		return failed("%s could not be created: its agent declares no provider", kind)
	}

	// Its model is the spawning agent's to say, as it is for an actor created through the API.
	if spawned.Model == nil || strings.TrimSpace(spawned.Model.Provider) == "" || strings.TrimSpace(spawned.Model.ID) == "" {
		return failed("%s could not be created: subagent.create has to give it a model, with provider and id", kind)
	}
	model := *spawned.Model
	if model.Reasoning == "" && model.ReasoningMode == "" {
		model.Reasoning = protocol.ReasoningMedium
	}
	if err := h.actors.validateActorModel(def, model); err != nil {
		return failed("%s could not be created: %v", kind, err)
	}
	if err := h.actors.checkWebSearch(ctx, def, model.Provider); err != nil {
		return failed("%s could not be created: %v", kind, err)
	}

	// Left out, it works where its parent does, with its parent's environment, unless its agent
	// says its actors have no machine. Null is none.
	nowMs := h.now().UnixMilli()
	var (
		machineID, machineCwd *string
		childEnv              []kit.SealedSecretRecord
	)
	switch m := bytes.TrimSpace(spawned.Machine); {
	case len(m) == 0:
		if def.Machine && parent.MachineID != nil {
			// Whoever creates it: the machine says for which agents it is.
			if _, err := h.actors.resolveMachine(ctx, *parent.MachineID, childAgent.ID); err != nil {
				return failed("%s could not be created: %v", kind, err)
			}
			machineID, machineCwd = cloneStrPtr(parent.MachineID), cloneStrPtr(parent.MachineCwd)
			if childEnv, err = h.store.ListActorEnv(ctx, parent.ID); err != nil {
				return failed("%s could not be created: %v", kind, err)
			}
		}
	case string(m) == "null":
	default:
		var given protocol.CreateActorMachine
		if err := json.Unmarshal(m, &given); err != nil {
			return failed("%s could not be created: its machine is not valid: %v", kind, err)
		}
		if !def.Machine {
			return failed("%s could not be created: its agent does not declare machine: true", kind)
		}
		mid, cwd := strings.TrimSpace(given.ID), strings.TrimSpace(given.Cwd)
		if mid == "" || (!strings.HasPrefix(cwd, "/") && !strings.HasPrefix(cwd, "~")) {
			return failed("%s could not be created: machine.id and absolute/home machine.cwd are required", kind)
		}
		if mid, err = h.actors.resolveMachine(ctx, mid, childAgent.ID); err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
		machineID, machineCwd = &mid, &cwd
		for k, v := range given.Env {
			if !kit.IsValidSecretName(k) {
				return failed("%s could not be created: invalid env variable name %q", kind, k)
			}
			sealed, err := h.sealer.Seal([]byte(v))
			if err != nil {
				return failed("%s could not be created: %v", kind, err)
			}
			childEnv = append(childEnv, kit.SealedSecretRecord{Name: k, SealedValue: sealed, UpdatedAt: nowMs})
		}
	}
	if def.Machine && machineID == nil {
		return failed("%s could not be created: its agent works on a machine, and you have none to give it", kind)
	}

	// Copy inherited sealed MCP records directly on the engine side (headers never enter isolate JS!).
	mcpByName := make(map[string]ActorMCPRecord)
	if def.MCP && len(spawned.InheritMCPs) > 0 {
		parentMCPs, _ := h.store.ListActorMCPs(ctx, parent.ID)
		var inheritAll bool
		var inheritNames []string
		if err := json.Unmarshal(spawned.InheritMCPs, &inheritAll); err == nil && inheritAll {
			for _, pm := range parentMCPs {
				mcpByName[pm.Name] = pm
			}
		} else if err := json.Unmarshal(spawned.InheritMCPs, &inheritNames); err == nil {
			for _, pm := range parentMCPs {
				if slices.Contains(inheritNames, pm.Name) {
					mcpByName[pm.Name] = pm
				}
			}
		}
	}
	if len(spawned.MCPs) > 0 && !def.MCP {
		return failed("%s could not be created: child agent does not declare mcp: true", kind)
	}
	for mcpName, cfg := range spawned.MCPs {
		rec, err := h.actors.buildMCPRecord(mcpName, cfg, nowMs)
		if err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
		mcpByName[rec.Name] = rec
	}
	var childMCPs []ActorMCPRecord
	for _, rec := range mcpByName {
		childMCPs = append(childMCPs, rec)
	}

	var childSecrets []kit.SealedSecretRecord
	for k, v := range spawned.Secrets {
		if !slices.Contains(def.Secrets, k) {
			return failed("%s could not be created: secret %q not declared on child agent", kind, k)
		}
		sealed, err := h.sealer.Seal([]byte(v))
		if err != nil {
			return failed("%s could not be created: %v", kind, err)
		}
		childSecrets = append(childSecrets, kit.SealedSecretRecord{Name: k, SealedValue: sealed, UpdatedAt: nowMs})
	}

	childCode, err := h.actors.loadDeploymentCode(ctx, childDep)
	if err != nil {
		return failed("%s could not be created: %v", kind, err)
	}
	config, err := h.actors.validateConfiguration(ctx, childDep, childCode, spawned.Configuration)
	if err != nil {
		return failed("%s could not be created: its configuration is not valid: %v", kind, err)
	}

	idHex, _ := kit.RandomHex(13)
	childName := name
	parentID := parent.ID
	call := callID
	childRec := ActorRecord{
		ID:                "act_" + idHex,
		AgentID:           childAgent.ID,
		DeploymentID:      childDep.ID,
		DeploymentVersion: childDep.Version,
		Model:             model,
		Accounts:          cloneStringMap(parent.Accounts), // Always inherit parent accounts
		Configuration:     config,
		MachineID:         machineID,
		MachineCwd:        machineCwd,
		ParentID:          &parentID,
		ParentName:        &childName,
		ParentCall:        &call,
		Status:            protocol.ActorIdle,
		Epoch:             1,
		CreatedAt:         nowMs,
	}
	instr, err := h.actors.evalInstructions(ctx, childAgent, childDep, childCode, childRec)
	if err != nil {
		return failed("%s could not be created: %v", kind, err)
	}
	childRec.CachedInstructions = instr

	if _, err := h.store.CreateActor(ctx, childRec, childSecrets, childMCPs, childEnv); err != nil {
		// Two calls with the same name: one of them was first.
		if res, ok := existing(); ok {
			return res
		}
		return failed("%s could not be created: %v", kind, err)
	}
	return created(childRec.ID)
}

// childNamed is the parent's subagent it calls name, or nil.
func (h *Harness) childNamed(ctx context.Context, parentID, name string) (*ActorRecord, error) {
	cursor := ""
	for {
		children, next, err := h.store.ListActors(ctx, ActorListFilter{ParentID: parentID}, 200, cursor)
		if err != nil {
			return nil, err
		}
		for i := range children {
			if c := children[i]; c.ParentName != nil && *c.ParentName == name {
				return &c, nil
			}
		}
		if next == nil || *next == "" {
			return nil, nil
		}
		cursor = *next
	}
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// toolMessageAgent sends a message to the actor's parent or one of its subagents. The message is
// named by the call, so that the call made again after a restart does not say it twice.
func (h *Harness) toolMessageAgent(ctx context.Context, sender *ActorRecord, callID string, rawArgs json.RawMessage) toolExecResult {
	key := "agent:" + sender.ID + ":" + callID
	var args struct {
		To      string `json:"to"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || args.To == "" || args.Message == "" {
		return toolExecResult{text: "message_agent requires to and message", isError: true}
	}

	// Child -> Parent reporting
	if args.To == "parent" {
		if sender.ParentID == nil {
			return toolExecResult{text: "this actor has no parent", isError: true}
		}
		parentRec, err := h.store.GetActor(ctx, *sender.ParentID)
		if err != nil {
			return toolExecResult{text: "parent actor not found", isError: true}
		}
		if parentRec.Status == protocol.ActorArchived {
			return toolExecResult{text: "parent actor is archived", isError: true}
		}
		childLabel := sender.ID
		if sender.ParentName != nil && *sender.ParentName != "" {
			childLabel = *sender.ParentName
		} else if sender.Name != nil && *sender.Name != "" {
			childLabel = *sender.Name
		}
		if err := h.enqueueMail(ctx, *sender.ParentID, "notice", key, childLabel, args.Message); err != nil {
			return toolExecResult{text: err.Error(), isError: true}
		}
		h.Wake(*sender.ParentID)
		return toolExecResult{text: "Delivered report to parent."}
	}

	// Parent -> direct child messaging (strict tree: no sibling messaging, paginated!)
	var target *ActorRecord
	cursor := ""
	for {
		children, next, err := h.store.ListActors(ctx, ActorListFilter{ParentID: sender.ID}, 200, cursor)
		if err != nil {
			return toolExecResult{text: err.Error(), isError: true}
		}
		for i := range children {
			c := children[i]
			if (c.Name != nil && *c.Name == args.To) || (c.ParentName != nil && *c.ParentName == args.To) || c.ID == args.To {
				target = &c
				break
			}
		}
		if target != nil || next == nil || *next == "" {
			break
		}
		cursor = *next
	}
	if target == nil {
		return toolExecResult{text: fmt.Sprintf("no direct subagent named %q (strict parent<->child tree only)", args.To), isError: true}
	}
	if target.Status == protocol.ActorArchived {
		return toolExecResult{text: fmt.Sprintf("subagent %q is archived", args.To), isError: true}
	}
	if err := h.enqueueMail(ctx, target.ID, "agent", key, "parent", args.Message); err != nil {
		return toolExecResult{text: err.Error(), isError: true}
	}
	h.Wake(target.ID)
	return toolExecResult{text: fmt.Sprintf("Sent message to subagent %q.", args.To)}
}

func (h *Harness) actorDepth(ctx context.Context, actor *ActorRecord) int {
	depth := 0
	cur := actor
	for cur != nil && cur.ParentID != nil && *cur.ParentID != "" && depth < maxSubagentDepth {
		depth++
		parent, err := h.store.GetActor(ctx, *cur.ParentID)
		if err != nil {
			break
		}
		cur = parent
	}
	return depth
}
