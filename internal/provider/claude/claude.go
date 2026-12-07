package claude

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/anthropic"
)

const (
	apiFormat  = "anthropic-messages"
	signInWait = 10 * time.Minute
)

var (
	homeIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	authURLRe = regexp.MustCompile(`https://[^\s"'<>]+`)
)

// PassedHostEnv lists the minimal host environment variables forwarded to Claude Code
// (deliberately excluding any Anthropic API keys or custom base URLs).
var passedHostEnv = []string{"PATH", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL", "TZ"}

type localSignInCredential struct {
	Type string `json:"type"`
	Home string `json:"home"`
}

type pendingLogin struct {
	home   string
	again  bool
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	doneCh chan loginResult
	cancel context.CancelFunc
}

type loginResult struct {
	output string
	err    error
}

// Provider implements core.ModelProvider and core.SignInReauthProvider for Claude subscriptions.
type Provider struct {
	homeDir      string
	sdkDir       string
	binaryPath   string
	nodeBinary   string
	bridgeScript string
	now          func() time.Time
	models       []protocol.ProviderModel

	mu      sync.Mutex
	pending map[string]*pendingLogin
}

var (
	_ core.ModelProvider        = (*Provider)(nil)
	_ core.SignInReauthProvider = (*Provider)(nil)
)

// Bootstrap ensures the Claude Agent SDK is available (lazily installing if needed) and returns a ready Provider.
func Bootstrap(ctx context.Context, opts BootstrapOptions) (*Provider, error) {
	inst, err := EnsureSDK(ctx, opts)
	if err != nil {
		return nil, err
	}
	return NewFromInstallation(inst, opts), nil
}

// NewFromInstallation constructs a Claude Plan provider from a verified SDKInstallation.
func NewFromInstallation(inst SDKInstallation, opts BootstrapOptions) *Provider {
	nodeBin := opts.NodeBinary
	if nodeBin == "" {
		nodeBin = "node"
	}
	bridge := opts.BridgeScriptOverride
	if bridge == "" {
		bridge = defaultBridgeScript
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	rawModels := anthropic.CatalogModels()
	planModels := make([]protocol.ProviderModel, len(rawModels))
	for i, m := range rawModels {
		m.InputCostPer1M = 0
		m.OutputCostPer1M = 0
		planModels[i] = m
	}

	return &Provider{
		homeDir:      inst.HomeDir,
		sdkDir:       inst.SDKDir,
		binaryPath:   inst.BinaryPath,
		nodeBinary:   nodeBin,
		bridgeScript: bridge,
		now:          nowFn,
		models:       planModels,
		pending:      make(map[string]*pendingLogin),
	}
}

func (p *Provider) Spec() protocol.Provider {
	return protocol.Provider{
		ID:      "claude",
		Name:    "Claude",
		Auth:    protocol.ProviderAuth{Type: protocol.ProviderAuthSignIn, Flow: protocol.SignInFlowCode},
		Billing: protocol.BillingPlan,
		Capabilities: protocol.ProviderCapabilities{
			WebSearch:  true,
			Images:     true,
			Files:      true,
			Compaction: protocol.CompactionInside,
		},
		DefaultModel: "claude-opus-5-5",
		Models:       p.models,
		// Claude's thinking is tied to what came before it, on a plan as on a key.
		BindsReasoning: true,
	}
}

func (p *Provider) VerifyAPIKey(_ context.Context, _ protocol.Secret, _ string) error {
	return &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "claude uses sign_in auth"}
}

func (p *Provider) StartSignIn(ctx context.Context) (core.PendingSignInData, error) {
	return p.startLogin(ctx, "", false)
}

func (p *Provider) StartSignInAgain(ctx context.Context, existingCredential []byte) (core.PendingSignInData, error) {
	home, err := parseLocalHome(existingCredential)
	if err != nil {
		return core.PendingSignInData{}, err
	}
	return p.startLogin(ctx, home, true)
}

func (p *Provider) startLogin(_ context.Context, existingHome string, again bool) (core.PendingSignInData, error) {
	home := existingHome
	if home == "" {
		home = randomHomeID()
	}
	folder, err := p.ensureAccountHome(home)
	if err != nil {
		return core.PendingSignInData{}, &core.ProviderError{Kind: protocol.FailureOther, Message: err.Error()}
	}

	loginCtx, cancel := context.WithTimeout(context.Background(), signInWait+time.Minute)
	cmd := exec.CommandContext(loginCtx, p.binaryPath, "auth", "login")
	cmd.Dir = folder
	cmd.Env = append(p.accountEnv(folder), "BROWSER=true")

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return core.PendingSignInData{}, &core.ProviderError{Kind: protocol.FailureOther, Message: err.Error()}
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		cancel()
		return core.PendingSignInData{}, &core.ProviderError{Kind: protocol.FailureOther, Message: err.Error()}
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		cancel()
		_ = pr.Close()
		_ = pw.Close()
		return core.PendingSignInData{}, &core.ProviderError{Kind: protocol.FailureOther, Message: "claude auth login failed to start: " + err.Error()}
	}
	_ = pw.Close()

	urlCh := make(chan string, 1)
	doneCh := make(chan loginResult, 1)
	go func() {
		defer pr.Close()
		var buf bytes.Buffer
		scanner := bufio.NewScanner(pr)
		sentURL := false
		for scanner.Scan() {
			line := scanner.Text()
			buf.WriteString(line)
			buf.WriteByte('\n')
			if !sentURL {
				if u := authURLRe.FindString(line); u != "" {
					sentURL = true
					urlCh <- u
				}
			}
		}
		waitErr := cmd.Wait()
		doneCh <- loginResult{output: buf.String(), err: waitErr}
	}()

	var authURL string
	select {
	case authURL = <-urlCh:
	case res := <-doneCh:
		cancel()
		if !again {
			_ = os.RemoveAll(folder)
		}
		return core.PendingSignInData{}, &core.ProviderError{
			Kind:    protocol.FailureOther,
			Message: fmt.Sprintf("claude auth login exited before printing sign-in URL: %s", strings.TrimSpace(res.output)),
		}
	case <-time.After(30 * time.Second):
		cancel()
		if !again {
			_ = os.RemoveAll(folder)
		}
		return core.PendingSignInData{}, &core.ProviderError{
			Kind:    protocol.FailureOverloaded,
			Message: "timed out waiting for claude auth login URL",
		}
	}

	stateID := randomHomeID()
	p.mu.Lock()
	p.pending[stateID] = &pendingLogin{
		home:   home,
		again:  again,
		cmd:    cmd,
		stdin:  stdin,
		doneCh: doneCh,
		cancel: cancel,
	}
	p.mu.Unlock()

	return core.PendingSignInData{
		Flow:      protocol.SignInFlowCode,
		URL:       authURL,
		ExpiresAt: p.now().Add(signInWait).UnixMilli(),
		State:     stateID,
	}, nil
}

