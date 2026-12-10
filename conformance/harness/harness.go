// Package harness boots an isolated, real in-process Acentric runtime for black-box
// conformance tests. Tests interact strictly over HTTP/SSE/WS and internal/protocol types.
package harness

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/auth"
	"github.com/acentricai/acentric-runtime/internal/backups"
	"github.com/acentricai/acentric-runtime/internal/blob"
	"github.com/acentricai/acentric-runtime/internal/bus"
	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/executors"
	fakeexec "github.com/acentricai/acentric-runtime/internal/executors/fake"
	"github.com/acentricai/acentric-runtime/internal/executors/quickjs"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/machines/hub"
	"github.com/acentricai/acentric-runtime/internal/machines/install"
	"github.com/acentricai/acentric-runtime/internal/machines/sandbox"
	"github.com/acentricai/acentric-runtime/internal/mcp"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/anthropic"
	"github.com/acentricai/acentric-runtime/internal/providers/chatgpt"
	"github.com/acentricai/acentric-runtime/internal/providers/claude"
	"github.com/acentricai/acentric-runtime/internal/providers/fake"
	"github.com/acentricai/acentric-runtime/internal/providers/fireworks"
	"github.com/acentricai/acentric-runtime/internal/providers/openai"
	"github.com/acentricai/acentric-runtime/internal/server"
	"github.com/acentricai/acentric-runtime/internal/store/postgres"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
	"github.com/acentricai/acentric-runtime/internal/store/sqlstore"
)

// Sealer exposes authenticated encryption verification to black-box conformance tests.
type Sealer interface {
	Seal(plaintext []byte) ([]byte, error)
	Open(ciphertext []byte) ([]byte, error)
}

// NewSealer constructs the runtime's AES-256-GCM sealer for conformance verification.
func NewSealer(key []byte) (Sealer, error) {
	return kit.NewAESGCMSealer(key)
}

// ProviderError exposes normalized failure details to black-box conformance tests.
type ProviderError struct {
	Kind         protocol.FailureKind
	Message      string
	Retryable    bool
	RetryAfterMs int64
}

// GenerateTurnResult holds the outcome of a direct provider Generate call in conformance tests.
type GenerateTurnResult struct {
	Message    protocol.AssistantMessage
	Usage      protocol.Usage
	StopReason string
}

// ToolDef describes a tool passed into ProviderGenerate.
type ToolDef struct {
	Name        string
	Description string
	Schema      map[string]any
}

// TurnMessage describes a conversation message passed into ProviderGenerate.
type TurnMessage struct {
	Role       string
	Text       string
	Parts      []protocol.ContentPart
	ToolCallID string
	Assistant  *protocol.AssistantMessage
	// Native is a message of the provider's own (role "native").
	Native map[string]any
}

// GenerateParams configures a direct ModelProvider.Generate check.
type GenerateParams struct {
	Provider     string
	APIKey       string
	BaseURL      string
	Model        string
	SystemPrompt string
	Messages     []TurnMessage
	Tools        []ToolDef
	Reasoning    protocol.Reasoning
	WebSearch    bool
	// Compact asks the provider to compact what it is sent.
	Compact bool
	// SessionID names the conversation, as the harness does for a provider's cache.
	SessionID string
	// CacheRetention names how long the provider is to keep what the call caches.
	CacheRetention string
	// Context is what the call is made under; nil is one that is never cancelled.
	Context context.Context
}

type actorRefOverride struct {
	store  providers.AccountRefCounter
	mu     sync.Mutex
	counts map[string]int
}

func (a *actorRefOverride) CountAccountActors(ctx context.Context, accountID string) (int, error) {
	a.mu.Lock()
	override, has := a.counts[accountID]
	a.mu.Unlock()
	if has {
		return override, nil
	}
	return a.store.CountAccountActors(ctx, accountID)
}

func (a *actorRefOverride) Set(accountID string, count int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if count < 0 {
		delete(a.counts, accountID)
		return
	}
	a.counts[accountID] = count
}

