// Package runtime is Acentric's composition root.
//
// It assembles every independent vertical module (auth, providers, agents, machines,
// executors, mcp, search, ops), the substrate adapters (blob, bus, backups), the central
// engine (actors & durable turn harness), and the HTTP/SSE/WS server into one cohesive
// lifecycle with deterministic boot recovery ordering, background maintenance loops, and
// graceful shutdown.
//
// Architectural Law (enforced by tools/lint):
// internal/runtime is the sole internal package permitted to wire concrete modules,
// adapters, engine, and server together. Entrypoints (cmd/acentric-server) and test
// harnesses (conformance/harness) delegate assembly here instead of duplicating wiring.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/auth"
	"github.com/acentricai/acentric-runtime/internal/backups"
	"github.com/acentricai/acentric-runtime/internal/bus"
	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/executors/quickjs"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/machines/hub"
	"github.com/acentricai/acentric-runtime/internal/machines/install"
	"github.com/acentricai/acentric-runtime/internal/mcp"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/search"
	"github.com/acentricai/acentric-runtime/internal/server"
)

// Store is the unified persistence interface consumed by the composition root.
// Both *sqlite.Store and *postgres.Store (via embedded *sqlstore.Store) satisfy it.
type Store interface {
	auth.Store
	engine.Store
	providers.AccountRefCounter
	machines.AgentResolver
	ops.Store
	ops.SettingsStore
}

// BackupsConfig optionally enables SQLite snapshot backups managed by internal/backups.
type BackupsConfig struct {
	Store backups.SettingsStore
	Env   *backups.Env
	Base  backups.Options
}

// Config supplies all dependencies and options for assembling an Acentric Runtime.
type Config struct {
	Store      Store
	Blobs      kit.BlobStore
	Bus        kit.EventBus // defaults to bus.NewMemory() when nil
	Sealer     kit.Sealer   // defaults to kit.NoKeySealer{} when nil
	Executor   executors.Executor
	CodeRunner executors.CodeRunner // defaults to quickjs.New() when nil
	MCP        mcp.Client           // defaults to mcp.NewClientWithOptions(mcp.Options{}) when nil
	Search     search.Client        // defaults to search.NewClient(nil) when nil

	Providers        []providers.ModelProvider
	SandboxProviders []machines.SandboxProvider
	AccountRefs      providers.AccountRefCounter // defaults to Store when nil

	ReleaseFeed    ops.ReleaseFeed
	BinaryProvider kit.MachineBinaryProvider
	Updater        ops.UpdaterBridge
	Backups        *BackupsConfig

	AdminKey       string
	PublicURL      string
	Getenv         func(string) string // defaults to os.Getenv when nil
	Now            func() time.Time    // defaults to time.Now when nil
	Logger         *slog.Logger        // defaults to slog.Default() when nil
	HarnessOptions engine.HarnessOptions
}

// ServerOptions customizes the HTTP/SSE/WS API server built on top of Runtime.
type ServerOptions struct {
	KeepAlive time.Duration
	// ExtraReady appends additional readiness checks (e.g., draining flag, workerd liveness)
	// after the runtime's built-in database readiness check.
	ExtraReady func(ctx context.Context) []string
}

// LoopOptions configures the runtime's background maintenance tickers.
type LoopOptions struct {
	RetentionPolicy ops.RetentionPolicy
	OnError         func(msg string, err error)
}

// Runtime holds all assembled modules, central engine services, and observability hooks.
type Runtime struct {
	Store      Store
	Blobs      kit.BlobStore
	Bus        kit.EventBus
	Sealer     kit.Sealer
	Logger     *slog.Logger
	PublicURL  string
	SetupToken string

	Auth       *auth.Service
	Registry   *providers.Registry
	Accounts   *providers.AccountService
	Agents     *agents.Service
	Actors     *engine.ActorService
	Settings   *ops.SettingsService
	Harness    *engine.Harness
	MachineHub *hub.Hub
	Machines   *machines.MachineService
	Ops        *ops.OpsService
	Backups    *backups.Control
	Metrics    *ops.Metrics
	Observing  *ops.Observing
}

