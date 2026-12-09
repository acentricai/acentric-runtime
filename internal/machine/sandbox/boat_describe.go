package sandbox

import "github.com/acentricai/acentric-runtime/internal/protocol"

// BoatDescription is Boat (boat.dev, specs/machines/boat.md). It stops a sandbox itself, once
// a timer the engine sets runs out, and makes sandboxes in four sizes only.
func BoatDescription() protocol.SandboxProvider { return boatDescription }

var boatDescription = protocol.SandboxProvider{
	ID:   "boat",
	Name: "Boat",
	Idle: protocol.SandboxIdleProvider,
	Sizes: []protocol.SandboxSize{
		{ID: "small", Name: "Small", VCPU: 2, MemoryGB: 4},
		{ID: "default", Name: "Default", VCPU: 4, MemoryGB: 8},
		{ID: "large", Name: "Large", VCPU: 8, MemoryGB: 16},
		{ID: "xlarge", Name: "XLarge", VCPU: 16, MemoryGB: 32},
	},
	DefaultSize: "default",
}

// Describe is Boat.
func (b *BoatProvider) Describe() protocol.SandboxProvider { return boatDescription }
