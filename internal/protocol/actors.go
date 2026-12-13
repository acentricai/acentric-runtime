package protocol

import "encoding/json"

// DeploymentRef identifies one numbered deployment of an agent.
type DeploymentRef struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
}

// DeploymentManifest carries protocol and SDK version metadata on deploy.
type DeploymentManifest struct {
	Protocol int    `json:"protocol"`
	SDK      string `json:"sdk"`
}

// Agent is the public API shape of a deployed agent codebase.
type Agent struct {
	ID               string        `json:"id"`
	Name             string        `json:"name"`
	ActiveDeployment DeploymentRef `json:"activeDeployment"`
	LatestDeployment DeploymentRef `json:"latestDeployment"`
	CreatedAt        int64         `json:"createdAt"`
}

// AgentListResponse is returned by GET /v1/agents.
type AgentListResponse struct {
	Items      []Agent `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

// DeploymentSummary describes one immutable deployment without the full definition.
type DeploymentSummary struct {
	ID        string             `json:"id"`
	Agent     string             `json:"agent"`
	Version   int                `json:"version"`
	Hash      string             `json:"hash"`
	Manifest  DeploymentManifest `json:"manifest"`
	CreatedAt int64              `json:"createdAt"`
}

// Deployment is the full deployment resource including extracted AgentDefinition.
type Deployment struct {
	DeploymentSummary
	Definition AgentDefinition `json:"definition"`
}

// DeploymentListResponse is returned by GET /v1/agents/{agent}/deployments.
type DeploymentListResponse struct {
	Items      []DeploymentSummary `json:"items"`
	NextCursor *string             `json:"nextCursor"`
}

// DeployRequest is the body of POST /v1/deployments.
type DeployRequest struct {
	Agent    string             `json:"agent"`
	Manifest DeploymentManifest `json:"manifest"`
	Code     string             `json:"code"`
	Activate *bool              `json:"activate,omitempty"`
}

// DeployResponse is returned by POST /v1/deployments.
type DeployResponse struct {
	Agent        Agent      `json:"agent"`
	Deployment   Deployment `json:"deployment"`
	Created      bool       `json:"created"`
	UnsetSecrets []string   `json:"unsetSecrets"`
}

// UpdateAgentRequest is the body of PATCH /v1/agents/{agent}.
type UpdateAgentRequest struct {
	ActiveVersion int `json:"activeVersion"`
}

// DeploymentCodeResponse is returned by GET /v1/agents/{agent}/deployments/{deployment}/code.
type DeploymentCodeResponse struct {
	Code string `json:"code"`
}

// SecretEntry describes a stored secret name and timestamp (never the value).
type SecretEntry struct {
	Name      string `json:"name"`
	UpdatedAt int64  `json:"updatedAt"`
}

// SecretListResponse is returned by GET .../secrets.
type SecretListResponse struct {
	Items []SecretEntry `json:"items"`
}

// SetSecretRequest is the body of PUT .../secrets/{name} and PUT .../env/{name}.
type SetSecretRequest struct {
	Value string `json:"value"`
}

// ActorStatus represents an actor's durable lifecycle state.
type ActorStatus string

const (
	ActorIdle     ActorStatus = "idle"
	ActorWorking  ActorStatus = "working"
	ActorArchived ActorStatus = "archived"
)

// TurnEnd summarizes the outcome of an actor's most recent turn.
type TurnEnd struct {
	End    string `json:"end"` // "ok" | "failed" | "interrupted" | "refused"
	Reason string `json:"reason,omitempty"`
	At     int64  `json:"at"`
}

// ActorModel specifies an actor's active provider, model ID, and reasoning level.
type ActorModel struct {
	Provider      string        `json:"provider"`
	ID            string        `json:"id"`
	Reasoning     Reasoning     `json:"reasoning,omitempty"`
	ReasoningMode ReasoningMode `json:"reasoningMode,omitempty"`
}

// ActorMachine is the public machine metadata on an Actor (env contains variable names only).
type ActorMachine struct {
	ID  string   `json:"id"`
	Cwd string   `json:"cwd"`
	Env []string `json:"env"`
}

// ActorMCP is the public MCP server entry on an Actor (headers contains header names only).
type ActorMCP struct {
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	Description *string  `json:"description"`
	Headers     []string `json:"headers"`
	UpdatedAt   int64    `json:"updatedAt"`
}

// ActorMCPListResponse is returned by GET /v1/actors/{actor}/mcps.
type ActorMCPListResponse struct {
	Items []ActorMCP `json:"items"`
}

// ActorBehind indicates why an unpinned actor stayed behind activeDeployment.
type ActorBehind struct {
	Deployment DeploymentRef `json:"deployment"`
	Reason     string        `json:"reason"`
}

// ActorParent identifies a subagent's parent actor.
type ActorParent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Actor is the public API shape of a durable actor instance.
type Actor struct {
	ID            string            `json:"id"`
	Name          *string           `json:"name"`
	ExternalID    *string           `json:"externalId"`
	Agent         string            `json:"agent"`
	Deployment    DeploymentRef     `json:"deployment"`
	Pinned        bool              `json:"pinned"`
	Behind        *ActorBehind      `json:"behind"`
	Model         ActorModel        `json:"model"`
	Accounts      map[string]string `json:"accounts"`
	Configuration map[string]any    `json:"configuration"`
	Machine       *ActorMachine     `json:"machine"`
	Secrets       []string          `json:"secrets"`
	MCPs          []ActorMCP        `json:"mcps"`
	Parent        *ActorParent      `json:"parent"`
	Status        ActorStatus       `json:"status"`
	LastTurn      *TurnEnd          `json:"lastTurn"`
	PendingInputs int               `json:"pendingInputs"`
	CreatedAt     int64             `json:"createdAt"`
	ArchivedAt    *int64            `json:"archivedAt"`
}

// ActorListResponse is returned by GET /v1/actors.
type ActorListResponse struct {
	Items      []Actor `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

// CreateActorMachine specifies machine bindings on actor creation.
type CreateActorMachine struct {
	ID  string            `json:"id"`
	Cwd string            `json:"cwd"`
	Env map[string]string `json:"env,omitempty"`
}

// UpsertMCPRequest specifies an MCP server on actor creation or PUT /v1/actors/{actor}/mcps/{name}.
type UpsertMCPRequest struct {
	URL         string            `json:"url"`
	Description *string           `json:"description,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
}

// CreateActorRequest is the body of POST /v1/agents/{agent}/actors.
type CreateActorRequest struct {
	Name          *string                     `json:"name,omitempty"`
	ExternalID    *string                     `json:"externalId,omitempty"`
	Model         ActorModel                  `json:"model"`
	Accounts      map[string]string           `json:"accounts,omitempty"`
	Version       *int                        `json:"version,omitempty"`
	Configuration map[string]any              `json:"configuration,omitempty"`
	Machine       *CreateActorMachine         `json:"machine,omitempty"`
	Secrets       map[string]string           `json:"secrets,omitempty"`
	MCPs          map[string]UpsertMCPRequest `json:"mcps,omitempty"`
}

// CreateActorResponse is returned by POST /v1/agents/{agent}/actors.
type CreateActorResponse struct {
	Actor   Actor `json:"actor"`
	Created bool  `json:"created"`
}

// UpdateActorModel specifies partial model updates on PATCH /v1/actors/{actor}.
type UpdateActorModel struct {
	Provider      *string        `json:"provider,omitempty"`
	ID            *string        `json:"id,omitempty"`
	Reasoning     *Reasoning     `json:"reasoning,omitempty"`
	ReasoningMode *ReasoningMode `json:"reasoningMode,omitempty"`
}

// UpdateActorRequest is the body of PATCH /v1/actors/{actor}.
type UpdateActorRequest struct {
	Name          OptionalString     `json:"name"`
	Model         *UpdateActorModel  `json:"model,omitempty"`
	Configuration json.RawMessage    `json:"configuration,omitempty"`
	Version       json.RawMessage    `json:"version,omitempty"` // integer or "active"
	Accounts      map[string]*string `json:"accounts,omitempty"`
}

// SendInputRequest is the body of POST /v1/actors/{actor}/inputs.
type SendInputRequest struct {
	Type       string          `json:"type"`
	Payload    json.RawMessage `json:"payload"`
	ExternalID *string         `json:"externalId,omitempty"`
}

// ActorInput represents one queued or delivered input in an actor's mailbox.
type ActorInput struct {
	ID          string          `json:"id"`
	Actor       string          `json:"actor"`
	Type        string          `json:"type"`
	Payload     json.RawMessage `json:"payload"`
	ExternalID  *string         `json:"externalId"`
	Status      string          `json:"status"` // "pending" | "delivered" | "quiet"
	CreatedAt   int64           `json:"createdAt"`
	DeliveredAt *int64          `json:"deliveredAt"`
}

// SendInputResponse is returned by POST /v1/actors/{actor}/inputs.
type SendInputResponse struct {
	Input  ActorInput `json:"input"`
	Status string     `json:"status"` // "accepted" | "duplicate"
}

// InputListResponse is returned by GET /v1/actors/{actor}/inputs.
type InputListResponse struct {
	Items      []ActorInput `json:"items"`
	NextCursor *string      `json:"nextCursor"`
}

// ConversationEntry represents one persisted whole message in an actor's conversation log.
type ConversationEntry struct {
	Seq       int64           `json:"seq"`
	Role      string          `json:"role"` // "input" | "notice" | "assistant" | "tool" | "native" | "compaction"
	Data      json.RawMessage `json:"data"`
	CreatedAt int64           `json:"createdAt"`
	// LeftOut is an entry kept, and never sent to the model again: of a turn the model declined.
	LeftOut bool `json:"leftOut,omitempty"`
}

// MessageListResponse is returned by GET /v1/actors/{actor}/messages.
type MessageListResponse struct {
	Items      []ConversationEntry `json:"items"`
	NextCursor *string             `json:"nextCursor"`
}

// StoreEntry represents one persisted KV item in an actor's code-mode store.
type StoreEntry struct {
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	UpdatedAt int64           `json:"updatedAt"`
}

// StoreListResponse is returned by GET /v1/actors/{actor}/store.
type StoreListResponse struct {
	Items []StoreEntry `json:"items"`
}

// ActorEvent is one SSE payload emitted on GET /v1/actors/{actor}/events.
type ActorEvent struct {
	Type          string             `json:"type"` // "message" | "status"
	Entry         *ConversationEntry `json:"entry,omitempty"`
	Status        ActorStatus        `json:"status,omitempty"`
	LastTurn      *TurnEnd           `json:"lastTurn,omitempty"`
	PendingInputs int                `json:"pendingInputs,omitempty"`
}