func (p *Provider) CompleteSignIn(ctx context.Context, stateID string, req protocol.CompleteSignInRequest) (core.SignInCredential, error) {
	code := strings.TrimSpace(req.Code)
	if code == "" {
		return core.SignInCredential{}, &core.ProviderError{
			Kind:        protocol.FailureInvalidRequest,
			Message:     "Paste the verification code shown by Claude",
			Recoverable: true,
		}
	}

	p.mu.Lock()
	pl, ok := p.pending[stateID]
	p.mu.Unlock()
	if !ok {
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureInvalidRequest, Message: "this sign-in is no longer waiting for its code"}
	}

	if _, err := io.WriteString(pl.stdin, code+"\n"); err != nil {
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureOther, Message: "failed to deliver code to claude auth login: " + err.Error()}
	}
	_ = pl.stdin.Close()

	var res loginResult
	select {
	case res = <-pl.doneCh:
	case <-ctx.Done():
		return core.SignInCredential{}, ctx.Err()
	case <-time.After(30 * time.Second):
		pl.cancel()
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureOverloaded, Message: "timed out waiting for claude auth login to accept code"}
	}
	pl.cancel()

	p.mu.Lock()
	delete(p.pending, stateID)
	p.mu.Unlock()

	if res.err != nil {
		if !pl.again {
			if folder, err := p.accountFolder(pl.home); err == nil {
				_ = os.RemoveAll(folder)
			}
		}
		return core.SignInCredential{}, &core.ProviderError{
			Kind:    protocol.FailureAuth,
			Message: fmt.Sprintf("Claude rejected the sign-in code: %s", strings.TrimSpace(res.output)),
		}
	}

	loggedIn, email, err := p.checkAuthStatus(ctx, pl.home)
	if err != nil {
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureOther, Message: err.Error()}
	}
	if !loggedIn {
		return core.SignInCredential{}, &core.ProviderError{Kind: protocol.FailureAuth, Message: "Claude Code accepted the code, but is not signed in"}
	}

	payload, err := json.Marshal(localSignInCredential{
		Type: string(protocol.CredentialLocalSignIn),
		Home: pl.home,
	})
	if err != nil {
		return core.SignInCredential{}, err
	}
	var emailPtr *string
	if email != "" {
		emailPtr = &email
	}
	return core.SignInCredential{
		Kind:    protocol.CredentialLocalSignIn,
		Payload: payload,
		Email:   emailPtr,
	}, nil
}