// Runtime represents an isolated black-box test instance of acentric-server backed by
// real in-memory SQLite, in-memory BlobStore/EventBus, fake executor, and deterministic clock.
type Runtime struct {
	BaseURL    string
	Client     *http.Client
	SetupToken string

	ts *httptest.Server
	// inputHandlers are scripted bundles' handlers of inputs, by their code ("" for the one
	// every bundle has).
	inputHandlers sync.Map
	metricsTS     *httptest.Server
	MetricsURL    string
	store         *sqlstore.Store
	blobs         kit.BlobStore
	bus           *bus.MemoryBus
	fakeExec      *fakeexec.Executor
	registry      *providers.Registry
	actorSvc      *engine.ActorService
	harnessSvc    *engine.Harness
	settingsSvc   *ops.SettingsService
	machineSvc    *machines.MachineService
	machineHub    *hub.Hub
	fakeSandbox   *sandbox.FakeProvider
	opsSvc        *ops.OpsService
	backups       *backups.Control
	releaseFeed   *ops.StaticReleaseFeed
	binaryProv    *ops.MemoryBinaryProvider
	searchClient  *fakeSearchClient
	fakeAPI       *fake.Provider
	fakeAlt       *fake.Provider
	fakeStrict    *fake.Provider
	fakePlan      *fake.Provider
	actorRefs     *actorRefOverride

	envMu  sync.Mutex
	envMap map[string]string

	clockMu sync.Mutex
	now     time.Time

	log *lockedBuffer
}

// lockedBuffer is the runtime's log, which tests read as it is written.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Log is all the runtime has said of what it answered and what its actors did, a line each,
// from debug up ([SRV-038]).
func (rt *Runtime) Log() string { return rt.log.String() }

// ChatGPTOptions configures an optional ChatGPT Plan provider in RuntimeOptions.
type ChatGPTOptions struct {
	Issuer     string
	APIBaseURL string
}

// ClaudeOptions configures an optional Claude Plan provider in RuntimeOptions.
type ClaudeOptions struct {
	DataDir        string
	SDKDirOverride string
	BinaryOverride string
	NPMBinary      string
	IdleAfter      time.Duration
	MaxSessions    int
	// Reports collects what the provider reports of sessions that failed.
	Reports func(line string)
}

// RuntimeOptions customizes an isolated conformance Runtime instance.
type RuntimeOptions struct {
	DBPath      string
	PostgresDSN string
	BlobDir     string
	MasterKey   []byte
	// NoSecretKey is a runtime started without a key for secrets: it keeps none ([SRV-037]).
	NoSecretKey        bool
	OldMasterKeys      [][]byte
	MaxConcurrentTurns int
	DefaultTaskWait    time.Duration
	TaskFloor          time.Duration
	BlockPrivateMCP    bool
	ChatGPT            *ChatGPTOptions
	Claude             *ClaudeOptions
	BoatURL            string
	UpdaterDir         string
	// KeepAlive is how often a stream of events with nothing to say says it is there.
	KeepAlive time.Duration
	// Backups is the runtime's own backups, of the folder DBPath is in: with them, DBPath and
	// BlobDir are the database and blobs of that folder, as a server's are.
	Backups *BackupOptions
}

// BackupOptions is how a runtime backs itself up, as ACENTRIC_BACKUP_* says for a server.
type BackupOptions struct {
	// Dir is the folder they go in: <data>/backups without it.
	Dir string
	// Off is ACENTRIC_BACKUP_EVERY=off.
	Off bool
	// EveryMs is how often: a day without it.
	EveryMs int64
	// Keep is how many of each kind: 3 without it.
	Keep int
}

// Start creates and starts a fresh isolated Runtime and registers automatic cleanup on t.
func Start(t *testing.T) *Runtime {
	t.Helper()
	return StartWithOptions(t, RuntimeOptions{})
}