// New constructs and wires every module, cross-module hook, and observability sink.
func New(ctx context.Context, cfg Config) (*Runtime, error) {
	if cfg.Store == nil {
		return nil, errors.New("runtime: Store is required")
	}
	if cfg.Blobs == nil {
		return nil, errors.New("runtime: Blobs is required")
	}
	if cfg.Executor == nil {
		return nil, errors.New("runtime: Executor is required")
	}

	eventBus := cfg.Bus
	if eventBus == nil {
		eventBus = bus.NewMemory()
	}
	sealer := cfg.Sealer
	if sealer == nil {
		sealer = kit.NoKeySealer{}
	}
	codeRunner := cfg.CodeRunner
	if codeRunner == nil {
		codeRunner = quickjs.New()
	}
	mcpClient := cfg.MCP
	if mcpClient == nil {
		mcpClient = mcp.NewClientWithOptions(mcp.Options{})
	}
	searchClient := cfg.Search
	if searchClient == nil {
		searchClient = search.NewClient(nil)
	}
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	accountRefs := cfg.AccountRefs
	if accountRefs == nil {
		accountRefs = cfg.Store
	}
	publicURL := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")

	authSvc, setupToken, err := auth.NewService(cfg.Store, "", cfg.Now)
	if err != nil {
		return nil, fmt.Errorf("initialize auth service: %w", err)
	}
	if cfg.AdminKey != "" {
		authSvc.SetAdminKey(cfg.AdminKey)
	}

	registry := providers.NewRegistry(cfg.Providers...)
	accountSvc := providers.NewAccountService(cfg.Store, sealer, registry, accountRefs, cfg.Now)
	agentSvc := agents.NewService(cfg.Store, cfg.Blobs, sealer, cfg.Executor, cfg.Now)
	actorSvc := engine.NewActorService(cfg.Store, cfg.Blobs, eventBus, sealer, cfg.Executor, registry, cfg.Now)
	settingsSvc := ops.NewSettingsService(cfg.Store, sealer, getenv, cfg.Now)
	harnessSvc := engine.NewHarness(
		cfg.Store, cfg.Blobs, eventBus, sealer, cfg.Executor, registry, actorSvc, settingsSvc,
		codeRunner, mcpClient, searchClient,
		cfg.Now, cfg.HarnessOptions,
	)

	machineHub := hub.NewHub()
	sandboxReg := machines.NewSandboxProviderRegistry(cfg.SandboxProviders...)
	machineSvc := machines.NewMachineService(cfg.Store, sealer, machineHub, sandboxReg, publicURL, cfg.Now)
	harnessSvc.SetMachines(machineSvc)
	machineHub.Bind(machineSvc, harnessSvc)

	opsSvc := ops.NewOpsService(cfg.Store, sealer, machineHub, cfg.ReleaseFeed, cfg.BinaryProvider, cfg.Now)
	opsSvc.SetActorDeleter(func(ctx context.Context, actorID string) error {
		return actorSvc.DeleteActor(ctx, protocol.Principal{Kind: protocol.PrincipalOwner}, actorID, true)
	})
	if cfg.Updater != nil {
		opsSvc.SetUpdater(cfg.Updater)
	}

	metricsReg := ops.NewMetrics(func(ctx context.Context) (protocol.EngineStats, error) {
		return opsSvc.GetStats(ctx, protocol.Principal{Kind: protocol.PrincipalOwner})
	})
	told := ops.NewObserving(logger, metricsReg)

	var backupControl *backups.Control
	if cfg.Backups != nil {
		base := cfg.Backups.Base
		if base.Log == nil {
			base.Log = logger
		}
		if base.Now == nil && cfg.Now != nil {
			base.Now = cfg.Now
		}
		base.Audit = func(ctx context.Context, by protocol.Principal, action, name string, detail map[string]any) {
			opsSvc.RecordAudit(ctx, by, action, "backup", name, "", detail)
		}
		base.Failed = metricsReg.BackupFailed
		backupControl = backups.NewControl(backups.ControlOptions{
			Store:  cfg.Backups.Store,
			Sealer: sealer,
			Env:    cfg.Backups.Env,
			Base:   base,
			Configured: func(ctx context.Context, by protocol.Principal, detail map[string]any) {
				opsSvc.RecordAudit(ctx, by, "backup.configured", "backup_settings", "default", "", detail)
			},
		})
		if err := backupControl.Load(ctx); err != nil {
			return nil, fmt.Errorf("load backup settings: %w", err)
		}
	}

	// Cross-module observability & audit hooks.
	opsSvc.SetModelUsageHook(told.ModelCalled)
	actorSvc.SetObserver(told.Observer())
	authSvc.SetAudit(opsSvc)
	accountSvc.SetAudit(opsSvc)
	agentSvc.SetAudit(opsSvc)
	actorSvc.SetAudit(opsSvc)
	settingsSvc.SetAudit(opsSvc)
	harnessSvc.SetOps(opsSvc, opsSvc)
	machineSvc.SetOps(opsSvc, cfg.BinaryProvider)

	return &Runtime{
		Store:      cfg.Store,
		Blobs:      cfg.Blobs,
		Bus:        eventBus,
		Sealer:     sealer,
		Logger:     logger,
		PublicURL:  publicURL,
		SetupToken: setupToken,
		Auth:       authSvc,
		Registry:   registry,
		Accounts:   accountSvc,
		Agents:     agentSvc,
		Actors:     actorSvc,
		Settings:   settingsSvc,
		Harness:    harnessSvc,
		MachineHub: machineHub,
		Machines:   machineSvc,
		Ops:        opsSvc,
		Backups:    backupControl,
		Metrics:    metricsReg,
		Observing:  told,
	}, nil
}