func (p *Provider) AbandonSignIn(_ context.Context, stateID string) error {
	p.mu.Lock()
	pl, ok := p.pending[stateID]
	if ok {
		delete(p.pending, stateID)
	}
	p.mu.Unlock()
	if !ok {
		return nil
	}
	pl.cancel()
	if !pl.again {
		if folder, err := p.accountFolder(pl.home); err == nil {
			_ = os.RemoveAll(folder)
		}
	}
	return nil
}

func (p *Provider) EndAccount(ctx context.Context, credBytes []byte) error {
	home, err := parseLocalHome(credBytes)
	if err != nil {
		return err
	}
	folder, err := p.accountFolder(home)
	if err != nil {
		return err
	}
	logoutCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(logoutCtx, p.binaryPath, "auth", "logout")
	cmd.Dir = folder
	cmd.Env = p.accountEnv(folder)
	_ = cmd.Run()
	return os.RemoveAll(folder)
}

func (p *Provider) Generate(ctx context.Context, req core.GenerateRequest) (core.GenerateResult, error) {
	start := p.now()
	home, err := parseLocalHome([]byte(req.Credential.Expose()))
	if err != nil {
		return core.GenerateResult{}, err
	}
	folder, err := p.ensureAccountHome(home)
	if err != nil {
		return core.GenerateResult{}, &core.ProviderError{Kind: protocol.FailureOther, Message: err.Error()}
	}

	model := req.Model
	if model == "" {
		model = p.Spec().DefaultModel
	}

	bridgeInput := map[string]any{
		"sdkDir":       p.sdkDir,
		"binary":       p.binaryPath,
		"workDir":      filepath.Join(p.homeDir, "work"),
		"home":         home,
		"model":        model,
		"sessionId":    req.SessionID,
		"systemPrompt": req.SystemPrompt,
		"messages":     req.Messages,
		"tools":        req.Tools,
		"reasoning":    string(req.Reasoning),
		"webSearch":    req.WebSearch,
		// Claude Code compacts the conversation it keeps past this size; the engine never does.
		"compactAt": req.CompactAt,
	}
	inBytes, err := json.Marshal(bridgeInput)
	if err != nil {
		return core.GenerateResult{}, err
	}

	cmd := exec.CommandContext(ctx, p.nodeBinary, "-e", p.bridgeScript)
	cmd.Dir = filepath.Join(p.homeDir, "work")
	cmd.Env = append(p.accountEnv(folder),
		"CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1",
		"CLAUDE_AGENT_SDK_CLIENT_APP=acentric",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY=1",
		"CLAUDE_CODE_DISABLE_CLAUDE_MDS=1",
		"DISABLE_AUTOUPDATER=1",
		"MAX_MCP_OUTPUT_TOKENS=500000",
		"CLAUDE_CODE_SILENT_TURN_REMINDER=0",
	)
	cmd.Stdin = bytes.NewReader(append(inBytes, '\n'))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return core.GenerateResult{}, ctx.Err()
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout.String())
		}
		if errMsg == "" {
			errMsg = err.Error()
		}
		return core.GenerateResult{}, &core.ProviderError{Kind: protocol.FailureOther, Message: "claude bridge error: " + errMsg}
	}

	var parsed struct {
		OK      bool             `json:"ok"`
		Kind    string           `json:"kind"`
		Message string           `json:"message"`
		Model   string           `json:"model"`
		Content []map[string]any `json:"content"`
		Usage   struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			WebSearches              int `json:"web_searches"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &parsed); err != nil {
		return core.GenerateResult{}, &core.ProviderError{
			Kind:    protocol.FailureOther,
			Message: fmt.Sprintf("decode claude bridge output: %v (%s)", err, strings.TrimSpace(stdout.String())),
		}
	}
	if !parsed.OK {
		kind := protocol.FailureOther
		switch parsed.Kind {
		case "auth":
			kind = protocol.FailureAuth
		case "rate_limit":
			kind = protocol.FailureRateLimit
		case "overloaded":
			kind = protocol.FailureOverloaded
		case "context_length":
			kind = protocol.FailureContextLength
		case "invalid_request":
			kind = protocol.FailureInvalidRequest
		}
		return core.GenerateResult{}, &core.ProviderError{
			Kind:      kind,
			Message:   parsed.Message,
			Retryable: kind == protocol.FailureRateLimit || kind == protocol.FailureOverloaded,
		}
	}
	if parsed.Model != "" {
		model = parsed.Model
	}

	totalIn := parsed.Usage.InputTokens + parsed.Usage.CacheReadInputTokens + parsed.Usage.CacheCreationInputTokens
	return core.GenerateResult{
		Message: protocol.AssistantMessage{
			Role:     "assistant",
			Provider: "claude",
			API:      apiFormat,
			Model:    model,
			Content:  parsed.Content,
		},
		Usage: protocol.Usage{
			TotalInput:  totalIn,
			Input:       parsed.Usage.InputTokens,
			CacheRead:   parsed.Usage.CacheReadInputTokens,
			CacheWrite:  parsed.Usage.CacheCreationInputTokens,
			Output:      parsed.Usage.OutputTokens,
			WebSearches: parsed.Usage.WebSearches,
			DurationMs:  p.now().Sub(start).Milliseconds(),
			Cost:        nil, // Plan billing: not charged per token
		},
	}, nil
}

func (p *Provider) Read(msg protocol.AssistantMessage) protocol.AssistantView {
	return anthropic.New(nil).Read(msg)
}

func (p *Provider) Encode(view protocol.AssistantView, model string) protocol.AssistantMessage {
	encoded := anthropic.New(nil).Encode(view, model)
	encoded.Provider = "claude"
	return encoded
}

func (p *Provider) WithoutReasoning(msg protocol.AssistantMessage) protocol.AssistantMessage {
	return anthropic.New(nil).WithoutReasoning(msg)
}

func (p *Provider) checkAuthStatus(ctx context.Context, home string) (bool, string, error) {
	folder, err := p.accountFolder(home)
	if err != nil {
		return false, "", err
	}
	statusCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(statusCtx, p.binaryPath, "auth", "status")
	cmd.Dir = folder
	cmd.Env = p.accountEnv(folder)
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return false, "", fmt.Errorf("claude auth status failed: %w", err)
	}
	var status struct {
		LoggedIn bool   `json:"loggedIn"`
		Email    string `json:"email"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &status); err != nil {
		return false, "", fmt.Errorf("claude auth status returned invalid JSON: %s", strings.TrimSpace(string(out)))
	}
	return status.LoggedIn, status.Email, nil
}

