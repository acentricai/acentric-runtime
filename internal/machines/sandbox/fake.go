package sandbox

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/acentricai/acentric-runtime/internal/machines"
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
	fails       map[string]error
	holds       map[string]chan struct{}
	onProvision func(params machines.SandboxCreateParams)
	onStart     func(providerSandboxID string)
	onStop      func(providerSandboxID string)
}

var _ machines.SandboxProvider = (*FakeProvider)(nil)

func NewFakeProvider() *FakeProvider {
	return &FakeProvider{
		sandboxes: make(map[string]protocol.SandboxState),
		labels:    make(map[string]map[string]string),
		templates: make(map[string]bool),
		fails:     make(map[string]error),
		holds:     make(map[string]chan struct{}),
	}
}

// Fail has calls of op fail with err, as when the provider refuses or can't be reached, or
// succeed again when err is nil: "create", "start", "stop", "delete", "build" or "deleteTemplate".
func (f *FakeProvider) Fail(op string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails[op] = err
}

// Hold has calls of it, "create" or "build", wait until release is called (or, for a build, its
// context ends), as a provider still working on them would.
func (f *FakeProvider) Hold(op string) (release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan struct{})
	f.holds[op] = ch
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			if f.holds[op] == ch {
				delete(f.holds, op)
			}
			f.mu.Unlock()
			close(ch)
		})
	}
}

func (f *FakeProvider) failing(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fails[op]; err != nil {
		return fmt.Errorf("the fake provider failed to %s: %w", op, err)
	}
	return nil
}

func (f *FakeProvider) wait(ctx context.Context, op string) error {
	f.mu.Lock()
	ch := f.holds[op]
	f.mu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *FakeProvider) SetHooks(onProvision func(machines.SandboxCreateParams), onStart func(string), onStop func(string)) {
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

// Describe is the fake: the engine puts its sandboxes to sleep, in two sizes.
func (f *FakeProvider) Describe() protocol.SandboxProvider {
	return protocol.SandboxProvider{
		ID:   "fake-cloud",
		Name: "Fake Cloud Sandboxes",
		Idle: protocol.SandboxIdleEngine,
		Sizes: []protocol.SandboxSize{
			{ID: "small", Name: "Small", VCPU: 2, MemoryGB: 4, DiskGB: 20},
			{ID: "large", Name: "Large", VCPU: 8, MemoryGB: 16, DiskGB: 80},
		},
		DefaultSize: "small",
	}
}

func (f *FakeProvider) WhoAmI(_ context.Context, apiKey protocol.Secret, _ map[string]string) (string, error) {
	if apiKey.Expose() != "sb-valid-key" {
		return "", errors.New("invalid sandbox provider apiKey")
	}
	return "org:acme-sandboxes", nil
}

func (f *FakeProvider) Create(ctx context.Context, params machines.SandboxCreateParams) (string, error) {
	if err := f.wait(ctx, "create"); err != nil {
		return "", err
	}
	if err := f.failing("create"); err != nil {
		return "", err
	}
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
	if err := f.failing("start"); err != nil {
		return err
	}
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
	if err := f.failing("stop"); err != nil {
		return err
	}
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
	if err := f.failing("delete"); err != nil {
		return err
	}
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
func (f *FakeProvider) List(_ context.Context, _ protocol.Secret, _ map[string]string, label, value string) ([]machines.ProviderSandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listFails {
		return nil, errors.New("the fake provider can't be reached")
	}
	var found []machines.ProviderSandbox
	for id, st := range f.sandboxes {
		if f.labels[id][label] == value {
			found = append(found, machines.ProviderSandbox{ID: id, State: st, Labels: f.labels[id]})
		}
	}
	return found, nil
}

func (f *FakeProvider) BuildTemplate(ctx context.Context, params machines.TemplateBuildParams) (string, string, error) {
	if err := f.wait(ctx, "build"); err != nil {
		return "", "", err
	}
	if err := f.failing("build"); err != nil {
		return "", "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("ptpl_%s_%d", params.Name, len(f.templates)+1)
	f.templates[id] = true
	return id, fmt.Sprintf("built snapshot %s", params.Name), nil
}

func (f *FakeProvider) DeleteTemplate(_ context.Context, _ protocol.Secret, _ map[string]string, id string) error {
	if err := f.failing("deleteTemplate"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.templates, id)
	return nil
}
