package core

import "github.com/acentricai/acentric-runtime/internal/machines"

// Machine & sandbox contracts and service re-exported from internal/machines
// during modular extraction.
type (
	MachineRecord           = machines.MachineRecord
	MachineCommandRecord    = machines.MachineCommandRecord
	SandboxAccountRecord    = machines.SandboxAccountRecord
	SandboxTemplateRecord   = machines.SandboxTemplateRecord
	MachineExecRequest      = machines.MachineExecRequest
	MachineExecResult       = machines.MachineExecResult
	ToolProxyHandler        = machines.ToolProxyHandler
	MachineTransport        = machines.MachineTransport
	SandboxProvisionPayload = machines.SandboxProvisionPayload
	SandboxCreateParams     = machines.SandboxCreateParams
	TemplateBuildParams     = machines.TemplateBuildParams
	SandboxProvider         = machines.SandboxProvider
	SandboxProviderRegistry = machines.SandboxProviderRegistry
	ProviderSandbox         = machines.ProviderSandbox
	SandboxTimes            = machines.SandboxTimes
	MachineFilter           = machines.MachineFilter
	MachineService          = machines.MachineService
)

var (
	NewSandboxProviderRegistry = machines.NewSandboxProviderRegistry
	NewMachineService          = machines.NewMachineService
	DefaultSandboxTimes        = machines.DefaultSandboxTimes
	ErrSandboxBusy             = machines.ErrSandboxBusy
	ErrSandboxCredential       = machines.ErrSandboxCredential
	ErrSandboxGone             = machines.ErrSandboxGone
)