// StartWithOptions creates an isolated Runtime with optional persistent SQLite/blobs, concurrency cap, and egress rules.
func StartWithOptions(t *testing.T, opts RuntimeOptions) *Runtime {
	t.Helper()

	var (
		store       *sqlstore.Store
		backupStore backups.SettingsStore
	)
	// ACENTRIC_TEST_STORE=postgres runs each runtime that keeps nothing across restarts on a
	// Postgres database of its own, so that the suite checks both stores.
	if opts.PostgresDSN == "" && opts.DBPath == "" && os.Getenv("ACENTRIC_TEST_STORE") == "postgres" {
		if os.Getenv("ACENTRIC_TEST_POSTGRES_URL") != "" {
			t.Fatal("ACENTRIC_TEST_STORE=postgres starts a database for each test: unset ACENTRIC_TEST_POSTGRES_URL")
		}
		dsn, ok := StartEphemeralPostgres(t)
		if !ok {
			t.Fatal("ACENTRIC_TEST_STORE=postgres needs Postgres's initdb and postgres programs")
		}
		opts.PostgresDSN = dsn
	}
	if opts.PostgresDSN != "" {
		pgStore, err := postgres.Open(context.Background(), opts.PostgresDSN)
		if err != nil {
			t.Fatalf("open postgres: %v", err)
		}
		store = pgStore.Store
		t.Cleanup(func() { _ = pgStore.Close() })
	} else {
		dbPath := opts.DBPath
		if dbPath == "" {
			dbPath = ":memory:"
		}
		sqStore, err := sqlite.Open(dbPath)
		if err != nil {
			t.Fatalf("open sqlite (%s): %v", dbPath, err)
		}
		store = sqStore.Store
		backupStore = sqStore.Store
		t.Cleanup(func() { _ = sqStore.Close() })
	}

	var blobStore kit.BlobStore = blob.NewMemory()
	if opts.BlobDir != "" {
		fsBlobs, err := blob.OpenFS(opts.BlobDir)
		if err != nil {
			t.Fatalf("open fs blobs (%s): %v", opts.BlobDir, err)
		}
		blobStore = fsBlobs
	}

	masterKey := opts.MasterKey
	if len(masterKey) == 0 {
		masterKey = bytes.Repeat([]byte{0x11}, 32)
	}
	var sealer kit.Sealer = kit.NoKeySealer{}
	if !opts.NoSecretKey {
		multi, err := kit.NewMultiKeySealer(masterKey, opts.OldMasterKeys...)
		if err != nil {
			t.Fatalf("init sealer: %v", err)
		}
		sealer = multi
	}

	rt := &Runtime{
		store:        store,
		blobs:        blobStore,
		bus:          bus.NewMemory(),
		fakeExec:     fakeexec.New(),
		searchClient: &fakeSearchClient{},
		envMap:       make(map[string]string),
		now:          time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		actorRefs:    &actorRefOverride{store: store, counts: make(map[string]int)},
	}

	rt.fakeAPI = fake.NewAPIKeyProvider("fake", true, rt.Now)
	rt.fakeAlt = fake.NewAPIKeyProvider("fake-alt", true, rt.Now)
	rt.fakeStrict = fake.NewAPIKeyProvider("fake-strict", false, rt.Now)
	rt.fakePlan = fake.NewSignInProvider("fake-plan", protocol.SignInFlowCode, rt.Now)

	modelProviders := []providers.ModelProvider{
		anthropic.New(nil),
		openai.New(nil),
		fireworks.New(nil),
		rt.fakeAPI,
		rt.fakeAlt,
		rt.fakeStrict,
		rt.fakePlan,
	}
	if opts.ChatGPT != nil {
		modelProviders = append(modelProviders, chatgpt.New(chatgpt.Options{
			Issuer:     opts.ChatGPT.Issuer,
			APIBaseURL: opts.ChatGPT.APIBaseURL,
			Now:        rt.Now,
		}))
	}
	if opts.Claude != nil {
		cp, err := claude.Bootstrap(context.Background(), claude.BootstrapOptions{
			DataDir:        opts.Claude.DataDir,
			SDKDirOverride: opts.Claude.SDKDirOverride,
			BinaryOverride: opts.Claude.BinaryOverride,
			NPMBinary:      opts.Claude.NPMBinary,
			IdleAfter:      opts.Claude.IdleAfter,
			MaxSessions:    opts.Claude.MaxSessions,
			Report:         opts.Claude.Reports,
			Now:            rt.Now,
		})
		if err != nil {
			t.Fatalf("bootstrap claude provider: %v", err)
		}
		modelProviders = append(modelProviders, cp)
	}
	rt.registry = providers.NewRegistry(modelProviders...)

	authSvc, setupToken, err := auth.NewService(store, "", rt.Now)
	if err != nil {
		t.Fatalf("init auth service: %v", err)
	}
	accountSvc := providers.NewAccountService(store, sealer, rt.registry, rt.actorRefs, rt.Now)
	agentSvc := agents.NewService(store, rt.blobs, sealer, rt.fakeExec, rt.Now)
	actorSvc := engine.NewActorService(store, rt.blobs, rt.bus, sealer, rt.fakeExec, rt.registry, rt.Now)
	settingsSvc := ops.NewSettingsService(store, sealer, func(k string) string {
		rt.envMu.Lock()
		defer rt.envMu.Unlock()
		return rt.envMap[k]
	}, rt.Now)
	mcpClient := mcp.NewClientWithOptions(mcp.Options{BlockPrivateNetworks: opts.BlockPrivateMCP})
	harnessSvc := engine.NewHarness(
		store, rt.blobs, rt.bus, sealer, rt.fakeExec, rt.registry, actorSvc, settingsSvc,
		quickjs.New(), mcpClient, rt.searchClient,
		rt.Now, engine.HarnessOptions{
			MaxRetries:         3,
			InitialBackoff:     5 * time.Millisecond,
			MaxBackoff:         20 * time.Millisecond,
			MaxConcurrentTurns: opts.MaxConcurrentTurns,
			DefaultTaskWait:    opts.DefaultTaskWait,
			TaskFloor:          opts.TaskFloor,
		},
	)
	machineHub := hub.NewHub()
	fakeSandbox := sandbox.NewFakeProvider()
	boatOpts := sandbox.BoatOptions{
		BaseURL:      opts.BoatURL,
		PollInterval: 10 * time.Millisecond,
		StartTimeout: 5 * time.Second,
		SaveTimeout:  5 * time.Second,
	}
	sandboxReg := machines.NewSandboxProviderRegistry(sandbox.NewBoatProvider(boatOpts), fakeSandbox)
	machineSvc := machines.NewMachineService(store, sealer, machineHub, sandboxReg, "", rt.Now)
	harnessSvc.SetMachines(machineSvc)
	machineHub.Bind(machineSvc, harnessSvc)

	releaseFeed := ops.NewStaticReleaseFeed(
		protocol.ReleaseInfo{Version: "0.2.0-nightly", Channel: protocol.Channel, Notes: "Bug fixes & faster daemon upgrades", PublishedAt: rt.Now().UnixMilli()},
		protocol.ReleaseInfo{Version: "0.3.0-nightly", Channel: protocol.Channel, Notes: "Next release", PublishedAt: rt.Now().UnixMilli()},
	)
	binaryProv := ops.NewMemoryBinaryProvider()
	opsSvc := ops.NewOpsService(store, sealer, machineHub, releaseFeed, binaryProv, rt.Now)
	opsSvc.SetActorDeleter(func(ctx context.Context, actorID string) error {
		return actorSvc.DeleteActor(ctx, protocol.Principal{Kind: protocol.PrincipalOwner}, actorID, true)
	})
	if opts.UpdaterDir != "" {
		opsSvc.SetUpdater(ops.NewUpdaterFolder(opts.UpdaterDir, rt.Now))
	}
	metricsReg := ops.NewMetrics(func(ctx context.Context) (protocol.EngineStats, error) {
		return opsSvc.GetStats(ctx, protocol.Principal{Kind: protocol.PrincipalOwner})
	})
	rt.log = &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(rt.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	told := ops.NewObserving(logger, metricsReg)
	opsSvc.SetModelUsageHook(told.ModelCalled)
	actorSvc.SetObserver(told.Observer())
	authSvc.SetAudit(opsSvc)
	accountSvc.SetAudit(opsSvc)
	agentSvc.SetAudit(opsSvc)
	actorSvc.SetAudit(opsSvc)
	settingsSvc.SetAudit(opsSvc)
	harnessSvc.SetOps(opsSvc, opsSvc)
	machineSvc.SetOps(opsSvc, binaryProv)

	rt.actorSvc = actorSvc
	rt.harnessSvc = harnessSvc
	rt.settingsSvc = settingsSvc
	rt.machineSvc = machineSvc
	rt.machineHub = machineHub
	rt.fakeSandbox = fakeSandbox
	rt.opsSvc = opsSvc
	if opts.Backups != nil {
		rt.backups = startBackups(t, rt, opts, backupStore, sealer, masterKey, opsSvc, metricsReg, logger)
	}
	rt.releaseFeed = releaseFeed
	rt.binaryProv = binaryProv

	ts := httptest.NewServer(server.New(server.Deps{
		InstallScript: install.Script,
		Auth:          authSvc,
		Accounts:      accountSvc,
		Agents:        agentSvc,
		Actors:        actorSvc,
		Harness:       harnessSvc,
		Settings:      settingsSvc,
		Machines:      machineSvc,
		MachineWS:     machineHub,
		Ops:           opsSvc,
		Backups:       rt.backupsDep(),
		Answered: func(a server.Answered) {
			told.Answered(a.Method, a.Route, a.Status, a.Duration, a.RequestID, a.By)
		},
		Report:    told.Failed,
		KeepAlive: opts.KeepAlive,
		Ready: func(ctx context.Context) []string {
			if _, err := store.GetOwner(ctx); err != nil && !errors.Is(err, kit.ErrNotFound) {
				return []string{"its database does not answer: " + err.Error()}
			}
			return nil
		},
	}))
	t.Cleanup(ts.Close)
	// The providers' own processes are stopped once the server is.
	t.Cleanup(rt.registry.Close)

	metricsTS := httptest.NewServer(metricsReg.Handler())
	t.Cleanup(metricsTS.Close)
	// Builds under way are stopped before the servers they use go.
	t.Cleanup(machineSvc.Close)

	rt.BaseURL = ts.URL
	rt.MetricsURL = metricsTS.URL
	rt.SetupToken = setupToken
	rt.ts = ts
	rt.metricsTS = metricsTS
	rt.Client = rt.NewClient(t)
	return rt
}

// RegisterFakeBundle registers a fake agent bundle by its exact code string (and SHA-256 hash).
// Automatically handles configuration.validate and instructions.make cleanly.
func (r *Runtime) RegisterFakeBundle(code string, def protocol.AgentDefinition, validateConfig func(raw json.RawMessage) protocol.CallOutcome) {
	sum := sha256.Sum256([]byte(code))
	hash := hex.EncodeToString(sum[:])
	bundle := fakeexec.Bundle{
		Definition: def,
		Handle: func(_ context.Context, op protocol.BundleOp, bctx protocol.BundleContext, _ executors.BundleHost) (protocol.CallOutcome, error) {
			switch op.Op {
			case protocol.BundleOpConfigValidate:
				if validateConfig != nil {
					return validateConfig(op.Value), nil
				}
				if len(op.Value) == 0 || string(op.Value) == "null" {
					return protocol.CallOutcome{OK: true, Value: json.RawMessage(`{}`)}, nil
				}
				return protocol.CallOutcome{OK: true, Value: op.Value}, nil
			case protocol.BundleOpInstructionsMake:
				shop := ""
				if bctx.Configuration != nil {
					if s, ok := bctx.Configuration["shop"].(string); ok {
						shop = s
					}
				}
				b, _ := json.Marshal("dynamic:" + shop + ":" + bctx.Model.ID)
				return protocol.CallOutcome{OK: true, Value: b}, nil
			default:
				return protocol.CallOutcome{OK: true, Value: json.RawMessage(`"ok"`)}, nil
			}
		},
	}
	r.fakeExec.Register(hash, bundle)
	r.fakeExec.Register(code, bundle)
}

// SetActorWorking transitions an actor to working (or back to idle) for mutability/SSE tests, returning new epoch.
func (r *Runtime) SetActorStatus(t *testing.T, actorID string, status protocol.ActorStatus, lastTurn *protocol.TurnEnd) int64 {
	t.Helper()
	rec, err := r.store.GetActor(context.Background(), actorID)
	if err != nil {
		t.Fatalf("GetActor: %v", err)
	}
	saved, err := r.actorSvc.TransitionStatus(context.Background(), actorID, rec.Epoch, status, lastTurn)
	if err != nil {
		t.Fatalf("TransitionStatus: %v", err)
	}
	return saved.Epoch
}

// TryStaleEpochCommit attempts to commit a status change with a stale epoch and returns whether ErrConflict occurred.
func (r *Runtime) TryStaleEpochCommit(actorID string, staleEpoch int64) bool {
	_, err := r.actorSvc.TransitionStatus(context.Background(), actorID, staleEpoch, protocol.ActorWorking, nil)
	return errors.Is(err, kit.ErrConflict)
}

// ResolveActorSecret verifies `actor secret ?? agent secret` resolution.
func (r *Runtime) ResolveActorSecret(t *testing.T, actorID, name string) (string, bool) {
	t.Helper()
	v, ok, err := r.actorSvc.ResolveSecret(context.Background(), actorID, name)
	if err != nil {
		t.Fatalf("ResolveSecret: %v", err)
	}
	return v, ok
}

// AppendActorMessage persists a conversation entry and emits it onto the live SSE bus.
func (r *Runtime) AppendActorMessage(t *testing.T, actorID, role string, data any) protocol.ConversationEntry {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	entry, err := r.actorSvc.AppendMessage(context.Background(), actorID, role, raw)
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	return entry
}

// PutActorStore writes a KV entry to an actor's durable code-mode store.
func (r *Runtime) PutActorStore(t *testing.T, actorID, key string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal store value: %v", err)
	}
	if err := r.actorSvc.PutStoreKV(context.Background(), actorID, key, raw); err != nil {
		t.Fatalf("PutStoreKV: %v", err)
	}
}

