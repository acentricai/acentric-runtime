package harness

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

//go:embed claude_fake_sdk.mjs
var fakeClaudeSDK string

// FakeClaude is a stand-in for the Claude Agent SDK and its `claude` program: an `npm` that
// installs the fake SDK, a program that signs in with the code "good-code", and the script the
// fake model answers from. The provider's own host runs the fake SDK as it runs the real one.
type FakeClaude struct {
	// Dir is FAKE_CLAUDE_DIR: the script, the sessions' records, and the programs.
	Dir    string
	Binary string
	NPM    string

	mu   sync.Mutex
	next int
}

// FakeClaudeSession is what one session of the fake SDK was started with, heard and got.
type FakeClaudeSession struct {
	Options     map[string]any   `json:"options"`
	MCPServers  []string         `json:"mcpServers"`
	Listed      map[string]any   `json:"listed"`
	Heard       []map[string]any `json:"heard"`
	ResumedWith []map[string]any `json:"resumedWith"`
	Results     []struct {
		ID     string         `json:"id"`
		Result map[string]any `json:"result"`
	} `json:"results"`
	Stopped bool `json:"stopped"`
}

// NewFakeClaude makes the fake's folder, and points the fake SDK at it (FAKE_CLAUDE_DIR, which
// the provider's host inherits).
func NewFakeClaude(t *testing.T) *FakeClaude {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"script", "record", "sdk"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FAKE_CLAUDE_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "sdk", "index.mjs"), []byte(fakeClaudeSDK), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &FakeClaude{Dir: dir, Binary: filepath.Join(dir, "claude"), NPM: filepath.Join(dir, "npm")}
	program := `#!/bin/sh
echo "CMD:$*" >> "` + filepath.Join(dir, "claude.log") + `"
case "$1 $2" in
  "auth status")
    if [ -f "$CLAUDE_CONFIG_DIR/signed-in" ]; then
      echo '{"loggedIn": true, "email": "ada@example.test", "subscriptionType": "max"}'
    else
      echo '{"loggedIn": false}'
    fi ;;
  "auth logout") rm -f "$CLAUDE_CONFIG_DIR/signed-in"; echo "Signed out" ;;
  "auth login")
    echo "ARGS:$*" >> "` + filepath.Join(dir, "claude.log") + `"
    echo "Opening browser to sign in..."
    echo "If the browser didn't open, visit:"
    echo "https://claude.ai/oauth/authorize?z-$$"
    while true; do
      printf "Paste code here if prompted > "
      read code || exit 1
      if [ "$code" = "good-code" ]; then touch "$CLAUDE_CONFIG_DIR/signed-in"; echo "Signed in"; exit 0; fi
      echo "Invalid code"
    done ;;
esac
`
	if err := os.WriteFile(f.Binary, []byte(program), 0o755); err != nil {
		t.Fatal(err)
	}
	pkg := `{"name":"@anthropic-ai/claude-agent-sdk","version":"` + ClaudeSDKVersion() + `","type":"module","main":"index.mjs","exports":{".":"./index.mjs"}}`
	npm := `#!/bin/sh
echo "NPM:$* CWD:$(pwd)" >> "` + filepath.Join(dir, "npm.log") + `"
cmp -s package-lock.json "` + filepath.Join(dir, "sdk", "expected-lock") + `" || { echo "not the shipped lockfile" >&2; exit 1; }
rm -rf node_modules
mkdir -p node_modules/@anthropic-ai/claude-agent-sdk
cp "` + filepath.Join(dir, "sdk", "index.mjs") + `" node_modules/@anthropic-ai/claude-agent-sdk/index.mjs
cat > node_modules/@anthropic-ai/claude-agent-sdk/package.json <<'EOF'
` + pkg + `
EOF
`
	if err := os.WriteFile(f.NPM, []byte(npm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sdk", "expected-lock"), ClaudeShippedLock(), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// Options are the runtime's Claude options, with the fake's programs, for a server whose data
// is in dataDir.
func (f *FakeClaude) Options(dataDir string) *ClaudeOptions {
	return &ClaudeOptions{DataDir: dataDir, BinaryOverride: f.Binary, NPMBinary: f.NPM}
}

// Script adds answers of the fake model: each is {"content": [...], "stop": "...", "usage":
// {...}}, or {"fail": "...", "limited": true} for a call the SDK gives up on.
func (f *FakeClaude) Script(t *testing.T, answers ...map[string]any) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, answer := range answers {
		f.next++
		raw, _ := json.Marshal(answer)
		if err := os.WriteFile(filepath.Join(f.Dir, "script", fmt.Sprintf("%06d.json", f.next)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// ScriptLeft is how many answers of the script are still to be given.
func (f *FakeClaude) ScriptLeft(t *testing.T) int {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(f.Dir, "script", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return len(names)
}

// Sessions are the fake SDK's sessions, in the order they were started.
func (f *FakeClaude) Sessions(t *testing.T) []FakeClaudeSession {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(f.Dir, "record", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	out := make([]FakeClaudeSession, 0, len(names))
	for _, name := range names {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		var s FakeClaudeSession
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		out = append(out, s)
	}
	return out
}

// Log is what the fake `claude` program was asked to do.
func (f *FakeClaude) Log(t *testing.T) string {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(f.Dir, "claude.log"))
	return string(raw)
}

// Text is a scripted answer of text.
func ClaudeText(text string) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
}

// ClaudeCall is a scripted answer that calls a tool.
func ClaudeCall(id, name string, input map[string]any) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "tool_use", "id": id, "name": name, "input": input}},
		"stop":    "tool_use",
	}
}

// HeardText is the text of what a session heard, message by message.
func (s FakeClaudeSession) HeardText() []string {
	out := make([]string, 0, len(s.Heard))
	for _, h := range s.Heard {
		msg, _ := h["message"].(map[string]any)
		content, _ := msg["content"].([]any)
		var b strings.Builder
		for _, part := range content {
			if p, ok := part.(map[string]any); ok {
				if text, ok := p["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
		out = append(out, b.String())
	}
	return out
}

// SessionLog is a stream of an actor's session log.
func (r *Runtime) SessionLog(t *testing.T, actorID, stream string) []map[string]any {
	t.Helper()
	raw, err := r.store.ReadSessionLog(context.Background(), actorID, stream)
	if err != nil {
		t.Fatalf("read session log %s/%s: %v", actorID, stream, err)
	}
	out := make([]map[string]any, len(raw))
	for i, entry := range raw {
		if err := json.Unmarshal(entry, &out[i]); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// SessionLogStreams are the streams of an actor's session log.
func (r *Runtime) SessionLogStreams(t *testing.T, actorID string) []string {
	t.Helper()
	streams, err := r.store.SessionLogStreams(context.Background(), actorID)
	if err != nil {
		t.Fatal(err)
	}
	return streams
}

// ReplaceSessionLog puts a stream of an actor's session log in place, as after a sudden stop.
func (r *Runtime) ReplaceSessionLog(t *testing.T, actorID, stream string, entries []map[string]any) {
	t.Helper()
	raw := make([]json.RawMessage, len(entries))
	for i, entry := range entries {
		raw[i], _ = json.Marshal(entry)
	}
	if err := r.store.ReplaceSessionLog(context.Background(), actorID, stream, raw); err != nil {
		t.Fatal(err)
	}
}

// CloseProviders stops the providers' own processes, as the server does when it stops.
func (r *Runtime) CloseProviders() {
	r.registry.Close()
}
