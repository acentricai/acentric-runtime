package protocol

import "encoding/json"

const (
	// BundleEntrySymbol is the Symbol.for(...) key on an agent bundle's default export.
	BundleEntrySymbol = "acentric.bundle"
	// BundleProtocolVersion is the engine <-> bundle contract version.
	BundleProtocolVersion = 1
	// BundleFilePartBytes is the maximum chunk size (8 MiB) for host.file RPCs.
	BundleFilePartBytes = 8 << 20
)

// ModelCompaction configures per-model compaction thresholds on an agent provider entry.
type ModelCompaction struct {
	ThresholdTokens    *int `json:"thresholdTokens,omitempty"`
	RetainRecentTokens *int `json:"retainRecentTokens,omitempty"`
}

// AgentProviderDef describes one ordered provider entry on an AgentDefinition.
type AgentProviderDef struct {
	ID         string                     `json:"id"`
	Compaction map[string]ModelCompaction `json:"compaction,omitempty"`
}

// AgentInstructionsDef describes static vs dynamic instructions on an AgentDefinition.
type AgentInstructionsDef struct {
	Kind string `json:"kind"` // "static" | "dynamic"
	Text string `json:"text,omitempty"`
}

// AgentConfigurationDef describes an optional per-actor configuration schema.
type AgentConfigurationDef struct {
	Schema map[string]any `json:"schema"`
}

// AgentToolDef describes one agent tool extracted by describe().
type AgentToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
	RetrySafe   bool           `json:"retrySafe"`
	Codemode    bool           `json:"codemode"`
}

// AgentInputDef describes one declared external input type extracted by describe().
type AgentInputDef struct {
	Type   string         `json:"type"`
	Schema map[string]any `json:"schema"`
}

// AgentSubagentDef describes one declared subagent alias extracted by describe().
type AgentSubagentDef struct {
	Alias       string         `json:"alias"`
	Agent       string         `json:"agent"`
	Description string         `json:"description"`
	Creates     bool           `json:"creates"`
	Schema      map[string]any `json:"schema,omitempty"`
}

// AgentDefinition is the explicit declarative output of BundleEntry.describe().
type AgentDefinition struct {
	Providers     []AgentProviderDef     `json:"providers"`
	Machine       bool                   `json:"machine"`
	WebSearch     bool                   `json:"webSearch"`
	MCP           bool                   `json:"mcp"`
	Instructions  AgentInstructionsDef   `json:"instructions"`
	Configuration *AgentConfigurationDef `json:"configuration"`
	Secrets       []string               `json:"secrets"`
	Tools         []AgentToolDef         `json:"tools"`
	Inputs        []AgentInputDef        `json:"inputs"`
	Subagents     []AgentSubagentDef     `json:"subagents"`
}

// BundleOpKind identifies one of the 5 tagged Bundle Protocol v1 operations.
type BundleOpKind string

const (
	BundleOpConfigValidate   BundleOpKind = "configuration.validate"
	BundleOpInstructionsMake BundleOpKind = "instructions.make"
	BundleOpToolExecute      BundleOpKind = "tool.execute"
	BundleOpInputHandle      BundleOpKind = "input.handle"
	BundleOpSubagentCreate   BundleOpKind = "subagent.create"
)

// BundleOp is the tagged union sent from the engine into BundleEntry.call().
type BundleOp struct {
	Op      BundleOpKind    `json:"op"`
	Value   json.RawMessage `json:"value,omitempty"`
	Name    string          `json:"name,omitempty"`
	Args    json.RawMessage `json:"args,omitempty"`
	Type    string          `json:"type,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Alias   string          `json:"alias,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// BundleAgentRef identifies the agent in BundleContext.
type BundleAgentRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// BundleActorRef identifies the actor in BundleContext.
type BundleActorRef struct {
	ID         string  `json:"id"`
	Name       *string `json:"name"`
	ExternalID *string `json:"externalId"`
}

// BundleModelRef identifies the active model in BundleContext.
type BundleModelRef struct {
	Provider      string        `json:"provider"`
	ID            string        `json:"id"`
	Reasoning     Reasoning     `json:"reasoning,omitempty"`
	ReasoningMode ReasoningMode `json:"reasoningMode,omitempty"`
}

// BundleMachineRef identifies the actor's machine in BundleContext (never includes env).
type BundleMachineRef struct {
	ID  string `json:"id"`
	Cwd string `json:"cwd"`
}

// BundleContext is the grouped runtime context passed into BundleEntry.call().
type BundleContext struct {
	Agent         BundleAgentRef    `json:"agent"`
	Actor         BundleActorRef    `json:"actor"`
	Model         BundleModelRef    `json:"model"`
	Configuration map[string]any    `json:"configuration"`
	Machine       *BundleMachineRef `json:"machine"`
}

// MachineFileRequest represents a chunked file read or write from isolate -> engine.
type MachineFileRequest struct {
	Op   string `json:"op"` // "read" | "write"
	Path string `json:"path"`
	From int64  `json:"from"`
	Size int64  `json:"size,omitempty"`
	Data string `json:"data,omitempty"` // base64
}

// MachineFilePart is returned by host.file on a read request.
type MachineFilePart struct {
	Size int64  `json:"size"`
	Data string `json:"data"` // base64
}

// CallIssue describes one schema validation failure returned in CallOutcome.
type CallIssue struct {
	Message string `json:"message"`
	Path    []any  `json:"path,omitempty"`
}

// CallError describes a runtime exception returned in CallOutcome.
type CallError struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

// CallOutcome is the structured result of BundleEntry.call().
type CallOutcome struct {
	OK     bool            `json:"ok"`
	Value  json.RawMessage `json:"value,omitempty"`
	Kind   string          `json:"kind,omitempty"` // "invalid" | "error"
	Issues []CallIssue     `json:"issues,omitempty"`
	Error  *CallError      `json:"error,omitempty"`
}
