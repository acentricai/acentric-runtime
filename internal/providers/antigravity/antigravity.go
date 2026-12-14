package antigravity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/anthropic"
)

const (
	// defaultIdle: a conversation at rest is loaded again at its next call in a few seconds.
	defaultIdle = 2 * time.Minute
	// sessionBytes is the memory a conversation's process is taken to hold.
	sessionBytes = 300 << 20
	// defaultCallLimit is how long a call waits in the CLI for its result before the turn is
	// cancelled: under the CLI's three minutes.
	defaultCallLimit = 170 * time.Second
)

// Provider is Antigravity, on the plans of accounts signed in with Google's Antigravity CLI.
type Provider struct {
	program  program
	sessions *sessions
	now      func() time.Time

	mu      sync.Mutex
	signIns map[string]*waitingSignIn
}

var (
	_ providers.ModelProvider        = (*Provider)(nil)
	_ providers.SignInReauthProvider = (*Provider)(nil)
	_ providers.SessionKeeper        = (*Provider)(nil)
	_ providers.ProviderCloser       = (*Provider)(nil)
)

// Bootstrap downloads the Antigravity CLI if it is not there, or is at another version, and
// returns the provider.
func Bootstrap(ctx context.Context, opts BootstrapOptions) (*Provider, error) {
	inst, err := EnsureCLI(ctx, opts)
	if err != nil {
		return nil, err
	}
	return NewFromInstallation(inst, opts)
}

// NewFromInstallation makes the provider of a CLI installed.
func NewFromInstallation(inst Installation, opts BootstrapOptions) (*Provider, error) {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	idle := opts.IdleAfter
	if idle <= 0 {
		idle = defaultIdle
	}
	maxSessions := opts.MaxSessions
	if maxSessions <= 0 {
		maxSessions = max(2, int(memoryOf()/sessionBytes))
	}
	callLimit := opts.CallLimit
	if callLimit <= 0 {
		callLimit = defaultCallLimit
	}
	report := opts.Report
	if report == nil {
		report = func(line string) { slog.Warn(line, "from", "antigravity") }
	}
	prog := program{binary: inst.BinaryPath, accounts: filepath.Join(inst.HomeDir, "accounts"), env: os.Getenv}
	p := &Provider{program: prog, now: now, signIns: make(map[string]*waitingSignIn)}
	s := &sessions{
		program:     prog,
		workDir:     filepath.Join(inst.HomeDir, "work"),
		idle:        idle,
		callLimit:   callLimit,
		maxSessions: maxSessions,
		report:      report,
		now:         time.Now,
		read:        p.Read,
		live:        make(map[string]*session),
		byPath:      make(map[string]*session),
	}
	mcp, err := startMCP(s.find)
	if err != nil {
		return nil, fmt.Errorf("serve the engine's tools to the Antigravity CLI: %w", err)
	}
	s.mcp = mcp
	p.sessions = s
	return p, nil
}

func (p *Provider) VerifyAPIKey(context.Context, protocol.Secret, string) error {
	return &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "Antigravity is signed in to with its CLI, and takes no API key"}
}

// Generate is one call of the model, on the conversation the CLI keeps.
func (p *Provider) Generate(ctx context.Context, req providers.GenerateRequest) (providers.GenerateResult, error) {
	if req.CacheRetention != "" {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "The Antigravity CLI cannot be asked how long to keep its cache"}
	}
	if req.Compact {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "Antigravity is compacted by a summary"}
	}
	start := p.now()
	home, err := parseLocalHome([]byte(req.Credential.Expose()))
	if err != nil {
		return providers.GenerateResult{}, err
	}
	if _, ok := description.Model(req.Model); !ok {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: fmt.Sprintf("%q is not one of Antigravity's models", req.Model)}
	}
	res, err := p.sessions.run(ctx, req, home)
	if err != nil {
		return providers.GenerateResult{}, err
	}
	res.Usage.DurationMs = p.now().Sub(start).Milliseconds()
	return res, nil
}

// DropSession stops an actor's conversation, as when the actor switches away from Antigravity.
func (p *Provider) DropSession(actorID string) { p.sessions.drop(actorID) }

// Close stops every conversation's process, and every sign-in that waits for its code.
func (p *Provider) Close() error {
	p.mu.Lock()
	for id, w := range p.signIns {
		delete(p.signIns, id)
		w.timer.Stop()
		w.login.cancelNow()
	}
	p.mu.Unlock()
	p.sessions.close()
	return nil
}

var anthropicCodec anthropic.Provider

func (p *Provider) Read(msg protocol.AssistantMessage) protocol.AssistantView {
	return anthropicCodec.Read(msg)
}

func (p *Provider) Encode(view protocol.AssistantView, model string) protocol.AssistantMessage {
	encoded := anthropicCodec.Encode(view, model)
	encoded.Provider = providerID
	return encoded
}

func (p *Provider) WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage {
	return anthropicCodec.WithoutReasoning(msg)
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "acct-" + hex.EncodeToString(b)
}

func randomKey() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func trimSpace(s string) string { return strings.TrimSpace(s) }
