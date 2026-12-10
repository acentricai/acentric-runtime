package claude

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
	providerID = "claude"
	// apiFormat is the wire format of the answers: Claude Code's are Anthropic's messages.
	apiFormat = protocol.FormatAnthropicMessages
	// defaultIdle: a session at rest is resumed at its next call in a second or two.
	defaultIdle = 2 * time.Minute
	// sessionBytes is the memory a session's process is taken to hold, for how many the host
	// can keep.
	sessionBytes = 600 << 20
)

// Provider is Claude, on the plans of accounts signed in with Claude Code.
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

// Bootstrap installs the Claude Agent SDK if it is not, or is at another version, and returns
// the provider.
func Bootstrap(ctx context.Context, opts BootstrapOptions) (*Provider, error) {
	inst, err := EnsureSDK(ctx, opts)
	if err != nil {
		return nil, err
	}
	return NewFromInstallation(inst, opts), nil
}

// NewFromInstallation makes the provider of an SDK installed.
func NewFromInstallation(inst SDKInstallation, opts BootstrapOptions) *Provider {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	node := opts.NodeBinary
	if node == "" {
		node = "node"
	}
	idle := opts.IdleAfter
	if idle <= 0 {
		idle = defaultIdle
	}
	maxSessions := opts.MaxSessions
	if maxSessions <= 0 {
		maxSessions = max(2, int(memoryOf()/sessionBytes))
	}
	report := opts.Report
	if report == nil {
		report = func(line string) { slog.Warn(line, "from", "claude") }
	}
	prog := program{binary: inst.BinaryPath, accounts: filepath.Join(inst.HomeDir, "accounts"), env: os.Getenv}
	p := &Provider{
		program: prog,
		now:     now,
		signIns: make(map[string]*waitingSignIn),
	}
	p.sessions = &sessions{
		program:     prog,
		nodeBinary:  node,
		sdkDir:      inst.SDKDir,
		hostDir:     filepath.Join(inst.HomeDir, "host"),
		workDir:     filepath.Join(inst.HomeDir, "work"),
		idle:        idle,
		maxSessions: maxSessions,
		report:      report,
		// The SDK says when a plan's limit lifts by the wall's clock.
		now:      time.Now,
		read:     p.Read,
		live:     make(map[string]*session),
		byHandle: make(map[int64]*session),
	}
	return p
}

func (p *Provider) VerifyAPIKey(context.Context, protocol.Secret, string) error {
	return &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "Claude is signed in to with Claude Code, and takes no API key"}
}

// Generate is one call of the model, on the conversation's session.
func (p *Provider) Generate(ctx context.Context, req providers.GenerateRequest) (providers.GenerateResult, error) {
	if req.CacheRetention != "" {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "Claude Code cannot be asked how long to keep its cache"}
	}
	start := p.now()
	home, err := parseLocalHome([]byte(req.Credential.Expose()))
	if err != nil {
		return providers.GenerateResult{}, err
	}
	if _, ok := description.Model(req.Model); !ok {
		return providers.GenerateResult{}, &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: fmt.Sprintf("%q is not one of Claude's models", req.Model)}
	}
	res, err := p.sessions.run(ctx, req, home)
	if err != nil {
		return providers.GenerateResult{}, err
	}
	res.Usage.DurationMs = p.now().Sub(start).Milliseconds()
	return res, nil
}

// DropSession stops an actor's live session, as when the actor switches away from Claude.
func (p *Provider) DropSession(actorID string) { p.sessions.drop(actorID) }

// Close stops every session's process, and every sign-in that waits for its code. Each
// session is resumed when it is called again.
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

// newUUID is a random UUID, as Claude Code names its sessions and entries.
func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func trimSpace(s string) string { return strings.TrimSpace(s) }