func (p *Provider) accountFolder(home string) (string, error) {
	if !homeIDRe.MatchString(home) {
		return "", fmt.Errorf("invalid claude account home %q", home)
	}
	return filepath.Join(p.homeDir, "accounts", home), nil
}

func (p *Provider) ensureAccountHome(home string) (string, error) {
	folder, err := p.accountFolder(home)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	// On macOS, symlink Library/Keychains to host user's keychains so Claude Code can store
	// per-CLAUDE_CONFIG_DIR OAuth entries in the login keychain cleanly.
	if runtime.GOOS == "darwin" {
		if hostHome, err := os.UserHomeDir(); err == nil && hostHome != "" && hostHome != folder {
			hostKeychains := filepath.Join(hostHome, "Library", "Keychains")
			target := filepath.Join(folder, "Library", "Keychains")
			if _, statErr := os.Stat(hostKeychains); statErr == nil {
				if _, lstatErr := os.Lstat(target); os.IsNotExist(lstatErr) {
					_ = os.MkdirAll(filepath.Join(folder, "Library"), 0o700)
					_ = os.Symlink(hostKeychains, target)
				}
			}
		}
	}
	return folder, nil
}

func (p *Provider) accountEnv(folder string) []string {
	env := make([]string, 0, len(passedHostEnv)+2)
	for _, k := range passedHostEnv {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, "HOME="+folder, "CLAUDE_CONFIG_DIR="+folder)
	return env
}

