package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
)

// MachineKind distinguishes user-hosted connected machines from engine-managed sandboxes.
type MachineKind string

const (
	MachineConnected MachineKind = "connected"
	MachineSandbox   MachineKind = "sandbox"
)

// SandboxState describes the compute lifecycle state of a sandbox machine.
type SandboxState string

const (
	SandboxStarting SandboxState = "starting"
	SandboxRunning  SandboxState = "running"
	SandboxStopping SandboxState = "stopping"
	SandboxStopped  SandboxState = "stopped"
	SandboxError    SandboxState = "error"
	SandboxGone     SandboxState = "gone"
	SandboxUnknown  SandboxState = "unknown"
)

// SandboxSizePreset defines one fixed compute tier on a preset-sized sandbox provider.
type SandboxSizePreset struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	VCPU     int    `json:"vcpu"`
	MemoryGB int    `json:"memoryGB"`
	DiskGB   int    `json:"diskGB,omitempty"`
}

// SandboxSizeRange defines min/max limits for custom-sized sandbox providers.
type SandboxSizeRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// SandboxSizing advertises how a sandbox provider sizes compute.
type SandboxSizing struct {
	Mode     string              `json:"mode"` // "presets" | "custom"
	Presets  []SandboxSizePreset `json:"presets,omitempty"`
	VCPU     *SandboxSizeRange   `json:"vcpu,omitempty"`
	MemoryGB *SandboxSizeRange   `json:"memoryGB,omitempty"`
	DiskGB   *SandboxSizeRange   `json:"diskGB,omitempty"`
}

// SandboxProvider is the read-only catalog entry returned by GET /v1/sandbox-providers.
type SandboxProvider struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Auth        string        `json:"auth"`        // "api_key" | "none"
	Idle        string        `json:"idle"`        // "provider" | "engine" | "none"
	Persistence string        `json:"persistence"` // "persistent" | "ephemeral"
	Templates   string        `json:"templates"`   // "snapshot" | "image" | "none"
	Sizing      SandboxSizing `json:"sizing"`
}

// SandboxProviderListResponse is returned by GET /v1/sandbox-providers.
type SandboxProviderListResponse struct {
	Items []SandboxProvider `json:"items"`
}

// SandboxAccount is one configured sandbox backend account (never exposes API keys).
type SandboxAccount struct {
	ID        string            `json:"id"`
	Provider  string            `json:"provider"`
	Name      string            `json:"name"`
	Account   *string           `json:"account"`
	Config    map[string]string `json:"config"`
	Sandboxes int               `json:"sandboxes"`
	CreatedAt int64             `json:"createdAt"`
}

// SandboxAccountListResponse is returned by GET /v1/sandbox-accounts.
type SandboxAccountListResponse struct {
	Items []SandboxAccount `json:"items"`
}

// CreateSandboxAccountRequest is the body of POST /v1/sandbox-accounts.
type CreateSandboxAccountRequest struct {
	Provider string            `json:"provider"`
	Name     string            `json:"name"`
	APIKey   string            `json:"apiKey,omitempty"`
	Config   map[string]string `json:"config,omitempty"`
}

// UpdateSandboxAccountRequest is the body of PATCH /v1/sandbox-accounts/{account}.
type UpdateSandboxAccountRequest struct {
	Name   *string           `json:"name,omitempty"`
	APIKey *string           `json:"apiKey,omitempty"`
	Config map[string]string `json:"config,omitempty"`
}

// SandboxTemplateSource defines either a build script or container image source.
type SandboxTemplateSource struct {
	Type   string `json:"type"` // "script" | "image"
	Script string `json:"script,omitempty"`
	Image  string `json:"image,omitempty"`
}

// SandboxTemplate is a reusable snapshot or image stored under a sandbox account.
type SandboxTemplate struct {
	ID                 string                `json:"id"`
	Account            string                `json:"account"`
	Name               string                `json:"name"`
	Base               bool                  `json:"base"`
	ProviderTemplateID *string               `json:"providerTemplateId"`
	Source             SandboxTemplateSource `json:"source"`
	Status             string                `json:"status"` // "building" | "ready" | "failed"
	Output             string                `json:"output"`
	Error              *string               `json:"error"`
	CreatedAt          int64                 `json:"createdAt"`
	FinishedAt         *int64                `json:"finishedAt"`
}

// SandboxTemplateListResponse is returned by GET /v1/sandbox-accounts/{account}/templates.
type SandboxTemplateListResponse struct {
	Items []SandboxTemplate `json:"items"`
}