// PutActorBlob stores raw bytes and links them to actorID.
func (r *Runtime) PutActorBlob(t *testing.T, actorID, mediaType string, data []byte) string {
	t.Helper()
	digest, err := r.actorSvc.PutActorBlob(context.Background(), actorID, mediaType, data)
	if err != nil {
		t.Fatalf("PutActorBlob: %v", err)
	}
	return digest
}

// CreateChildActor inserts a direct subagent child actor for subagent-listing / cascade tests.
func (r *Runtime) CreateChildActor(t *testing.T, parentID, parentName, agentID, depID string) string {
	t.Helper()
	childID := "act_child_" + strings.ReplaceAll(parentID, "act_", "")[:8]
	rec, err := r.store.CreateActor(context.Background(), engine.ActorRecord{
		ID:                childID,
		AgentID:           agentID,
		DeploymentID:      depID,
		DeploymentVersion: 1,
		Model:             protocol.ActorModel{Provider: "fake", ID: "fake-default", Reasoning: protocol.ReasoningLow},
		Accounts:          map[string]string{},
		ParentID:          &parentID,
		ParentName:        &parentName,
		Status:            protocol.ActorIdle,
		Epoch:             1,
		CreatedAt:         r.Now().UnixMilli(),
	}, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateChildActor: %v", err)
	}
	return rec.ID
}

