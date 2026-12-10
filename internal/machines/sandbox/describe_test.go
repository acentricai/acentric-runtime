package sandbox

import (
	"testing"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Each description is whole: an ID and a name, who puts its sandboxes to sleep, and sizes of
// their own IDs, its default among them.
func TestDescriptionsAreWhole(t *testing.T) {
	for _, d := range []protocol.SandboxProvider{BoatDescription(), NewFakeProvider().Describe()} {
		if d.ID == "" || d.Name == "" {
			t.Errorf("%+v: no ID or name", d)
		}
		if d.Idle != protocol.SandboxIdleProvider && d.Idle != protocol.SandboxIdleEngine {
			t.Errorf("%s: idle %q", d.ID, d.Idle)
		}
		seen := map[string]bool{}
		for _, size := range d.Sizes {
			if size.ID == "" || size.Name == "" || size.VCPU <= 0 || size.MemoryGB <= 0 || seen[size.ID] {
				t.Errorf("%s: size %+v", d.ID, size)
			}
			seen[size.ID] = true
		}
		if _, ok := d.Size(d.DefaultSize); !ok {
			t.Errorf("%s: its default size %q is not one of its sizes", d.ID, d.DefaultSize)
		}
	}
}