// CreateSandboxTemplateRequest is the body of POST /v1/sandbox-accounts/{account}/templates.
type CreateSandboxTemplateRequest struct {
	Name   string `json:"name"`
	Script string `json:"script,omitempty"`
	Image  string `json:"image,omitempty"`
}

// MachineAgents are the agents whose actors may work on a machine ([MACH-021]): every agent
// (`"*"` in JSON), or these, by ID, which may be none.
type MachineAgents struct {
	All bool
	IDs []string
}

// AllAgents is every agent: `"*"`.
func AllAgents() *MachineAgents { return &MachineAgents{All: true} }

// Allows says whether an actor of the agent may work on the machine.
func (a MachineAgents) Allows(agentID string) bool {
	if a.All {
		return true
	}
	for _, id := range a.IDs {
		if id == agentID {
			return true
		}
	}
	return false
}

func (a MachineAgents) MarshalJSON() ([]byte, error) {
	if a.All {
		return []byte(`"*"`), nil
	}
	ids := a.IDs
	if ids == nil {
		ids = []string{}
	}
	return json.Marshal(ids)
}

func (a *MachineAgents) UnmarshalJSON(raw []byte) error {
	var all string
	if err := json.Unmarshal(raw, &all); err == nil {
		if all != "*" {
			return fmt.Errorf(`agents is "*" or a list of agent IDs, not %q`, all)
		}
		*a = MachineAgents{All: true}
		return nil
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return errors.New(`agents is "*" or a list of agent IDs`)
	}
	*a = MachineAgents{IDs: ids}
	return nil
}

// SandboxSizeSpec specifies compute size when provisioning a sandbox.
type SandboxSizeSpec struct {
	Preset   string `json:"preset,omitempty"`
	VCPU     int    `json:"vcpu,omitempty"`
	MemoryGB int    `json:"memoryGB,omitempty"`
	DiskGB   int    `json:"diskGB,omitempty"`
}

// SandboxDetails is attached to Machine when kind == "sandbox".
type SandboxDetails struct {
	Account            string          `json:"account"`
	Provider           string          `json:"provider"`
	ProviderSandboxID  *string         `json:"providerSandboxId"`
	Template           *string         `json:"template"`
	Size               SandboxSizeSpec `json:"size"`
	IdleTimeoutSeconds int             `json:"idleTimeoutSeconds"`
	State              SandboxState    `json:"state"`
}

// Machine is the unified runtime view for both connected hosts and sandboxes.
type Machine struct {
	ID   string      `json:"id"`
	Name string      `json:"name"`
	Kind MachineKind `json:"kind"`
	// Agents are the agents whose actors may work on it. It is for none until it is said which.
	Agents     MachineAgents   `json:"agents"`
	Enrolled   bool            `json:"enrolled"`
	Online     bool            `json:"online"`
	OS         *string         `json:"os"`
	Arch       *string         `json:"arch"`
	Home       *string         `json:"home"`
	Hostname   *string         `json:"hostname"`
	Version    *string         `json:"version"`
	Current    *bool           `json:"current"`
	Sandbox    *SandboxDetails `json:"sandbox"`
	CreatedAt  int64           `json:"createdAt"`
	EnrolledAt *int64          `json:"enrolledAt"`
	LastSeenAt *int64          `json:"lastSeenAt"`
}

// MachineListResponse is returned by GET /v1/machines.
type MachineListResponse struct {
	Items []Machine `json:"items"`
}

// CreateMachineRequest is the body of POST /v1/machines.
type CreateMachineRequest struct {
	Name string `json:"name"`
	// Agents are the agents whose actors may work on it: none without it.
	Agents *MachineAgents `json:"agents,omitempty"`
}

// MachineTokenResponse is returned by POST /v1/machines and POST /v1/machines/{machine}/token.
type MachineTokenResponse struct {
	Machine   Machine `json:"machine"`
	Token     string  `json:"token"`
	ExpiresAt int64   `json:"expiresAt"`
}

// UpdateMachineRequest is the body of PATCH /v1/machines/{machine}.
type UpdateMachineRequest struct {
	Name *string `json:"name,omitempty"`
	// Agents are the agents it is for from now on. Actors that are on it stay.
	Agents             *MachineAgents `json:"agents,omitempty"`
	IdleTimeoutSeconds *int           `json:"idleTimeoutSeconds,omitempty"`
}