// SSEFrame represents one parsed Server-Sent Event frame.
type SSEFrame struct {
	ID    string
	Event string
	Data  string
}

// OpenSSE opens an SSE stream to path and returns a channel of parsed frames + cancel func.
func (r *Runtime) OpenSSE(t *testing.T, client *http.Client, path, bearer, lastEventID string) (<-chan SSEFrame, context.CancelFunc) {
	t.Helper()
	if client == nil {
		client = r.Client
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.BaseURL+path, nil)
	if err != nil {
		cancel()
		t.Fatalf("new SSE request: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET SSE %s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		_ = resp.Body.Close()
		t.Fatalf("expected 200 on SSE %s, got %d", path, resp.StatusCode)
	}

	ch := make(chan SSEFrame, 32)
	go func() {
		defer resp.Body.Close()
		defer close(ch)
		scanner := bufio.NewScanner(resp.Body)
		var cur SSEFrame
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if cur.Event != "" || cur.Data != "" {
					ch <- cur
					cur = SSEFrame{}
				}
				continue
			}
			switch {
			case strings.HasPrefix(line, "id: "):
				cur.ID = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				cur.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.Data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	return ch, cancel
}

// SetAccountActors sets the simulated active actor count referencing accountID.
func (r *Runtime) SetAccountActors(accountID string, count int) {
	r.actorRefs.Set(accountID, count)
}

// FakeVerifyCalls returns the number of times VerifyAPIKey ran on the "fake" provider.
func (r *Runtime) FakeVerifyCalls() int { return r.fakeAPI.VerifyCalls() }

// FakePlanAbandoned returns the number of abandoned sign-ins on "fake-plan".
func (r *Runtime) FakePlanAbandoned() int { return r.fakePlan.AbandonedCount() }

// FakePlanEnded returns the number of ended accounts on "fake-plan".
func (r *Runtime) FakePlanEnded() int { return r.fakePlan.EndedCount() }

// ProviderGenerate invokes a registered ModelProvider's Generate method directly for contract verification.
func (r *Runtime) ProviderGenerate(t *testing.T, p GenerateParams) (GenerateTurnResult, *ProviderError) {
	t.Helper()
	res, err := r.ProviderGenerateRaw(t, p)
	if err != nil {
		if pe, ok := err.(*providers.ProviderError); ok {
			return GenerateTurnResult{}, &ProviderError{
				Kind:         pe.Kind,
				Message:      pe.Message,
				Retryable:    pe.Retryable,
				RetryAfterMs: pe.RetryAfterMs,
			}
		}
		t.Fatalf("unexpected non-ProviderError from %s: %v", p.Provider, err)
	}
	return res, nil
}

// ProviderGenerateRaw is ProviderGenerate with the error as the provider gave it.
func (r *Runtime) ProviderGenerateRaw(t *testing.T, p GenerateParams) (GenerateTurnResult, error) {
	t.Helper()
	prov, ok := r.registry.Get(p.Provider)
	if !ok {
		t.Fatalf("provider %q not registered", p.Provider)
	}
	msgs := make([]providers.ConversationMessage, 0, len(p.Messages))
	for _, m := range p.Messages {
		msgs = append(msgs, providers.ConversationMessage{
			Role:       m.Role,
			Text:       m.Text,
			Parts:      m.Parts,
			ToolCallID: m.ToolCallID,
			Assistant:  m.Assistant,
			Native:     m.Native,
		})
	}
	tools := make([]providers.ToolSpec, 0, len(p.Tools))
	for _, td := range p.Tools {
		tools = append(tools, providers.ToolSpec{
			Name:        td.Name,
			Description: td.Description,
			Schema:      td.Schema,
		})
	}
	ctx := p.Context
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := prov.Generate(ctx, providers.GenerateRequest{
		Credential:     protocol.NewSecret(p.APIKey),
		BaseURL:        p.BaseURL,
		Model:          p.Model,
		SystemPrompt:   p.SystemPrompt,
		Messages:       msgs,
		Tools:          tools,
		Reasoning:      p.Reasoning,
		WebSearch:      p.WebSearch,
		Compact:        p.Compact,
		SessionID:      p.SessionID,
		CacheRetention: p.CacheRetention,
	})
	if err != nil {
		return GenerateTurnResult{}, err
	}
	return GenerateTurnResult{Message: res.Message, Usage: res.Usage, StopReason: string(res.StopReason)}, nil
}

// ProviderReasoningChange is the message of its own a provider changes the reasoning level with
// from a place in a conversation on, false when it has none.
func (r *Runtime) ProviderReasoningChange(t *testing.T, providerID, model string, level protocol.Reasoning) (map[string]any, bool) {
	t.Helper()
	prov, ok := r.registry.Get(providerID)
	if !ok {
		t.Fatalf("provider %q not registered", providerID)
	}
	changer, ok := prov.(providers.ReasoningChanger)
	if !ok {
		return nil, false
	}
	return changer.ReasoningChange(model, level), true
}

// ProviderCompacted is the compaction a provider's answer to a compaction request holds, false
// when it holds none or the provider has no compaction of its own.
func (r *Runtime) ProviderCompacted(t *testing.T, providerID string, msg protocol.AssistantMessage) (protocol.AssistantMessage, bool) {
	t.Helper()
	prov, ok := r.registry.Get(providerID)
	if !ok {
		t.Fatalf("provider %q not registered", providerID)
	}
	compactor, ok := prov.(providers.NativeCompactor)
	if !ok {
		return protocol.AssistantMessage{}, false
	}
	return compactor.Compacted(msg)
}

// ProviderRead invokes Read on the named provider.
func (r *Runtime) ProviderRead(t *testing.T, providerID string, msg protocol.AssistantMessage) protocol.AssistantView {
	t.Helper()
	prov, ok := r.registry.Get(providerID)
	if !ok {
		t.Fatalf("provider %q not registered", providerID)
	}
	return prov.Read(msg)
}

// ProviderEncode invokes Encode on the named provider.
func (r *Runtime) ProviderEncode(t *testing.T, providerID string, view protocol.AssistantView, model string) protocol.AssistantMessage {
	t.Helper()
	prov, ok := r.registry.Get(providerID)
	if !ok {
		t.Fatalf("provider %q not registered", providerID)
	}
	return prov.Encode(view, model)
}

// ProviderWithoutReasoning invokes WithoutReasoning on the named provider.
func (r *Runtime) ProviderWithoutReasoning(t *testing.T, providerID string, msg protocol.AssistantMessage) protocol.AssistantMessage {
	t.Helper()
	prov, ok := r.registry.Get(providerID)
	if !ok {
		t.Fatalf("provider %q not registered", providerID)
	}
	return prov.WithoutReasoning(msg)
}

// NewClient creates a fresh HTTP client with its own cookie jar (simulating a separate browser/caller).
func (r *Runtime) NewClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("create cookiejar: %v", err)
	}
	return &http.Client{Jar: jar}
}