func parseLocalHome(raw []byte) (string, error) {
	var cred localSignInCredential
	if err := json.Unmarshal(raw, &cred); err != nil || cred.Type != string(protocol.CredentialLocalSignIn) || !homeIDRe.MatchString(cred.Home) {
		return "", &core.ProviderError{Kind: protocol.FailureAuth, Message: "This is not a valid Claude sign-in: sign in again"}
	}
	return cred.Home, nil
}

func randomHomeID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "acct-" + hex.EncodeToString(b)
}

// defaultBridgeScript is the thin Node NDJSON bridge that loads @anthropic-ai/claude-agent-sdk
// from req.sdkDir on demand, runs one turn with host tools disabled, and prints Anthropic blocks.
const defaultBridgeScript = `
const fs = require('node:fs');
const path = require('node:path');
const { createRequire } = require('node:module');
const { pathToFileURL } = require('node:url');

async function main() {
  const inputText = fs.readFileSync(0, 'utf8').trim();
  const req = JSON.parse(inputText);
  const reqLoader = createRequire(path.join(req.sdkDir, 'package.json'));
  const entry = reqLoader.resolve('@anthropic-ai/claude-agent-sdk');
  const sdk = await import(pathToFileURL(entry).href);
  if (typeof sdk.query !== 'function') {
    process.stdout.write(JSON.stringify({ ok: false, kind: 'other', message: 'Claude Agent SDK missing query()' }) + '\n');
    return;
  }

  const promptParts = [];
  for (const m of (req.messages || [])) {
    if (m.role === 'user' && m.text) promptParts.push(m.text);
    if (m.role === 'tool' && m.text) promptParts.push('[tool:' + (m.toolName || m.toolCallId || '') + '] ' + m.text);
  }
  const prompt = promptParts.join('\n\n') || 'Continue.';
  const allowedTools = req.webSearch ? ['WebSearch'] : [];

  const q = sdk.query({
    prompt,
    options: {
      model: req.model,
      pathToClaudeCodeExecutable: req.binary,
      cwd: req.workDir,
      systemPrompt: req.systemPrompt || undefined,
      allowedTools,
      maxTurns: 1,
      permissionMode: 'bypassPermissions',
    },
  });

  let content = [];
  let model = req.model;
  let usage = { input_tokens: 0, output_tokens: 0, cache_read_input_tokens: 0, cache_creation_input_tokens: 0, web_searches: 0 };

  for await (const msg of q) {
    if (msg && msg.type === 'assistant' && msg.message && Array.isArray(msg.message.content)) {
      content = msg.message.content;
      if (msg.message.model) model = msg.message.model;
      if (msg.message.usage) {
        usage.input_tokens = msg.message.usage.input_tokens || 0;
        usage.output_tokens = msg.message.usage.output_tokens || 0;
        usage.cache_read_input_tokens = msg.message.usage.cache_read_input_tokens || 0;
        usage.cache_creation_input_tokens = msg.message.usage.cache_creation_input_tokens || 0;
      }
    }
    if (msg && msg.type === 'result' && msg.is_error) {
      process.stdout.write(JSON.stringify({ ok: false, kind: 'other', message: msg.result || 'claude error' }) + '\n');
      return;
    }
  }

  process.stdout.write(JSON.stringify({ ok: true, model, content, usage }) + '\n');
}

main().catch((err) => {
  process.stdout.write(JSON.stringify({ ok: false, kind: 'other', message: err instanceof Error ? err.message : String(err) }) + '\n');
});
`
