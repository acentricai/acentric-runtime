package engine

import (
	"encoding/json"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// The engine's own tools the model is offered, each with the arguments it takes, and told what
// it may do with them in this actor: which subagents it can create, whom it can message, and
// what a schedule can run ([HAR-007], [HAR-009], [HAR-016]).

// scheduleTool is `schedule`: a note, or a check in code or bash where the actor has them.
func scheduleTool(def protocol.AgentDefinition) providers.ToolSpec {
	props := map[string]any{
		"note": map[string]any{"type": "string", "description": "What the notice will say when it fires."},
	}
	actions := "a note"
	if hasCodeMode(def) {
		props["code"] = map[string]any{"type": "string", "description": "Or a script for `code` mode to run: it wakes you with what it returns, or when it fails, and stays quiet when it returns null, undefined or false."}
		actions = "a note, or a script of `code`"
	}
	if def.Machine {
		props["bash"] = map[string]any{"type": "string", "description": "Or a bash command to run on your machine: it wakes you with what it prints, or when it fails, and stays quiet when it prints nothing."}
		actions = "a note, or a bash command"
	}
	props["in"] = map[string]any{"type": "integer", "minimum": 0, "description": "How many seconds from now."}
	props["at"] = map[string]any{"type": "string", "description": "Or the time itself, with its offset, such as 2026-11-19T14:05:00Z."}
	props["cron"] = map[string]any{
		"type":        "object",
		"description": "Or again and again, on a 5-field cron expression.",
		"properties": map[string]any{
			"expression": map[string]any{"type": "string", "description": "Such as `0 9 * * 1-5`."},
			"tz":         map[string]any{"type": "string", "description": "The time zone it is read in, such as Europe/London. UTC without it."},
			"maxRuns":    map[string]any{"type": "integer", "minimum": 0, "description": "How many times it fires at most. Until it is stopped, without it."},
		},
		"required": []string{"expression"},
	}
	props["label"] = map[string]any{"type": "string", "description": "A short name for it, in the list of tasks."}
	return providers.ToolSpec{
		Name: "schedule",
		Description: "Has " + actions + " run for you later: once, `in` seconds or `at` a time, or on a `cron`. " +
			"Give one of them, and one of `in`, `at` and `cron`. You are told nothing until it fires, and then it arrives as a notice and sets you to work: " +
			"write it for yourself as you will be then, with what there is to do. Its task's ID (t1, t2, …) stops it with `stop`.",
		Schema: map[string]any{"type": "object", "properties": props},
	}
}

// spawnAgentTool is `spawn_agent`, listing the subagents the actor can create, with what each
// is created with.
func spawnAgentTool(subagents []protocol.AgentSubagentDef) providers.ToolSpec {
	var b strings.Builder
	b.WriteString("Creates a subagent: another agent that works for you, and that you talk with by messages. ")
	b.WriteString("Creating it gives it nothing to do: it is idle until you send it a message with `message_agent`. ")
	b.WriteString("It knows nothing of your conversation, and you see nothing of its.\n\nThe agents you can create one of:")
	aliases := make([]any, 0, len(subagents))
	for _, sub := range subagents {
		aliases = append(aliases, sub.Alias)
		b.WriteString("\n- " + sub.Alias + ": " + sub.Description)
		if len(sub.Schema) > 0 {
			if raw, err := json.Marshal(sub.Schema); err == nil {
				b.WriteString("\n  params: " + string(raw))
			}
		}
	}
	return providers.ToolSpec{
		Name:        "spawn_agent",
		Description: b.String(),
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":  map[string]any{"type": "string", "enum": aliases, "description": "Which agent it is one of."},
				"name":   map[string]any{"type": "string", "description": "What you will call it from now on: 1 to 64 letters, digits, _ and -. No two of your subagents have the same name."},
				"params": map[string]any{"type": "object", "description": "What it is created with, for an agent that takes any: see the agent."},
			},
			"required": []string{"agent", "name"},
		},
	}
}

// messageAgentTool is `message_agent`, to the actor's subagents, its parent, or both.
func messageAgentTool(hasSubagents, hasParent bool) providers.ToolSpec {
	var who []string
	if hasSubagents {
		who = append(who, "one of your subagents, by the name you gave it")
	}
	if hasParent {
		who = append(who, "`parent`, the agent that created you")
	}
	return providers.ToolSpec{
		Name: "message_agent",
		Description: "Sends a message to " + strings.Join(who, ", or ") + ". It is sent, and you are not answered here: " +
			"when the other has something to say, a message arrives for you, marked with who it is from. " +
			"A message that reaches an agent at work joins what it is doing; one that reaches an idle agent sets it to work.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"to":      map[string]any{"type": "string", "description": "Who it is for."},
				"message": map[string]any{"type": "string", "description": "What to say."},
			},
			"required": []string{"to", "message"},
		},
	}
}