// EnrolMachineRequest is the body of POST /v1/machines/{machine}/enrol.
type EnrolMachineRequest struct {
	Token     string `json:"token"`
	PublicKey string `json:"publicKey"` // base64 raw 32-byte Ed25519 public key
}

// EnrolMachineResponse is returned by POST /v1/machines/{machine}/enrol.
type EnrolMachineResponse struct {
	ID string `json:"id"`
}

// CreateSandboxRequest is the body of POST /v1/sandboxes.
type CreateSandboxRequest struct {
	Account  string          `json:"account"`
	Name     string          `json:"name,omitempty"`
	Template string          `json:"template,omitempty"`
	Size     SandboxSizeSpec `json:"size"`
	// Agents are the agents whose actors may work on it: none without it.
	Agents *MachineAgents `json:"agents,omitempty"`
	// IdleTimeoutSeconds is how long it may be idle before it sleeps: SandboxIdleDefault without it.
	IdleTimeoutSeconds int `json:"idleTimeoutSeconds,omitempty"`
	// Wait is the seconds the call waits for its daemon to connect: SandboxWaitDefault without it,
	// at most SandboxWaitMax. It answers when they run out.
	Wait *int `json:"wait,omitempty"`
}

// A sandbox's idle time, and how long its create waits, in seconds ([MACH-011]).
const (
	SandboxIdleDefault = 3600
	SandboxIdleMin     = 60
	SandboxIdleMax     = 2_592_000
	SandboxWaitDefault = 60
	SandboxWaitMax     = 120
)

// StartSandboxRequest is the body of POST /v1/machines/{machine}/start.
type StartSandboxRequest struct {
	Wait int `json:"wait,omitempty"`
}

// ShownImage represents one image captured by the `show` CLI helper during a bash command.
type ShownImage struct {
	Path      string `json:"path"`
	MediaType string `json:"mediaType"`
	Data      string `json:"data"` // base64
}

// MachineCommand represents one direct command executed on a machine.
type MachineCommand struct {
	ID        string       `json:"id"`
	Machine   string       `json:"machine"`
	Command   string       `json:"command"`
	Cwd       string       `json:"cwd"`
	Timeout   *int         `json:"timeout"` // seconds it may run; null for no limit
	Status    string       `json:"status"`  // starting | running | exited | stopped | failed | lost
	Exit      *int         `json:"exit"`
	StoppedBy string       `json:"stoppedBy,omitempty"`
	RanMs     int64        `json:"ranMs"`
	Bytes     int64        `json:"bytes"`
	Lines     int          `json:"lines"`
	Tail      string       `json:"tail"`
	Log       string       `json:"log"`
	Error     string       `json:"error,omitempty"`
	Images    []ShownImage `json:"images,omitempty"`
	StartedAt int64        `json:"startedAt"`
	EndedAt   *int64       `json:"endedAt"`
	// Output is, for one that has not ended, the end of what it has written so far: null when
	// that could not be read.
	Output *string `json:"output,omitempty"`
}

// MachineCommandListResponse is returned by GET /v1/machines/{machine}/commands.
type MachineCommandListResponse struct {
	Items []MachineCommand `json:"items"`
}

// RunMachineCommandRequest is the body of POST /v1/machines/{machine}/commands.
type RunMachineCommandRequest struct {
	Command string `json:"command"`
	// Cwd is where it starts: absolute, or from `~`. The home folder of the daemon's user without it.
	Cwd string `json:"cwd,omitempty"`
	// Timeout is the seconds it may run before it is stopped: no limit without it.
	Timeout int `json:"timeout,omitempty"`
	// Wait is the seconds the call waits for it to end: CommandWaitDefault without it, at most
	// CommandWaitMax. It goes on when they run out.
	Wait *int `json:"wait,omitempty"`
}

// How long a call waits for a direct command, in seconds ([MACH-004]).
const (
	CommandWaitDefault = 30
	CommandWaitMax     = 300
	// CommandStopWait is how long a call that stops a command waits for it to have ended.
	CommandStopWait = 20
	// RunningOutputBytes is the most of a running command's output a call is given: the end of it.
	RunningOutputBytes = 64 << 10
)

// MachineFileWriteResponse is returned by PUT /v1/machines/{machine}/files.
type MachineFileWriteResponse struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// --- Shared Engine <-> Daemon WebSocket Wire Protocol ---

// DaemonInfo is sent by acentric-machine after Ed25519 challenge-response authentication.
type DaemonInfo struct {
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Home     string `json:"home"`
	Hostname string `json:"hostname"`
	Version  string `json:"version"`
}

