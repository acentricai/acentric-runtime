package conformance_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestVideoClientReads(t *testing.T) {
	harness.Spec(t, "HAR-034")
	harness.Spec(t, "HAR-022")
	harness.Spec(t, "HAR-004")
	harness.Spec(t, "HAR-027")
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip("needs FFmpeg for media test")
		}
	}
	file := filepath.Join(t.TempDir(), "fixture.mp4")
	cmd := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=96x64:rate=8:duration=2", "-f", "lavfi", "-i", "sine=duration=2", "-c:v", "mpeg4", "-c:a", "aac", file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("test clip: %v %s", err, out)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	b64 := base64.StdEncoding.EncodeToString(raw)
	api := newStandIn(t)
	var calls atomic.Int32
	meta := fmt.Sprintf(`{"type":"video_metadata_call","execution":"client","id":"vm1","call_id":"m1","video_id":%q}`, digest)
	read := fmt.Sprintf(`{"type":"video_read_call","execution":"client","status":"completed","id":"vr1","call_id":"r1","video_id":%q,"start_seconds":0.25,"end_seconds":1.25,"frames":{"fps":2,"crop":{"x":8,"y":8,"width":64,"height":48},"size":{"width":32,"height":24}},"modalities":["frames","audio"],"compression":0.05}`, digest)
	unknown := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(meta, digest, strings.Repeat("e", 64)), "vm1", "vm2"), "m1", "m2")
	var compact atomic.Bool
	api.answers(func(w http.ResponseWriter, r *http.Request, b map[string]any) {
		if r.URL.Path == "/v1/models" {
			writeStatus(w, 200, nil, "{}")
			return
		}
		body, _ := json.Marshal(b)
		if bytes.Contains(body, []byte(b64)) {
			t.Error("original uploaded")
		}
		if bytes.Contains(body, []byte("compaction_trigger")) {
			compact.Store(true)
			writeStatus(w, 200, nil, `{"object":"response","status":"completed","output":[{"type":"compaction","encrypted_content":"sealed"}]}`)
			return
		}
		switch calls.Add(1) {
		case 1:
			writeStatus(w, 200, nil, fmt.Sprintf(`{"object":"response","status":"completed","output":[{"type":"reasoning","encrypted_content":"thought"},%s,%s,%s]}`, meta, read, unknown))
		default:
			n := 100
			if strings.Contains(string(body), "compact now") && !compact.Load() {
				n = 990000
			}
			writeStatus(w, 200, nil, fmt.Sprintf(`{"object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":%d,"output_tokens":1}}`, n))
		}
	})
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{})
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	url := api.server.URL
	const code = "// client reads"
	reserve := 10
	def := protocol.AgentDefinition{Providers: []protocol.AgentProviderDef{{ID: "openai", Compaction: map[string]protocol.ModelCompaction{"gpt-6.3-astra": {RetainRecentTokens: &reserve}}}}, Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "inspect"}, Inputs: []protocol.AgentInputDef{{Type: "clip", Schema: map[string]any{"type": "object"}}}}
	rt.RegisterScriptedBundle(code, def, nil, nil, nil)
	rt.SetInputHandler(code, func(_ string, payload json.RawMessage) protocol.CallOutcome {
		var msg struct{ Parts json.RawMessage }
		_ = json.Unmarshal(payload, &msg)
		return protocol.CallOutcome{OK: true, Value: msg.Parts}
	})
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{Provider: "openai", Name: "video", APIKey: "k", BaseURL: &url}, "", nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{Agent: "video", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: code}, "", nil)
	create := func() string {
		var created protocol.CreateActorResponse
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/video/actors", protocol.CreateActorRequest{Model: protocol.ActorModel{Provider: "openai", ID: "gpt-6.3-astra", Reasoning: "low"}}, "", &created)
		if resp.StatusCode != 201 {
			t.Fatalf("create %d", resp.StatusCode)
		}
		return created.Actor.ID
	}
	actor := create()
	send := func(id, parts string, want int) {
		t.Helper()
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+id+"/inputs", protocol.SendInputRequest{Type: "clip", Payload: json.RawMessage(`{"parts":` + parts + `}`)}, "", nil)
		if resp.StatusCode != want {
			t.Fatalf("input: got %d want %d", resp.StatusCode, want)
		}
		if want == 202 {
			rt.WaitActorIdle(t, id)
		}
	}
	send(actor, `[{"type":"video","source":{"type":"url","url":"file:///secret"}}]`, 400)
	send(actor, fmt.Sprintf(`[{"type":"video","source":{"type":"base64","mediaType":"video/mp4","data":%q}}]`, b64), 202)
	if calls.Load() != 2 {
		t.Fatalf("expected read and continuation, got %d", calls.Load())
	}
	send(create(), fmt.Sprintf(`[{"type":"video","source":{"type":"blob","mediaType":"video/mp4","digest":%q,"size":1}}]`, digest), 400)
	last := func() string { body, _ := api.last(); data, _ := json.Marshal(body); return string(data) }
	check := func(wants ...string) {
		t.Helper()
		s := last()
		for _, want := range wants {
			if !strings.Contains(s, want) {
				t.Fatalf("missing %s in %.450s", want, s)
			}
		}
	}
	check(`"type":"input_video_reference"`, digest, `"compression":0.05`, "thought", `"store":false`, `"type":"video_read"`, `"type":"video_metadata_call_output"`, `"source_fps":8`, `"has_audio":true`, `"duration_seconds":2`, `"start_seconds":0.25`, "data:audio/wav;base64,UklGR")
	if strings.Count(last(), `"type":"video_read"`) != 1 || strings.Count(last(), `"execution":"client"`) < 8 {
		t.Fatal("expected one client video tool and matching calls, outputs and reference")
	}
	var req struct {
		Input []struct {
			Type   string
			CallID string `json:"call_id"`
			Output json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(last()), &req); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range req.Input {
		if !strings.HasSuffix(item.Type, "_call_output") {
			continue
		}
		ids = append(ids, item.CallID)
		if item.CallID == "m2" && !bytes.HasPrefix(item.Output, []byte{'"'}) {
			t.Fatal("unknown video lacked diagnostic")
		}
		if item.CallID != "r1" {
			continue
		}
		var media struct {
			Audio struct {
				URL   string  `json:"audio_url"`
				Start float64 `json:"start_seconds"`
			}
			Frames []struct {
				Time float64 `json:"timestamp_seconds"`
				URL  string  `json:"image_url"`
			}
		}
		if json.Unmarshal(item.Output, &media) != nil || len(media.Frames) != 2 {
			t.Fatalf("wrong frame count: %.150s", item.Output)
		}
		audio, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(media.Audio.URL, "data:audio/wav;base64,"))
		if err != nil || len(audio) != 48044 || media.Audio.Start != 0.25 {
			t.Fatalf("soundtrack %d bytes at %v: %v", len(audio), media.Audio.Start, err)
		}
		for i, f := range media.Frames {
			data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(f.URL, "data:image/jpeg;base64,"))
			if err != nil {
				t.Fatal(err)
			}
			img, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil || img.Bounds().Dx() != 32 || img.Bounds().Dy() != 24 || f.Time != 0.25+float64(i)/2 {
				t.Fatalf("frame %d at %f: %v", i, f.Time, err)
			}
		}
	}
	if strings.Join(ids, ",") != "m1,r1,m2" {
		t.Fatalf("results %v", ids)
	}
	for _, m := range messagesOf(t, rt, actor) {
		if bytes.Contains(m.Data, []byte("base64")) || bytes.Contains(m.Data, []byte(b64)) {
			t.Fatal("inline media in log")
		}
	}
	setLevel(t, rt, actor, protocol.UpdateActorModel{ID: str("gpt-6.2-sol")})
	send(actor, `"switch"`, 202)
	check("does not support video")
	if strings.Contains(last(), "video_") || strings.Contains(last(), digest) || strings.Contains(last(), "base64") {
		t.Fatal("video leaked on switch")
	}
	setLevel(t, rt, actor, protocol.UpdateActorModel{ID: str("gpt-6.3-astra")})
	send(actor, `"compact now"`, 202)
	check("video_read_call_output", "data:image/jpeg")
	send(actor, `"after"`, 202)
	check("sealed", digest, "input_video_reference")
	if !compact.Load() || strings.Contains(last(), "video_read_call_output") {
		t.Fatal("expected compacted history with original reference only")
	}
	// Restart after the native call was committed, before the decoder ran.
	var call map[string]any
	_ = json.Unmarshal([]byte(meta), &call)
	call["call_id"] = "recovered"
	rt.AppendActorMessage(t, actor, "assistant", protocol.AssistantMessage{Provider: "openai", Model: "gpt-6.3-astra", Role: "assistant", Content: []map[string]any{call}})
	args, _ := json.Marshal(map[string]any{"video_id": digest, "mediaType": "video/mp4"})
	rt.SeedPendingCrash(t, actor, []harness.PendingCrashCall{{ToolName: "@video_metadata_call", CallID: "recovered", ArgsJSON: args, RetrySafe: true}})
	rt.RecoverActor(t, actor)
	rt.WaitActorIdle(t, actor)
	check(`"call_id":"recovered"`, `"source_fps":8`, `"type":"video_metadata_call_output"`)
	if len(rt.PendingToolCalls(t, actor)) != 0 {
		t.Fatal("read left pending")
	}
}
