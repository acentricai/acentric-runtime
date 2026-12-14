package harness

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/providers/antigravity"
)

//go:embed antigravity_fake_agy.mjs
var fakeAgy string

// AntigravityOptions configures an optional Antigravity Plan provider in RuntimeOptions.
type AntigravityOptions struct {
	DataDir        string
	BinaryOverride string
	// DownloadBase and Release stand in for Google's bucket and the shipped release.
	DownloadBase string
	Release      []byte
	IdleAfter    time.Duration
	MaxSessions  int
	CallLimit    time.Duration
	Reports      func(line string)
}

// FakeAntigravity is a stand-in for Google's Antigravity CLI: a program that answers ACP from a
// script, calls the engine's tools over MCP, keeps a record of each conversation where the CLI
// does, and signs in with the code "good-code".
type FakeAntigravity struct {
	// Dir is FAKE_AGY_DIR: the script, the conversations' records, and the program's log.
	Dir    string
	Binary string

	mu   sync.Mutex
	next int
}

// FakeAgyConversation is what one conversation of the fake CLI was started with, told and got.
type FakeAgyConversation struct {
	SessionID string  `json:"sessionId"`
	BornAt    float64 `json:"bornAt"`
	Starts    []struct {
		How     string   `json:"how"`
		Agent   string   `json:"agent"`
		Cwd     string   `json:"cwd"`
		Append  string   `json:"append"`
		Eager   []string `json:"eager"`
		Servers []string `json:"servers"`
	} `json:"starts"`
	Config     [][2]string        `json:"config"`
	Prompts    [][]map[string]any `json:"prompts"`
	Listed     []string           `json:"listed"`
	AlwaysLoad bool               `json:"alwaysLoad"`
	Results    []struct {
		Name      string         `json:"name"`
		Args      map[string]any `json:"args"`
		Result    map[string]any `json:"result"`
		Cancelled bool           `json:"cancelled"`
	} `json:"results"`
}

// NewFakeAntigravity makes the fake's folder and its program.
func NewFakeAntigravity(t *testing.T) *FakeAntigravity {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake Antigravity CLI is a shell script")
	}
	dir := t.TempDir()
	for _, sub := range []string{"script", "record"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FAKE_AGY_DIR", dir)
	script := filepath.Join(dir, "fake_agy.mjs")
	if err := os.WriteFile(script, []byte(fakeAgy), 0o600); err != nil {
		t.Fatal(err)
	}
	node, err := lookNode()
	if err != nil {
		t.Skip("node is needed for the fake Antigravity CLI")
	}
	f := &FakeAntigravity{Dir: dir, Binary: filepath.Join(dir, "agy")}
	program := "#!/bin/sh\nFAKE_AGY_DIR='" + dir + "' exec '" + node + "' '" + script + "' \"$@\"\n"
	if err := os.WriteFile(f.Binary, []byte(program), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func lookNode() (string, error) {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		p := filepath.Join(dir, "node")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", os.ErrNotExist
}

// Options are the runtime's Antigravity options, with the fake's program, for a server whose
// data is in dataDir.
func (f *FakeAntigravity) Options(dataDir string) *AntigravityOptions {
	return &AntigravityOptions{DataDir: dataDir, BinaryOverride: f.Binary}
}

// Script adds answers of the fake model.
func (f *FakeAntigravity) Script(t *testing.T, answers ...map[string]any) {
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
func (f *FakeAntigravity) ScriptLeft(t *testing.T) int {
	t.Helper()
	names, _ := filepath.Glob(filepath.Join(f.Dir, "script", "*.json"))
	return len(names)
}

// Conversations are the fake CLI's conversations of actors, ordered by when they were first started.
func (f *FakeAntigravity) Conversations(t *testing.T) []FakeAgyConversation {
	t.Helper()
	names, _ := filepath.Glob(filepath.Join(f.Dir, "record", "*.json"))
	var all []FakeAgyConversation
	for _, name := range names {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		var c FakeAgyConversation
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		// A conversation the provider opens only to see whether the account is signed in
		// runs no agent of its own.
		if len(c.Starts) > 0 && c.Starts[0].Agent == "" {
			continue
		}
		all = append(all, c)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].BornAt < all[j].BornAt })
	return all
}

// Log is how the fake program was run.
func (f *FakeAntigravity) Log(t *testing.T) string {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(f.Dir, "agy.log"))
	return string(raw)
}

// AgyText is a scripted answer of text.
func AgyText(text string) map[string]any { return map[string]any{"text": text} }

// AgyCalls is a scripted answer that calls tools, each {name, args}.
func AgyCalls(text string, calls ...map[string]any) map[string]any {
	return map[string]any{"text": text, "calls": calls}
}

// AgyCall is one call of a scripted answer.
func AgyCall(name string, args map[string]any) map[string]any {
	return map[string]any{"name": name, "args": args}
}

// PromptText is the text of a prompt the fake CLI was given.
func PromptText(blocks []map[string]any) string {
	var b strings.Builder
	for _, block := range blocks {
		if text, ok := block["text"].(string); ok {
			b.WriteString(text)
		}
	}
	return b.String()
}

// FakeAgyRelease is a release of the fake CLI, served as Google's bucket would serve it: its
// release.json, where its file is served from, and how many times it was fetched.
type FakeAgyRelease struct {
	Release []byte
	Base    string
	fetched *int
	mu      *sync.Mutex
}

// Fetched is how many times the release's file was downloaded.
func (r FakeAgyRelease) Fetched() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return *r.fetched
}

// ServeFakeAgyRelease serves the fake program as this platform's file of a release, in a
// tar.gz as Google's is. With tampered, the release names another SHA-512 than the file has.
func (f *FakeAntigravity) ServeFakeAgyRelease(t *testing.T, version string, tampered bool) FakeAgyRelease {
	t.Helper()
	program, err := os.ReadFile(f.Binary)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "antigravity", Mode: 0o755, Size: int64(len(program)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(program)
	_ = tw.Close()
	_ = gz.Close()
	archive := buf.Bytes()
	sum := sha512.Sum512(archive)
	hash := hex.EncodeToString(sum[:])
	if tampered {
		hash = strings.Repeat("0", 128)
	}
	fetched, mu := new(int), &sync.Mutex{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*fetched++
		mu.Unlock()
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)
	arch := runtime.GOARCH
	target := runtime.GOOS + "_" + arch
	files := map[string]any{}
	for _, tg := range []string{target, target + "_musl"} {
		files[tg] = map[string]string{"url": "https://storage.googleapis.com/antigravity-public/antigravity-cli/" + version + "-1/x/cli.tar.gz", "sha512": hash}
	}
	rel, _ := json.Marshal(map[string]any{"version": version, "files": files})
	return FakeAgyRelease{Release: rel, Base: srv.URL, fetched: fetched, mu: mu}
}

// EnsureAntigravityCLI finds or downloads the CLI as a server with Antigravity does: the program,
// its version, and whether it was downloaded.
func EnsureAntigravityCLI(ctx context.Context, opts AntigravityOptions) (string, string, bool, error) {
	inst, err := antigravity.EnsureCLI(ctx, antigravity.BootstrapOptions{
		DataDir: opts.DataDir, BinaryOverride: opts.BinaryOverride, DownloadBase: opts.DownloadBase, Release: opts.Release,
	})
	return inst.BinaryPath, inst.Version, inst.Downloaded, err
}

// AntigravityCLIVersion is the version of the CLI the server installs.
func AntigravityCLIVersion() string { return antigravity.CLIVersion }
