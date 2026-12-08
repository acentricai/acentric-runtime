package sandbox

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// FakeProvider is a deterministic snapshot sandbox provider for black-box conformance tests.
type FakeProvider struct {
	mu          sync.Mutex
	sandboxes   map[string]protocol.SandboxState
	labels      map[string]map[string]string
	templates   map[string]bool
	startCalls  int
	stopCalls   int
	deleteCalls int
	listFails   bool
	onProvision func(params core.SandboxCreateParams)
	onStart     func(providerSandboxID string)
	onStop      func(providerSandboxID string)
}

var (
	_ core.SandboxProvider = (*FakeProvider)(nil)
	_ core.SandboxLister   = (*FakeProvider)(nil)
)

func NewFakeProvider() *FakeProvider {
	return &FakeProvider{
		sandboxes: make(map[string]protocol.SandboxState),
		labels:    make(map[string]map[string]string),
		templates: make(map[string]bool),
	}
}

func (f *FakeProvider) SetHooks(onProvision func(core.SandboxCreateParams), onStart func(string), onStop func(string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onProvision = onProvision
	f.onStart = onStart
	f.onStop = onStop
}

func (f *FakeProvider) Stats() (starts, stops, deletes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCalls, f.stopCalls, f.deleteCalls
}

func (f *FakeProvider) Spec() protocol.SandboxProvider {
	return protocol.SandboxProvider{
		ID:          "fake-cloud",
		Name:        "Fake Cloud Sandboxes",
		Auth:        "api_key",
		Idle:        "engine",
		Persistence: "persistent",
		Templates:   "snapshot",
		Sizing: protocol.SandboxSizing{
			Mode: "presets",
			Presets: []protocol.SandboxSizePreset{
				{ID: "small", Label: "Small", VCPU: 2, MemoryGB: 4, DiskGB: 20},
				{ID: "large", Label: "Large", VCPU: 8, MemoryGB: 16, DiskGB: 80},
			},
		},
	}
}

func (f *FakeProvider) WhoAmI(_ context.Context, apiKey protocol.Secret, _ map[string]string) (string, error) {
	if apiKey.Expose() != "sb-valid-key" {
		return "", errors.New("invalid sandbox provider apiKey")
	}
	return "org:acme-sandboxes", nil
}

func (f *FakeProvider) Create(_ context.Context, params core.SandboxCreateParams) (string, error) {
	f.mu.Lock()
	id := "psb_" + params.MachineID
	f.sandboxes[id] = protocol.SandboxRunning
	f.labels[id] = params.Labels
	hook := f.onProvision
	f.mu.Unlock()
	if hook != nil {
		hook(params)
	}
	return id, nil
}

func (f *FakeProvider) State(_ context.Context, _ protocol.Secret, _ map[string]string, id string) (protocol.SandboxState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.sandboxes[id]
	if !ok {
		return protocol.SandboxGone, nil
	}
	return st, nil
}

func (f *FakeProvider) Start(_ context.Context, _ protocol.Secret, _ map[string]string, id string, _ int) error {
	f.mu.Lock()
	f.startCalls++
	f.sandboxes[id] = protocol.SandboxRunning
	hook := f.onStart
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	return nil
}

func (f *FakeProvider) Stop(_ context.Context, _ protocol.Secret, _ map[string]string, id string) error {
	f.mu.Lock()
	f.stopCalls++
	f.sandboxes[id] = protocol.SandboxStopped
	hook := f.onStop
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	return nil
}

func (f *FakeProvider) KeepFor(_ context.Context, _ protocol.Secret, _ map[string]string, _ string, _ int) error {
	return nil
}

func (f *FakeProvider) Delete(_ context.Context, _ protocol.Secret, _ map[string]string, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	delete(f.sandboxes, id)
	delete(f.labels, id)
	return nil
}

// Lose is the provider no longer having a machine's sandbox, as when it is deleted at the provider.
func (f *FakeProvider) Lose(machineID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sandboxes, "psb_"+machineID)
	delete(f.labels, "psb_"+machineID)
}

// FailLists is whether asking which sandboxes it has fails, as when the provider can't be reached.
func (f *FakeProvider) FailLists(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listFails = fail
}

// List is the sandboxes it has with a label.
func (f *FakeProvider) List(_ context.Context, _ protocol.Secret, _ map[string]string, label, value string) ([]core.ProviderSandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listFails {
		return nil, errors.New("the fake provider can't be reached")
	}
	var found []core.ProviderSandbox
	for id, st := range f.sandboxes {
		if f.labels[id][label] == value {
			found = append(found, core.ProviderSandbox{ID: id, State: st, Labels: f.labels[id]})
		}
	}
	return found, nil
}

func (f *FakeProvider) BuildTemplate(_ context.Context, _ protocol.Secret, _ map[string]string, name string, src protocol.SandboxTemplateSource) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("ptpl_%s_%d", name, len(f.templates)+1)
	f.templates[id] = true
	return id, fmt.Sprintf("built snapshot %s (%s)", name, src.Type), nil
}

func (f *FakeProvider) DeleteTemplate(_ context.Context, _ protocol.Secret, _ map[string]string, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.templates, id)
	return nil
}