// NewServer constructs the HTTP/SSE/WS Server wired to this Runtime's narrow interfaces.
func (r *Runtime) NewServer(opts ServerOptions) *server.Server {
	return server.New(r.ServerDeps(opts))
}

// ServerDeps builds the interface-only server.Deps bundle for this Runtime.
func (r *Runtime) ServerDeps(opts ServerOptions) server.Deps {
	var backupsDep server.Backups
	if r.Backups != nil {
		backupsDep = r.Backups
	}
	return server.Deps{
		PublicURL:     r.PublicURL,
		InstallScript: install.Script,
		Auth:          r.Auth,
		Accounts:      r.Accounts,
		Agents:        r.Agents,
		Actors:        r.Actors,
		Harness:       r.Harness,
		Settings:      r.Settings,
		Machines:      r.Machines,
		MachineWS:     r.MachineHub,
		Ops:           r.Ops,
		Backups:       backupsDep,
		KeepAlive:     opts.KeepAlive,
		Answered: func(a server.Answered) {
			r.Observing.Answered(a.Method, a.Route, a.Status, a.Duration, a.RequestID, a.By)
		},
		Report: r.Observing.Failed,
		Ready: func(ctx context.Context) []string {
			var problems []string
			if opts.ExtraReady != nil {
				problems = append(problems, opts.ExtraReady(ctx)...)
			}
			if _, err := r.Store.GetOwner(ctx); err != nil && !errors.Is(err, kit.ErrNotFound) {
				problems = append(problems, "its database does not answer: "+err.Error())
			}
			return problems
		},
	}
}

// MetricsHandler returns the Prometheus /metrics HTTP handler.
func (r *Runtime) MetricsHandler() http.Handler {
	return r.Metrics.Handler()
}

// Recover executes boot-time crash recovery in the required causal order:
//  1. Resume in-flight machine commands before daemons reconnect.
//  2. Recover unfinished actors, owed tool calls, and orphaned tasks.
//  3. Reconcile unfinished sandbox template builds.
func (r *Runtime) Recover(ctx context.Context) (recoveredActors int, err error) {
	if cmdErr := r.Machines.ResumeCommands(ctx); cmdErr != nil {
		r.Logger.Error("machine command recovery failed", "error", cmdErr)
		err = errors.Join(err, cmdErr)
	}
	n, recErr := r.Harness.RecoverAll(ctx)
	if recErr != nil {
		r.Logger.Error("boot recovery failed", "error", recErr)
		err = errors.Join(err, recErr)
	} else if n > 0 {
		r.Logger.Info("recovered unfinished actors on startup", "count", n)
	}
	if sbErr := r.Machines.RecoverSandboxes(ctx); sbErr != nil {
		r.Logger.Error("sandbox recovery failed", "error", sbErr)
		err = errors.Join(err, sbErr)
	}
	return n, err
}

// StartLoops launches background maintenance goroutines (schedules, idle sandbox sweep,
// scheduled backups, and retention sweep) and stops them cleanly when ctx is cancelled.
func (r *Runtime) StartLoops(ctx context.Context, opts LoopOptions) {
	if r.Backups != nil {
		r.Backups.Start(ctx)
	}
	go func() {
		secTicker := time.NewTicker(time.Second)
		backupTicker := time.NewTicker(10 * time.Second)
		retentionTicker := time.NewTicker(time.Hour)
		defer secTicker.Stop()
		defer backupTicker.Stop()
		defer retentionTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-secTicker.C:
				_ = r.Harness.TickSchedules(ctx)
				_ = r.Machines.SweepIdleSandboxes(ctx)
			case <-backupTicker.C:
				if r.Backups != nil {
					r.Backups.Tick(ctx)
				}
			case <-retentionTicker.C:
				res, err := r.Ops.SweepRetention(ctx, opts.RetentionPolicy)
				if err != nil {
					if ctx.Err() == nil {
						if opts.OnError != nil {
							opts.OnError("removing old data failed", err)
						} else {
							r.Logger.Error("removing old data failed", "error", err)
						}
					}
					continue
				}
				r.Observing.Removed(res)
			}
		}
	}()
}

// Close gracefully drains active turns and stops background workers and provider subprocesses.
func (r *Runtime) Close(ctx context.Context) error {
	err := r.Harness.Close(ctx)
	if r.Backups != nil {
		r.Backups.Close()
	}
	r.Machines.Close()
	r.Registry.Close()
	return err
}
