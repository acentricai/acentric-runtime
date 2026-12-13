package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestWorkerdAudioTransport(t *testing.T) {
	harness.Spec(t, "BUND-003")
	w := harness.StartWorkerd(t)
	if w == nil {
		t.Skip("workerd unavailable")
	}
	sdk, err := os.ReadFile(filepath.Join(harness.RepoRoot(t), "sdk", "agent", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	code := strings.ReplaceAll(string(sdk), "export ", "") + `
export default new Agent({
  providers: [{id:'openai'}], instructions:'Listen',
  inputs:{clip:{
    schema:{'~standard':{version:1,vendor:'test',validate:value=>({value}),jsonSchema:{input:()=>({type:'object'})}}},
    handler: ({data})=>[{type:'audio',source:{type:'base64',mediaType:'audio/wav',data}}],
  }},
});`
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if _, err := w.Inspect(ctx, "audio", code); err != nil {
		t.Fatal(err)
	}
	const n = 50<<20 - 24
	raw := json.RawMessage(`{"data":"` + strings.Repeat("A", n) + `"}`)
	out, err := w.Call(ctx, "audio", "", nil, protocol.BundleOp{Op: protocol.BundleOpInputHandle, Type: "clip", Payload: raw}, protocol.BundleContext{}, &harness.BundleHostFuncs{})
	if err != nil || !out.OK || !bytes.Contains(out.Value, raw[1:len(raw)-1]) {
		t.Fatalf("audio roundtrip: %v, error %+v, length %d", err, out.Error, len(out.Value))
	}
}