// DaemonToolProxyRequest is forwarded from `tools` CLI -> daemon -> engine over WS.
type DaemonToolProxyRequest struct {
	ActorID string          `json:"actorId"`
	Op      string          `json:"op"` // "servers" | "search" | "describe" | "call"
	Query   string          `json:"query,omitempty"`
	Server  string          `json:"server,omitempty"`
	Limit   int             `json:"limit,omitempty"`
	Name    string          `json:"name,omitempty"`
	Args    json.RawMessage `json:"args,omitempty"`
}

// DaemonCommandRef names a command on a machine: the actor it is for, and its task. A command
// of the machine's own, run from outside, is of the actor DaemonOwnActor.
type DaemonCommandRef struct {
	ActorID string `json:"actorId"`
	Task    string `json:"task"`
}

// DaemonOwnActor is the actor a machine's own commands are of: those run from outside, for no actor.
const DaemonOwnActor = "_machine"

// DaemonRunning is a command a daemon says runs on its machine, with where its output is.
type DaemonRunning struct {
	ActorID string `json:"actorId"`
	Task    string `json:"task"`
	Log     string `json:"log"`
}

// How a command ended, as its daemon says it ([MACH-016]).
const (
	// CommandExited is a command that ended by itself.
	CommandExited = "exited"
	// CommandStopped is a command its daemon ended: asked to, at its time limit, or for writing too much.
	CommandStopped = "stopped"
	// CommandLost is a command that is gone and left nothing to say how: its machine restarted,
	// or it was killed from outside.
	CommandLost = "lost"
)

// DaemonFrame is one multiplexed JSON message on the Engine <-> acentric-machine WebSocket.
//
// After `ready` the daemon sends `hello`, with the commands that run on its machine and those
// whose ending the engine has not acknowledged, and then each such `ended`. The engine asks for
// a command with `exec`, which is answered `exec_started` once it runs, and acknowledges each
// `ended` with `ack`: the daemon sends an ending again on every connection until it is
// acknowledged ([MACH-016]).
type DaemonFrame struct {
	Type string `json:"t"`
	ID   string `json:"id,omitempty"`

	// Which command an exec, stop_cmd, ended or ack is of: its actor is ActorID.
	Task string `json:"task,omitempty"`
	// hello: the commands that run, and those that ended and were not acknowledged.
	Running []DaemonRunning    `json:"running,omitempty"`
	Ended   []DaemonCommandRef `json:"ended,omitempty"`
	// ended: exited, stopped or lost, and what stopped it: stop, timeout or output.
	Status    string `json:"status,omitempty"`
	StoppedBy string `json:"by,omitempty"`
	// exec: the command's stdout is wanted apart from its output, as a scheduled check's is.
	WantStdout bool `json:"wantStdout,omitempty"`
	// upgrade_result: whether the program was replaced. The daemon becomes the new one.
	Updated bool `json:"updated,omitempty"`

	// Auth handshake
	Nonce     string      `json:"nonce,omitempty"`
	Signature string      `json:"sig,omitempty"`
	Info      *DaemonInfo `json:"info,omitempty"`

	// Command execution
	Command   string            `json:"command,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	ActorID   string            `json:"actorId,omitempty"`
	HasTools  bool              `json:"hasTools,omitempty"`
	TimeoutMs int64             `json:"timeoutMs,omitempty"`

	// Command result
	Exit   *int         `json:"exit,omitempty"`
	RanMs  int64        `json:"ranMs,omitempty"`
	Bytes  int64        `json:"bytes,omitempty"`
	Lines  int          `json:"lines,omitempty"`
	Tail   string       `json:"tail,omitempty"`
	Stdout string       `json:"stdout,omitempty"`
	Log    string       `json:"log,omitempty"`
	Images []ShownImage `json:"images,omitempty"`

	// File operations
	Path string `json:"path,omitempty"`
	From int64  `json:"from,omitempty"`
	Max  int64  `json:"max,omitempty"`
	Size int64  `json:"size,omitempty"`
	Data string `json:"data,omitempty"` // base64

	// Engine-proxied `tools` CLI
	ToolReq  *DaemonToolProxyRequest `json:"toolReq,omitempty"`
	ToolResp json.RawMessage         `json:"toolResp,omitempty"`

	// Daemon self-upgrade
	Version string `json:"version,omitempty"`
	URL     string `json:"url,omitempty"`
	SHA256  string `json:"sha256,omitempty"`

	// Error
	Error string `json:"error,omitempty"`
}
