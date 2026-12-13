package engine

import (
	"context"

	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// MachineRunner is the narrow surface the central engine requires from internal/machines
// for actor bash execution, scheduled bash checks, and bundle isolate file bridging.
type MachineRunner interface {
	ExecOnMachine(ctx context.Context, idOrName string, req machines.MachineExecRequest) (machines.MachineExecResult, error)
	AwaitOnMachine(ctx context.Context, machineID, actorID, cmdID string) (machines.MachineExecResult, error)
	StopCommandInternal(ctx context.Context, idOrName, actorID, cmdID string)
	ReadFileInternal(ctx context.Context, idOrName, path string, from, max int64) ([]byte, int64, error)
	WriteFileInternal(ctx context.Context, idOrName, path string, from int64, data []byte) (int64, error)
}

// SearchSettings is the narrow interface the engine requires from server settings
// to check and resolve fallback web search credentials.
type SearchSettings interface {
	ResolveSearch(ctx context.Context) (provider string, apiKey string, ok bool, err error)
	SetSearchValidator(fn func(ctx context.Context, provider, apiKey string) error)
}

// toolKind classifies a tool name for observability metrics ([SRV-038]).
func toolKind(name string) string {
	switch name {
	case "code", "bash", "stop":
		return "task"
	case protocol.VideoMetadataCall, protocol.VideoReadCall, "spawn_agent", "message_agent", "schedule", "web_search":
		return "engine"
	}
	return "agent"
}
