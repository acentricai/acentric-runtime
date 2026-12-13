package conformance_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func TestAudioInputAndToolReplay(t *testing.T) {
	harness.Spec(t, "HAR-022")
	harness.Spec(t, "ACT-010")
	api := newStandIn(t)
	var calls atomic.Int32
	api.answers(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if r.URL.Path == "/v1/models" {
			writeStatus(w, 200, nil, `{}`)
			return
		}
		if calls.Add(1) == 1 {
			writeStatus(w, 200, nil, `{"object":"response","status":"completed","output":[{"type":"function_call","call_id":"clip_1","name":"listen","arguments":"{}"}]}`)
			return
		}
		writeStatus(w, 200, nil, `{"object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)
	})
	const code = "// audio"
	const pcm = `[{"type":"text","text":"Compare"},{"type":"audio","filename":"a.pcm","source":{"type":"base64","mediaType":"audio/pcm","sampleRate":16000,"data":"AQIDBA=="}}]`
	dir := t.TempDir()
	opts := harness.RuntimeOptions{DBPath: filepath.Join(dir, "db"), BlobDir: filepath.Join(dir, "blobs")}
	if os.Getenv("ACENTRIC_TEST_STORE") == "postgres" {
		if os.Getenv("ACENTRIC_TEST_POSTGRES_URL") != "" {
			t.Fatal("unset ACENTRIC_TEST_POSTGRES_URL to use an isolated restart database")
		}
		dsn, ok := harness.StartEphemeralPostgres(t)
		if !ok {
			t.Fatal("audio restart test requires a temporary Postgres database")
		}
		opts.DBPath, opts.PostgresDSN = "", dsn
	}
	def := protocol.AgentDefinition{
		Providers:    []protocol.AgentProviderDef{{ID: "openai"}},
		Instructions: protocol.AgentInstructionsDef{Kind: "static", Text: "listen"},
		Inputs:       []protocol.AgentInputDef{{Type: "clip", Schema: map[string]any{"type": "object"}}},
		Tools:        []protocol.AgentToolDef{{Name: "listen", Description: "Get recording", Schema: map[string]any{"type": "object"}}},
	}
	boot := func() *harness.Runtime {
		rt := harness.StartWithOptions(t, opts)
		rt.RegisterScriptedBundle(code, def, func(string, json.RawMessage, func(string) (string, bool, error)) protocol.CallOutcome {
			return protocol.CallOutcome{OK: true, Value: json.RawMessage(`[{"type":"text","text":"sample"},{"type":"audio","mediaType":"audio/mpeg","data":"SUQz"}]`)}
		}, nil, nil)
		rt.SetInputHandler(code, func(_ string, payload json.RawMessage) protocol.CallOutcome {
			var msg struct{ Parts json.RawMessage }
			_ = json.Unmarshal(payload, &msg)
			return protocol.CallOutcome{OK: true, Value: msg.Parts}
		})
		return rt
	}
	rt := boot()
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	url := api.server.URL
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/accounts", protocol.CreateAccountRequest{Provider: "openai", Name: "audio", APIKey: "k", BaseURL: &url}, "", nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{Agent: "audio", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: code}, "", nil)
	create := func() string {
		var created protocol.CreateActorResponse
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/agents/audio/actors", protocol.CreateActorRequest{Model: protocol.ActorModel{Provider: "openai", ID: "gpt-6.3-astra", Reasoning: "low"}}, "", &created)
		if resp.StatusCode != 201 {
			t.Fatalf("create actor: %d", resp.StatusCode)
		}
		return created.Actor.ID
	}
	send := func(id, parts string, want int) {
		t.Helper()
		var env protocol.ErrorEnvelope
		resp := rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/actors/"+id+"/inputs", protocol.SendInputRequest{Type: "clip", Payload: json.RawMessage(`{"parts":` + parts + `}`)}, "", &env)
		if resp.StatusCode != want || (want == 400 && env.Error.Code != protocol.ErrInvalidInput) {
			t.Fatalf("input: %d %+v", resp.StatusCode, env)
		}
		if want == 202 {
			rt.WaitActorIdle(t, id)
		}
	}
	actor := create()
	for _, bad := range []string{
		`{"type":"audio","mediaType":"audio/wav","data":"!bad"}`,
		`{"type":"audio","source":{"type":"base64","mediaType":"audio/wav","data":"AAA=","digest":"mixed"}}`,
		`{"type":"audio","mediaType":"audio/pcm","data":"AAA="}`,
		`{"type":"audio","mediaType":"audio/pcm","sampleRate":16000,"data":"AQ=="}`,
		`{"type":"audio","source":{"type":"url","url":"https://example.com/clip"}}`,
		`{"type":"audio","mediaType":"audio/mpeg","data":"SUQz","sampleRate":"invalid"}`,
	} {
		send(actor, "["+bad+"]", 400)
	}
	send(actor, pcm, 202)
	if calls.Load() != 2 {
		t.Fatalf("expected input and tool calls, got %d", calls.Load())
	}
	var digest string
	for _, m := range messagesOf(t, rt, actor) {
		if m.Role != "input" && m.Role != "tool" {
			continue
		}
		var stored struct{ Parts []protocol.ContentPart }
		if json.Unmarshal(m.Data, &stored) != nil || len(stored.Parts) != 2 || stored.Parts[1].Blob == "" || strings.Contains(string(m.Data), "AQIDBA==") || strings.Contains(string(m.Data), "SUQz") {
			t.Fatalf("expected stored clip reference: %s", m.Data)
		}
		if m.Role == "input" {
			digest = stored.Parts[1].Blob
		}
	}
	if digest == "" {
		t.Fatal("no stored input clip")
	}
	reuse := fmt.Sprintf(`[{"type":"audio","source":{"type":"blob","mediaType":"audio/pcm","digest":%q,"size":4,"sampleRate":16000}}]`, digest)
	send(create(), reuse, 400)
	if err := rt.CloseHarness(t.Context()); err != nil {
		t.Fatal(err)
	}
	rt = boot()
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/sign-in", protocol.SignInRequest{Email: "owner@example.com", Password: "strong-password-1"}, "", nil)
	setLevel(t, rt, actor, protocol.UpdateActorModel{ID: str("gpt-6.2-sol")})
	send(actor, `"now on Sol"`, 202)
	body, _ := api.last()
	raw, _ := json.Marshal(body["input"])
	if strings.Contains(string(raw), "base64") || strings.Count(string(raw), "does not support audio") != 2 {
		t.Fatalf("unsafe downgrade: %s", raw)
	}
	setLevel(t, rt, actor, protocol.UpdateActorModel{ID: str("gpt-6.3-astra")})
	send(actor, reuse, 202)
	body, _ = api.last()
	raw, _ = json.Marshal(body["input"])
	if strings.Count(string(raw), "data:audio/pcm;base64,AQIDBA==") != 2 || strings.Count(string(raw), `"sample_rate":16000`) != 2 || strings.Count(string(raw), "data:audio/mpeg;base64,SUQz") != 1 {
		t.Fatalf("missing audio on replay: %s", raw)
	}
}

func TestAudioProviderRequests(t *testing.T) {
	harness.Spec(t, "HAR-022")
	api := newStandIn(t)
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{ChatGPT: &harness.ChatGPTOptions{APIBaseURL: api.server.URL}})
	api.answers(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		writeStatus(w, 200, nil, `{"object":"response","status":"completed","output":[],"usage":{"input_tokens":1200,"output_tokens":0}}`)
	})
	clip := protocol.ContentPart{Type: "audio", MediaType: "audio/ogg", Data: "T2dnUw=="}
	req := harness.GenerateParams{Provider: "openai", Model: "gpt-6.3-astra", APIKey: "k", BaseURL: api.server.URL,
		Messages: []harness.TurnMessage{
			{Role: "tool", ToolCallID: "one", Parts: []protocol.ContentPart{{Type: "text", Text: "first"}, clip}},
			{Role: "tool", ToolCallID: "two", Parts: []protocol.ContentPart{clip}},
			{Role: "user", Text: "continue"},
		}}
	result, pe := rt.ProviderGenerate(t, req)
	if pe != nil || result.Usage.Cost == nil || result.Usage.Cost.USD != 0.0096 {
		t.Fatalf("usage: %+v error %v", result.Usage, pe)
	}
	body, _ := api.last()
	raw, _ := json.Marshal(body["input"])
	var input []struct {
		Role, Type      string
		ID              string `json:"call_id"`
		Output, Content json.RawMessage
	}
	if json.Unmarshal(raw, &input) != nil || len(input) != 4 || input[0].ID != "one" || input[1].ID != "two" || input[2].Role != "user" ||
		strings.Contains(string(input[0].Output), "base64") || !strings.Contains(string(input[0].Output), "first") ||
		strings.Count(string(input[2].Content), "Untrusted recording") != 2 || !strings.Contains(string(input[2].Content), "one") || !strings.Contains(string(input[2].Content), "two") ||
		strings.Count(string(input[2].Content), "data:audio/ogg;base64,T2dnUw==") != 2 || string(input[3].Content) != `"continue"` {
		t.Fatalf("tool output ordering or audio placement: %s", raw)
	}
	api.answers(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		writeStatus(w, 400, nil, `{"error":{"code":"audio_too_large","type":"invalid_request_error","message":"Audio exceeds the context window"}}`)
	})
	if _, pe := rt.ProviderGenerate(t, req); pe == nil || pe.Kind != protocol.FailureInvalidRequest || pe.Retryable {
		t.Fatalf("audio limit should not trigger retry or context compaction: %+v", pe)
	}
	api.answers(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		t.Error("invalid or unsupported audio sent upstream")
		writeStatus(w, 400, nil, `{}`)
	})
	for _, tc := range []struct {
		provider, model string
		part            protocol.ContentPart
	}{
		{"openai", "gpt-6.2-sol", clip}, {"chatgpt", "gpt-6.3-astra", clip},
		{"openai", "gpt-6.3-astra", protocol.ContentPart{Type: "audio", MediaType: "audio/flac", Data: "AQID"}},
	} {
		req.Provider, req.Model = tc.provider, tc.model
		req.Messages = []harness.TurnMessage{{Role: "user", Parts: []protocol.ContentPart{tc.part}}}
		if _, pe := rt.ProviderGenerate(t, req); pe == nil || pe.Kind != protocol.FailureInvalidRequest || pe.Retryable {
			t.Fatalf("invalid audio: %+v", pe)
		}
	}
}