// Now returns the runtime's current deterministic clock time.
func (r *Runtime) Now() time.Time {
	r.clockMu.Lock()
	defer r.clockMu.Unlock()
	return r.now
}

// Advance moves the runtime's deterministic clock forward by d.
func (r *Runtime) Advance(d time.Duration) {
	r.clockMu.Lock()
	defer r.clockMu.Unlock()
	r.now = r.now.Add(d)
}

// Spec binds a test to a stable clause ID in specs/*.md (verified by tools/lint).
func Spec(t *testing.T, clauseID string) {
	t.Helper()
	t.Logf("SPEC %s", clauseID)
}

// GetJSON performs an unauthenticated or cookie-authenticated GET using r.Client.
func (r *Runtime) GetJSON(t *testing.T, path string, out any) *http.Response {
	t.Helper()
	return r.DoJSON(t, r.Client, http.MethodGet, path, nil, "", out)
}

// DoJSON sends an HTTP request with optional JSON body and optional Bearer token,
// decoding any JSON response into out (when out != nil).
func (r *Runtime) DoJSON(t *testing.T, client *http.Client, method, path string, body any, bearer string, out any) *http.Response {
	t.Helper()
	if client == nil {
		client = r.Client
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, r.BaseURL+path, reader)
	if err != nil {
		t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			t.Fatalf("decode JSON from %s %s (status %d, body=%q): %v", method, path, resp.StatusCode, string(respBytes), err)
		}
	}
	return resp
}

// GetRaw performs a GET request and returns raw response bytes and HTTP response.
func (r *Runtime) GetRaw(t *testing.T, client *http.Client, path, bearer string) (*http.Response, []byte) {
	t.Helper()
	if client == nil {
		client = r.Client
	}
	req, err := http.NewRequest(http.MethodGet, r.BaseURL+path, nil)
	if err != nil {
		t.Fatalf("new GET %s: %v", path, err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read GET %s: %v", path, err)
	}
	return resp, b
}

// SetupOwner runs POST /v1/setup on r.Client and asserts 201 Created.
func (r *Runtime) SetupOwner(t *testing.T, email, password string) protocol.AuthResponse {
	t.Helper()
	var res protocol.AuthResponse
	resp := r.DoJSON(t, r.Client, http.MethodPost, "/v1/setup", protocol.SetupRequest{
		Token:    r.SetupToken,
		Email:    email,
		Password: password,
	}, "", &res)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("SetupOwner expected 201, got %d", resp.StatusCode)
	}
	return res
}
