package conformance_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/conformance/harness"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// call is a request to a server run as a program, with a bearer key, decoding its JSON answer.
func call(t *testing.T, method, url, bearer string, body any, out any) int {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func TestServerRefusesSettingsThatAreWrong(t *testing.T) {
	harness.Spec(t, "SRV-037")
	workerd := fakeWorkerd(t)
	keyFile := filepath.Join(t.TempDir(), "secret-key")
	if err := os.WriteFile(keyFile, []byte(strings.Repeat("ab", 32)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		env  []string
		said string
	}{
		{[]string{"ACENTRIC_PORT=abc"}, "ACENTRIC_PORT is a whole number from 0 to 65535, and is abc"},
		{[]string{"ACENTRIC_PORT=tcp://10.0.0.9:4000"}, "Set enableServiceLinks: false in the pod"},
		{[]string{"ACENTRIC_PUBLIC_URL=engine.example.com"}, "ACENTRIC_PUBLIC_URL is where the server is reached"},
		{[]string{"ACENTRIC_SECRET_KEY=short"}, "ACENTRIC_SECRET_KEY is 32 bytes, as 64 hex characters or as base64"},
		{[]string{"ACENTRIC_SECRET_KEY=" + strings.Repeat("cd", 32), "ACENTRIC_SECRET_KEY_FILE=" + keyFile}, "ACENTRIC_SECRET_KEY and ACENTRIC_SECRET_KEY_FILE are both given: give one"},
		{[]string{"ACENTRIC_SECRET_KEY_FILE=" + filepath.Join(t.TempDir(), "none")}, "which this server cannot read"},
		{[]string{"ACENTRIC_SECRET_KEYS_OLD=" + strings.Repeat("cd", 32)}, "ACENTRIC_SECRET_KEYS_OLD is given, and ACENTRIC_SECRET_KEY is not"},
		{[]string{"ACENTRIC_ADMIN_KEY=too-short"}, "ACENTRIC_ADMIN_KEY is 24 characters or more"},
		{[]string{"ACENTRIC_AGENT_NETWORK=lan"}, "ACENTRIC_AGENT_NETWORK is public or any, and is lan"},
		{[]string{"ACENTRIC_AGENT_NETWORK=any", "ACENTRIC_AGENT_NETWORK_ALLOW=10.0.0.0/8"}, "ACENTRIC_AGENT_NETWORK_ALLOW is for ACENTRIC_AGENT_NETWORK=public"},
		{[]string{"ACENTRIC_AGENT_NETWORK_ALLOW=intranet"}, "ACENTRIC_AGENT_NETWORK_ALLOW has intranet"},
		{[]string{"ACENTRIC_LOG_FORMAT=xml"}, "ACENTRIC_LOG_FORMAT is text or json, and is xml"},
		{[]string{"ACENTRIC_LOG_LEVEL=loud"}, "ACENTRIC_LOG_LEVEL is debug, info, warn, error, and is loud"},
		{[]string{"ACENTRIC_UPDATE_CHECK=maybe"}, "ACENTRIC_UPDATE_CHECK is on or off, and is maybe"},
		{[]string{"ACENTRIC_RETAIN_AUDIT=30m"}, "ACENTRIC_RETAIN_AUDIT is how long it is kept, such as 90d or 12h, from 1h to 36500d, and is 30m"},
		{[]string{"ACENTRIC_CLAUDE_IDLE=2m"}, "ACENTRIC_CLAUDE_IDLE is for a server that has ACENTRIC_CLAUDE=on"},
		{[]string{"ACENTRIC_ANTIGRAVITY=yes"}, "ACENTRIC_ANTIGRAVITY is on or off, and is yes"},
		{[]string{"ACENTRIC_ANTIGRAVITY_SESSIONS=4"}, "ACENTRIC_ANTIGRAVITY_SESSIONS is for a server that has ACENTRIC_ANTIGRAVITY=on"},
		{[]string{"ACENTRIC_ANTIGRAVITY=on", "ACENTRIC_ANTIGRAVITY_IDLE=5s"}, "ACENTRIC_ANTIGRAVITY_IDLE is a time such as 90s, 2m or 1h, from 10s to a day, and is 5s"},
		{[]string{"ACENTRIC_PORT=4321", "ACENTRIC_METRICS_PORT=4321"}, "ACENTRIC_METRICS_PORT is a port of its own"},
		{[]string{"ACENTRIC_CODE_PROCESSES=0"}, "ACENTRIC_CODE_PROCESSES is a whole number from 1 to 64, and is 0"},
		{[]string{"ACENTRIC_CODE_PROCESSES=65"}, "ACENTRIC_CODE_PROCESSES is a whole number from 1 to 64, and is 65"},
	} {
		p := runServer(t, c.env, "--workerd-bin="+workerd)
		out := p.ended(t, 30*time.Second)
		if !strings.Contains(out, "The server was not started: "+c.said) && !strings.Contains(out, c.said) {
			t.Fatalf("%v: expected %q, got:\n%s", c.env, c.said, out)
		}
		if code := p.cmd.ProcessState.ExitCode(); code != 2 {
			t.Fatalf("%v: expected exit status 2, got %d", c.env, code)
		}
	}
}

func TestServerListensWhereItsEnvironmentSays(t *testing.T) {
	harness.Spec(t, "SRV-037")
	workerd := fakeWorkerd(t)
	addr := freeAddr(t)
	host, port, _ := strings.Cut(addr, ":")
	data := filepath.Join(t.TempDir(), "kept")
	adminKey := strings.Repeat("k", 32)
	adminFile := filepath.Join(t.TempDir(), "admin-key")
	if err := os.WriteFile(adminFile, []byte(adminKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{0x42}, 32)
	keyFile := filepath.Join(t.TempDir(), "secret-key")
	if err := os.WriteFile(keyFile, []byte(base64.StdEncoding.EncodeToString(key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := runServerAt(t, "http://"+addr, data, []string{
		"ACENTRIC_HOST=" + host, "ACENTRIC_PORT=" + port, "ACENTRIC_DATA=" + data,
		"ACENTRIC_ADMIN_KEY_FILE=" + adminFile, "ACENTRIC_SECRET_KEY_FILE=" + keyFile,
		"ACENTRIC_UPDATE_CHECK=off", "ACENTRIC_LOG_FORMAT=json", "ACENTRIC_WORKERD_BIN=" + workerd,
	})
	p.healthy(t, 30*time.Second)
	if _, err := os.Stat(filepath.Join(data, "acentric.db")); err != nil {
		t.Fatalf("expected the database in ACENTRIC_DATA: %v", err)
	}

	// The admin key may do everything, and the server made no first key beside it.
	var me protocol.Principal
	if code := call(t, http.MethodGet, p.url+"/v1/me", adminKey, nil, &me); code != http.StatusOK || me.Kind != protocol.PrincipalKey || me.ID != "key_00000000000000000000000000" || me.Scope == nil || me.Scope.Kind != protocol.ScopeEngine {
		t.Fatalf("expected the admin key to be an engine key, got %d %+v", code, me)
	}
	if code := call(t, http.MethodGet, p.url+"/v1/me", adminKey+"x", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("expected another key to be refused, got %d", code)
	}
	if _, err := os.Stat(filepath.Join(data, "first-admin-key")); err == nil {
		t.Fatalf("a server with an admin key made a first key")
	}
	if _, err := os.Stat(filepath.Join(data, "master.key")); err == nil {
		t.Fatalf("the server wrote a key beside its database")
	}

	// ACENTRIC_UPDATE_CHECK=off asks nothing.
	var upd protocol.UpdatesResponse
	if code := call(t, http.MethodGet, p.url+"/v1/updates?refresh=true", adminKey, nil, &upd); code != http.StatusOK || upd.Check != "off" {
		t.Fatalf("expected the update check off, got %d %+v", code, upd)
	}

	// Its log is JSON, a line to an object.
	time.Sleep(200 * time.Millisecond)
	lines := strings.Split(strings.TrimSpace(p.printed()), "\n")
	listening := false
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("expected each line of the log to be JSON, got %q", line)
		}
		if entry["time"] == nil || entry["level"] == nil || entry["msg"] == nil {
			t.Fatalf("expected time, level and msg in %q", line)
		}
		if msg, _ := entry["msg"].(string); strings.Contains(msg, "listening on http://"+addr) {
			listening = true
		}
	}
	if !listening {
		t.Fatalf("expected the server to say where it listens, got:\n%s", p.printed())
	}
}

// Without ACENTRIC_HOST, a server listens on this machine alone.
func TestServerListensOnThisMachineAlone(t *testing.T) {
	harness.Spec(t, "SRV-037")
	workerd := fakeWorkerd(t)
	addr := freeAddr(t)
	_, port, _ := strings.Cut(addr, ":")
	data := t.TempDir()
	p := runServerAt(t, "http://"+addr, data, []string{"ACENTRIC_PORT=" + port, "ACENTRIC_DATA=" + data, "ACENTRIC_UPDATE_CHECK=off", "ACENTRIC_WORKERD_BIN=" + workerd})
	p.healthy(t, 30*time.Second)
	if !strings.Contains(p.printed(), "listening on http://127.0.0.1:"+port) {
		t.Fatalf("expected the server on 127.0.0.1:%s, got:\n%s", port, p.printed())
	}
}

func TestServerWithNoKeyMakesTheFirstOne(t *testing.T) {
	harness.Spec(t, "SRV-037")
	workerd := fakeWorkerd(t)
	p := runServer(t, []string{"ACENTRIC_UPDATE_CHECK=off"}, "--workerd-bin="+workerd)
	p.healthy(t, 30*time.Second)
	file := filepath.Join(p.data, "first-admin-key")
	info, err := os.Stat(file)
	if err != nil {
		t.Fatalf("expected the first key in %s: %v\n%s", file, err, p.printed())
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected the first key for its user alone, got %v", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(file)
	first := strings.TrimSpace(string(raw))
	if strings.Contains(p.printed(), first) {
		t.Fatalf("the first key was written to the log")
	}
	var me protocol.Principal
	if code := call(t, http.MethodGet, p.url+"/v1/me", first, nil, &me); code != http.StatusOK || me.Scope == nil || me.Scope.Kind != protocol.ScopeEngine {
		t.Fatalf("expected the first key to be an engine key, got %d %+v", code, me)
	}
	if !strings.Contains(p.printed(), "ACENTRIC_SECRET_KEY is not set") {
		t.Fatalf("expected a server without a key for secrets to say so, got:\n%s", p.printed())
	}
	// Text, a line for a person to read: warnings say so.
	if !strings.Contains(p.printed(), "warn: ACENTRIC_SECRET_KEY is not set") {
		t.Fatalf("expected a text log, got:\n%s", p.printed())
	}

	// Started again, it makes none: there is a way in.
	_ = p.cmd.Process.Kill()
	<-p.exited
	_ = os.Remove(file)
	addr := strings.TrimPrefix(p.url, "http://")
	again := runServerAt(t, p.url, p.data, []string{"ACENTRIC_UPDATE_CHECK=off"}, "serve", "--addr="+addr, "--data-dir="+p.data, "--workerd-bin="+workerd)
	again.healthy(t, 30*time.Second)
	if _, err := os.Stat(file); err == nil {
		t.Fatalf("a server that has a key made another first key")
	}
}

func TestServerDoesNotReadAKeyBesideItsDatabase(t *testing.T) {
	harness.Spec(t, "SRV-037")
	workerd := fakeWorkerd(t)
	addr := freeAddr(t)
	data := t.TempDir()
	key := strings.Repeat("ef", 32)
	if err := os.WriteFile(filepath.Join(data, "master.key"), []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"serve", "--addr=" + addr, "--data-dir=" + data, "--workerd-bin=" + workerd}
	out := runServerAt(t, "http://"+addr, data, []string{"ACENTRIC_UPDATE_CHECK=off"}, args...).ended(t, 30*time.Second)
	if !strings.Contains(out, "ACENTRIC_SECRET_KEY_FILE="+filepath.Join(data, "master.key")) {
		t.Fatalf("expected the server to say to give master.key as ACENTRIC_SECRET_KEY_FILE, got:\n%s", out)
	}
	// Given as the server's key, it starts.
	runServerAt(t, "http://"+addr, data, []string{"ACENTRIC_UPDATE_CHECK=off", "ACENTRIC_SECRET_KEY_FILE=" + filepath.Join(data, "master.key")}, args...).healthy(t, 30*time.Second)
}

func TestServerWithoutASecretKeyKeepsNoSecrets(t *testing.T) {
	harness.Spec(t, "SRV-037")
	rt := harness.StartWithOptions(t, harness.RuntimeOptions{NoSecretKey: true})
	rt.PauseAutoWake()
	rt.SetupOwner(t, "owner@example.com", "strong-password-1")
	rt.RegisterFakeBundle("// support", sampleSupportDefinition(), nil)
	rt.DoJSON(t, rt.Client, http.MethodPost, "/v1/deployments", protocol.DeployRequest{
		Agent: "support", Manifest: protocol.DeploymentManifest{Protocol: 1, SDK: "0.0.1"}, Code: "// support",
	}, "", nil)
	var env protocol.ErrorEnvelope
	resp := rt.DoJSON(t, rt.Client, http.MethodPut, "/v1/agents/support/secrets/SHOP_KEY", protocol.SetSecretRequest{Value: "v"}, "", &env)
	if resp.StatusCode != http.StatusServiceUnavailable || env.Error.Code != protocol.ErrUnavailable || !strings.Contains(env.Error.Message, "ACENTRIC_SECRET_KEY") {
		t.Fatalf("expected 503 for a secret on a server without a key, got %d %+v", resp.StatusCode, env)
	}
}
