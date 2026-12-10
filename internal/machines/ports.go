package machines

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// MachineExecRequest specifies a bash command to run on a connected daemon. A command is named
// by its actor and CmdID, its task: a machine runs a command of one name once (machines/daemon.md).
type MachineExecRequest struct {
	CmdID     string
	Command   string
	Cwd       string
	Env       map[string]string
	ActorID   string
	HasTools  bool
	TimeoutMs int64
	// WantStdout asks for the command's stdout apart from its output, as a scheduled check's is.
	WantStdout bool
	// OnStarted, when set, is told once the machine has said that it has the command, with the
	// file its output is in there.
	OnStarted func(log string)
}

// MachineExecResult holds the completed output, log path, and `show` images from a daemon command.
type MachineExecResult struct {
	// Status is how it ended: exited, or stopped (by StoppedBy: stop, timeout or output).
	Status    string
	StoppedBy string
	// Exit is its exit status: that of the shell it ran under when it was stopped.
	Exit   int
	RanMs  int64
	Bytes  int64
	Lines  int
	Tail   string
	Stdout string
	Log    string
	Images []protocol.ShownImage
}

// ToolProxyHandler serves `tools` CLI requests sent from a daemon back to the engine over WS.
type ToolProxyHandler interface {
	HandleToolProxy(ctx context.Context, machineID string, req protocol.DaemonToolProxyRequest) (json.RawMessage, error)
}

// MachineTransport is the engine <-> daemon live WebSocket transport seam.
type MachineTransport interface {
	IsOnline(machineID string) bool
	// RunCommand asks a connected machine to run a command, and waits for its ending: across
	// lost connections, until ctx ends. A command the machine no longer has fails with
	// kit.ErrCommandLost (machines/daemon.md).
	RunCommand(ctx context.Context, machineID string, req MachineExecRequest) (MachineExecResult, error)
	// AwaitCommand waits for the ending of a command that was asked for before, as by an engine
	// that restarted since: the machine says on its next connection whether it has it.
	AwaitCommand(ctx context.Context, machineID, actorID, cmdID string) (MachineExecResult, error)
	// StopCommand asks for a command to be stopped. The asking is kept, and sent again when its
	// machine connects; the ending arrives as every ending does.
	StopCommand(ctx context.Context, machineID, actorID, cmdID string) error
	// Forget gives up every command waited for on a machine that was removed: each is lost.
	Forget(machineID string)
	ReadFile(ctx context.Context, machineID, path string, from, max int64) (data []byte, totalSize int64, err error)
	WriteFile(ctx context.Context, machineID, path string, from int64, data []byte) (int64, error)
	Upgrade(ctx context.Context, machineID, targetVersion, downloadURL, sha256Hex string) (newVersion string, err error)
	Disconnect(machineID string)
	// OnlineSince is when the machine's current connection was made, false when it has none.
	OnlineSince(machineID string) (time.Time, bool)
	// WaitOnline waits for a connection made at since or later (any, for the zero time).
	WaitOnline(ctx context.Context, machineID string, since time.Time) error
}

// SandboxProvisionPayload carries the one-time enrollment details passed into a new sandbox.
type SandboxProvisionPayload struct {
	ServerURL string `json:"serverUrl"`
	MachineID string `json:"machineId"`
	Token     string `json:"token"`
}

// SandboxCreateParams is what a sandbox is made with.
type SandboxCreateParams struct {
	MachineID string
	AccountID string
	Name      string
	// TemplateID is the provider's ID of the template it is made from.
	TemplateID string
	// Size is the ID of one of the provider's sizes, as its description has them.
	Size               string
	IdleTimeoutSeconds int
	IdempotencyKey     string
	Labels             map[string]string
	Provision          SandboxProvisionPayload
	APIKey             protocol.Secret
	Config             map[string]string
}

// TemplateBuildParams is what a template is built with: a fresh sandbox, the server's Linux
// machine program put in it, its script run, and its disk saved as SnapshotName.
type TemplateBuildParams struct {
	APIKey       protocol.Secret
	Config       map[string]string
	AccountID    string
	TemplateID   string
	Name         string
	SnapshotName string
	// Script is run before the disk is saved; empty for the base.
	Script         string
	IdempotencyKey string
	// Labels are given to the builder, to find it by when it is lost track of.
	Labels map[string]string
	// Binaries are the machine programs the server hands out: the builder's Linux one is put in.
	Binaries kit.MachineBinaryProvider
	// OnOutput is given what the build has written so far, as it writes it.
	OnOutput func(output string)
}

// SandboxProvider is a sandbox provider's adapter. It describes itself once, and does what the
// engine asks of the provider; what to ask, and when, is the engine's
// (specs/machines/engine.md).
type SandboxProvider interface {
	Describe() protocol.SandboxProvider
	// WhoAmI is who an API key is at the provider, to show; an error when it is refused.
	WhoAmI(ctx context.Context, apiKey protocol.Secret, config map[string]string) (accountLabel string, err error)
	Create(ctx context.Context, params SandboxCreateParams) (providerSandboxID string, err error)
	State(ctx context.Context, apiKey protocol.Secret, config map[string]string, providerSandboxID string) (protocol.SandboxState, error)
	Start(ctx context.Context, apiKey protocol.Secret, config map[string]string, providerSandboxID string, idleSeconds int) error
	Stop(ctx context.Context, apiKey protocol.Secret, config map[string]string, providerSandboxID string) error
	// KeepFor sets the idle timer of a provider whose idle is its own (SandboxIdleProvider).
	KeepFor(ctx context.Context, apiKey protocol.Secret, config map[string]string, providerSandboxID string, idleSeconds int) error
	Delete(ctx context.Context, apiKey protocol.Secret, config map[string]string, providerSandboxID string) error
	// List is the account's sandboxes with a label the engine gave them: what a build or a
	// create that was never answered left there.
	List(ctx context.Context, apiKey protocol.Secret, config map[string]string, label, value string) ([]ProviderSandbox, error)
	BuildTemplate(ctx context.Context, params TemplateBuildParams) (providerTemplateID string, output string, err error)
	DeleteTemplate(ctx context.Context, apiKey protocol.Secret, config map[string]string, providerTemplateID string) error
}

// SandboxProviderRegistry holds enabled SandboxProviders indexed by ID.
type SandboxProviderRegistry struct {
	mu        sync.RWMutex
	providers map[string]SandboxProvider
}

// NewSandboxProviderRegistry creates a registry pre-populated with sandbox providers.
func NewSandboxProviderRegistry(providers ...SandboxProvider) *SandboxProviderRegistry {
	r := &SandboxProviderRegistry{providers: make(map[string]SandboxProvider, len(providers))}
	for _, p := range providers {
		r.Register(p)
	}
	return r
}

func (r *SandboxProviderRegistry) Register(p SandboxProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[p.Describe().ID] = p
}

func (r *SandboxProviderRegistry) Get(id string) (SandboxProvider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	return p, ok
}

func (r *SandboxProviderRegistry) ListSpecs() []protocol.SandboxProvider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]protocol.SandboxProvider, 0, len(r.providers))
	for _, p := range r.providers {
		out = append(out, p.Describe())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
