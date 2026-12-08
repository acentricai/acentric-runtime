package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/acentricai/acentric-runtime/internal/blob"
	"github.com/acentricai/acentric-runtime/internal/bus"
	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/executor/quickjs"
	"github.com/acentricai/acentric-runtime/internal/executor/workerd"
	"github.com/acentricai/acentric-runtime/internal/machine"
	"github.com/acentricai/acentric-runtime/internal/machine/install"
	"github.com/acentricai/acentric-runtime/internal/machine/sandbox"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/provider/anthropic"
	"github.com/acentricai/acentric-runtime/internal/provider/chatgpt"
	"github.com/acentricai/acentric-runtime/internal/provider/claude"
	"github.com/acentricai/acentric-runtime/internal/provider/fireworks"
	"github.com/acentricai/acentric-runtime/internal/provider/mcp"
	"github.com/acentricai/acentric-runtime/internal/provider/openai"
	"github.com/acentricai/acentric-runtime/internal/provider/search"
	"github.com/acentricai/acentric-runtime/internal/server"
	"github.com/acentricai/acentric-runtime/internal/store/postgres"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "version") {
		fmt.Printf("acentric-server %s (%s)\n", protocol.Version, protocol.Channel)
		return
	}
	s, err := readSettings(os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "The server was not started: %v\n", err)
		os.Exit(2)
	}
	logger := newLogger(s.LogFormat, s.LogLevel, os.Stdout, os.Stderr)

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "restore":
			runRestoreSubcommand(logger, s, os.Args[2:])
			return
		case "reseal":
			runResealSubcommand(logger, s, os.Args[2:])
			return
		case "serve":
			runServe(logger, s, os.Args[2:])
			return
		}
	}
	runServe(logger, s, os.Args[1:])
}

func runRestoreSubcommand(logger *slog.Logger, s settings, args []string) {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	archive := fs.String("archive", "", "Path to backup .tar.gz archive")
	dataDir := fs.String("data-dir", s.Data, "Target data directory to restore into")
	shaHex := fs.String("sha256", "", "Optional expected SHA-256 hex digest of archive")
	force := fs.Bool("force", false, "Allow restoring into a non-empty target directory")
	_ = fs.Parse(args)

	res, err := ops.RestoreArchive(*archive, *dataDir, ops.RestoreOptions{
		ExpectedSHA256: *shaHex,
		Force:          *force,
	})
	if err != nil {
		logger.Error("restore failed", "error", err)
		os.Exit(1)
	}
	logger.Info("backup restored",
		"backup_id", res.BackupID,
		"version", res.Version,
		"db_bytes", res.DBBytes,
		"blobs", res.BlobCount,
		"sha256", res.SHA256,
		"data_dir", *dataDir,
	)
}

// runResealSubcommand seals every sealed value again with ACENTRIC_SECRET_KEY, with no server
// running on the data: after it, the keys in ACENTRIC_SECRET_KEYS_OLD seal nothing, and may go.
func runResealSubcommand(logger *slog.Logger, s settings, args []string) {
	fs := flag.NewFlagSet("reseal", flag.ExitOnError)
	dataDir := fs.String("data-dir", s.Data, "Directory containing acentric.db")
	storageBackend := fs.String("storage-backend", s.StorageBackend, "Storage backend (sqlite or postgres)")
	databaseURL := fs.String("database-url", s.DatabaseURL, "PostgreSQL connection URL when using postgres backend")
	_ = fs.Parse(args)

	if s.SecretKey == nil {
		logger.Error("ACENTRIC_SECRET_KEY is what values are sealed with again, and is not given")
		os.Exit(1)
	}
	backend := resolveStorageBackend(*storageBackend, *databaseURL)
	var store core.Store
	if backend == core.StoragePostgres {
		dbLock, err := postgres.AcquireServerLock(context.Background(), *databaseURL, 0)
		if err != nil {
			logger.Error("lock the database for reseal", "error", err)
			os.Exit(1)
		}
		defer dbLock.Release()
		pgStore, err := postgres.Open(context.Background(), *databaseURL)
		if err != nil {
			logger.Error("open postgres store", "error", err)
			os.Exit(1)
		}
		defer pgStore.Close()
		store = pgStore
	} else {
		dataLock, err := ops.AcquireDataLock(*dataDir)
		if err != nil {
			logger.Error("lock data directory for reseal", "error", err)
			os.Exit(1)
		}
		defer dataLock.Release()

		sqStore, err := sqlite.Open(filepath.Join(*dataDir, "acentric.db"))
		if err != nil {
			logger.Error("open sqlite store", "error", err)
			os.Exit(1)
		}
		defer sqStore.Close()
		store = sqStore
	}

	count, err := ops.Reseal(context.Background(), store, s.SecretKey.Key, oldKeyBytes(s)...)
	if err != nil {
		logger.Error("reseal failed", "error", err)
		os.Exit(1)
	}
	logger.Info(fmt.Sprintf("sealed %d values again with the key %s", count, s.SecretKey.ID))
}

func oldKeyBytes(s settings) [][]byte {
	out := make([][]byte, 0, len(s.OldKeys))
	for _, k := range s.OldKeys {
		out = append(out, k.Key)
	}
	return out
}

func runServe(logger *slog.Logger, s settings, args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", s.addr(), "HTTP listen address (ACENTRIC_HOST and ACENTRIC_PORT)")
	defaultMetrics := s.MetricsAddr
	if s.MetricsPort != nil {
		defaultMetrics = netJoin(s.Host, *s.MetricsPort)
	}
	metricsAddr := fs.String("metrics-addr", defaultMetrics, "Internal Prometheus /metrics listen address (ACENTRIC_METRICS_PORT or ACENTRIC_METRICS_ADDR)")
	dataDir := fs.String("data-dir", s.Data, "Directory for the SQLite database and blobs (ACENTRIC_DATA)")
	publicURL := fs.String("public-url", s.PublicURL, "Where people and machines reach this server: without it, where each request came to")
	downloadsDir := fs.String("downloads-dir", s.Downloads, "Directory holding bundled acentric-machine binaries (<dir>/<os>/<arch>/acentric-machine)")
	releaseFeedURL := fs.String("release-feed", "", "A JSON release feed URL for /v1/updates in place of GitHub's releases")
	updaterDir := fs.String("updater-dir", s.UpdaterDir, "Shared updater sidecar directory")
	storageBackend := fs.String("storage-backend", s.StorageBackend, "Storage backend mode (sqlite or postgres; subscription providers require sqlite)")
	databaseURL := fs.String("database-url", s.DatabaseURL, "PostgreSQL connection URL (enables postgres backend when postgres:// or postgresql://)")
	enableChatGPT := fs.Bool("enable-chatgpt", s.ChatGPT, "Enable ChatGPT Plan OAuth subscription provider (SQLite only)")
	enableClaude := fs.Bool("enable-claude", s.Claude != nil, "Enable Claude Plan provider & lazy @anthropic-ai/claude-agent-sdk install (SQLite only)")
	databaseWait := fs.Duration("database-wait", s.DatabaseWait, "With postgres: how long a server waits for another server to let the database go before it gives up")
	workerdBin := fs.String("workerd-bin", s.WorkerdBin, "The workerd program agents' code runs in (default: workerd on PATH)")
	codeProcesses := fs.Int("code-processes", s.CodeProcesses, "How many workerd processes agents' code runs in, from 1 to 64 (ACENTRIC_CODE_PROCESSES, default 2)")
	maxTurns := fs.Int("max-turns", s.MaxTurns, "How many actors are in a turn at once, from 1 to 10000 (ACENTRIC_MAX_TURNS, default 1000); the rest wait their turn, in order")
	_ = fs.Parse(args)
	if *maxTurns < 1 || *maxTurns > 10000 {
		fmt.Fprintf(os.Stderr, "The server was not started: --max-turns is a whole number from 1 to 10000, and is %d\n", *maxTurns)
		os.Exit(2)
	}
	if *codeProcesses < 1 || *codeProcesses > 64 {
		fmt.Fprintf(os.Stderr, "The server was not started: --code-processes is a whole number from 1 to 64, and is %d\n", *codeProcesses)
		os.Exit(2)
	}

	backend := resolveStorageBackend(*storageBackend, *databaseURL)
	if err := core.ValidateSubscriptionConfig(core.SubscriptionConfig{
		StorageBackend: backend,
		EnableChatGPT:  *enableChatGPT,
		EnableClaude:   *enableClaude,
	}); err != nil {
		logger.Error("invalid subscription provider configuration", "error", err)
		os.Exit(1)
	}
	if backend != core.StorageSQLite && backend != core.StoragePostgres {
		logger.Error("unsupported storage backend", "backend", backend)
		os.Exit(1)
	}

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		logger.Error("create data directory", "error", err)
		os.Exit(1)
	}
	if backend == core.StorageSQLite {
		dataLock, err := ops.AcquireDataLock(*dataDir)
		if err != nil {
			logger.Error("lock data directory", "error", err)
			os.Exit(1)
		}
		defer dataLock.Release()
	}
	// One server for a database, as for a data directory ([SRV-034]); taken before anything is
	// written, so that a second server makes no key of its own.
	var dbLock *postgres.ServerLock
	if backend == core.StoragePostgres {
		var err error
		dbLock, err = postgres.AcquireServerLock(context.Background(), *databaseURL, *databaseWait)
		if err != nil {
			logger.Error("lock the database", "error", err)
			os.Exit(1)
		}
		defer dbLock.Release()
	}

	sealer, err := sealerOf(s, *dataDir)
	if err != nil {
		logger.Error("The server was not started: " + err.Error())
		os.Exit(1)
	}
	if s.SecretKey == nil {
		logger.Warn("ACENTRIC_SECRET_KEY is not set: agents can be given no secrets")
	}

	var (
		store       core.Store
		snapshooter ops.DBSnapshooter
	)
	if backend == core.StoragePostgres {
		pgStore, err := postgres.Open(context.Background(), *databaseURL)
		if err != nil {
			logger.Error("open postgres store", "error", err)
			os.Exit(1)
		}
		defer pgStore.Close()
		store = pgStore
		snapshooter = pgStore
	} else {
		sqStore, err := sqlite.Open(filepath.Join(*dataDir, "acentric.db"))
		if err != nil {
			logger.Error("open sqlite store", "error", err)
			os.Exit(1)
		}
		defer sqStore.Close()
		store = sqStore
		snapshooter = sqStore
	}

	authSvc, setupToken, err := core.NewAuthService(store, "", nil)
	if err != nil {
		logger.Error("initialize auth service", "error", err)
		os.Exit(1)
	}
	authSvc.SetAdminKey(s.AdminKey)

	providers := []core.ModelProvider{
		anthropic.New(nil).WithBaseURL(s.AnthropicURL),
		openai.New(nil),
		fireworks.New(nil),
	}
	if *enableChatGPT {
		providers = append(providers, chatgpt.New(chatgpt.Options{}))
		logger.Info("subscription provider enabled", "provider", "chatgpt")
	}
	if *enableClaude {
		cs := s.Claude
		if cs == nil {
			cs = &claudeSettings{Idle: 2 * time.Minute}
		}
		claudeProv, err := claude.Bootstrap(context.Background(), claude.BootstrapOptions{
			DataDir:        *dataDir,
			SDKDirOverride: cs.SDK,
			IdleAfter:      cs.Idle,
			MaxSessions:    cs.MaxSessions,
			Report:         func(line string) { logger.Warn(line, "from", "claude") },
		})
		if err != nil {
			logger.Error("bootstrap claude plan provider", "error", err)
			os.Exit(1)
		}
		providers = append(providers, claudeProv)
		logger.Info("subscription provider enabled", "provider", "claude", "sdk_version", claude.SDKVersion)
	}
	registry := core.NewProviderRegistry(providers...)
	accountSvc := core.NewAccountService(store, sealer, registry, store, nil)

	blobStore, err := blob.OpenFS(filepath.Join(*dataDir, "blobs"))
	if err != nil {
		logger.Error("open blob store", "error", err)
		os.Exit(1)
	}
	eventBus := bus.NewMemory()
	// Agents' code runs in workerd: a server without it could deploy and run nothing.
	workerdPath, err := resolveWorkerd(*workerdBin)
	if err != nil {
		logger.Error("workerd is needed to run agents' code", "error", err)
		os.Exit(1)
	}
	network := workerd.NetworkPolicy{AllowAny: s.NetworkAny, AllowCIDRs: s.NetworkAllow}
	execSvc, err := workerd.New(workerd.Options{
		Binary:    workerdPath,
		Network:   network,
		Processes: *codeProcesses,
		Log:       func(line string) { logger.Warn(line, "from", "workerd") },
	})
	if err != nil {
		logger.Error("initialize workerd executor", "error", err)
		os.Exit(1)
	}
	defer execSvc.Close()
	// The processes start beside the rest: one that does not is said, and /health says it
	// until one runs.
	go func() {
		if err := execSvc.Start(context.Background()); err != nil {
			logger.Error("workerd did not start", "error", err)
		}
	}()

	agentSvc := core.NewAgentService(store, blobStore, sealer, execSvc, nil)
	actorSvc := core.NewActorService(store, blobStore, eventBus, sealer, execSvc, registry, nil)
	settingsSvc := core.NewSettingsService(store, sealer, os.Getenv, nil)
	harnessSvc := core.NewHarness(
		store, blobStore, eventBus, sealer, execSvc, registry, actorSvc, settingsSvc,
		quickjs.New(), mcp.NewClientWithOptions(mcp.Options{BlockPrivateNetworks: !s.NetworkAny, Allow: s.NetworkAllow}), search.NewClient(nil),
		nil, core.HarnessOptions{MaxConcurrentTurns: *maxTurns},
	)
	machineHub := machine.NewHub()
	sandboxReg := core.NewSandboxProviderRegistry(sandbox.NewBoatProvider(sandbox.BoatOptions{
		BaseURL: s.BoatURL,
	}))
	// The public address when it was given: without it, a sandbox's daemon and the install script
	// are given the address each request came to.
	givenPublicURL := strings.TrimRight(strings.TrimSpace(*publicURL), "/")
	machineSvc := core.NewMachineService(store, sealer, machineHub, sandboxReg, givenPublicURL, nil)
	harnessSvc.SetMachines(machineSvc)
	machineHub.Bind(machineSvc, harnessSvc)

	var binProv core.MachineBinaryProvider
	if *downloadsDir != "" {
		binProv = &ops.DirBinaryProvider{Dir: *downloadsDir}
	}
	opsSvc := core.NewOpsService(
		store, sealer, machineHub,
		ops.NewBackupExecutor(snapshooter, filepath.Join(*dataDir, "blobs")),
		releaseFeed(*releaseFeedURL, s.UpdateCheck),
		binProv,
		nil,
	)
	opsSvc.SetActorDeleter(func(ctx context.Context, actorID string) error {
		return actorSvc.DeleteActor(ctx, protocol.Principal{Kind: protocol.PrincipalOwner}, actorID, true)
	})
	if strings.TrimSpace(*updaterDir) != "" {
		opsSvc.SetUpdater(ops.NewUpdaterFolder(*updaterDir, nil))
		logger.Info("updater sidecar folder attached", "dir", *updaterDir)
	}

	metricsReg := ops.NewMetrics(func(ctx context.Context) (protocol.EngineStats, error) {
		return opsSvc.GetStats(ctx, protocol.Principal{Kind: protocol.PrincipalOwner})
	})
	told := ops.NewObserving(logger, metricsReg)
	opsSvc.SetModelUsageHook(told.ModelCalled)
	actorSvc.SetObserver(told.Observer())

	authSvc.SetAudit(opsSvc)
	accountSvc.SetAudit(opsSvc)
	agentSvc.SetAudit(opsSvc)
	actorSvc.SetAudit(opsSvc)
	settingsSvc.SetAudit(opsSvc)
	harnessSvc.SetOps(opsSvc, opsSvc)
	machineSvc.SetOps(opsSvc, binProv)

	if _, err := store.GetOwner(context.Background()); errors.Is(err, core.ErrNotFound) {
		logger.Info("first-time setup required: call POST /v1/setup with this one-time token", "setup_token", setupToken)
	}
	// Nothing could call a server with no key and no admin key: its first key is written to a
	// file of the data's, for its user alone, and never to the log.
	if first, err := authSvc.FirstKey(context.Background()); err != nil {
		logger.Error("make the first key", "error", err)
		os.Exit(1)
	} else if first != "" {
		file := filepath.Join(*dataDir, firstKeyFile)
		if err := os.WriteFile(file, []byte(first+"\n"), 0o600); err != nil {
			logger.Error("write the first key", "error", err)
			os.Exit(1)
		}
		_ = os.Chmod(file, 0o600)
		logger.Info("key: the first key, which may do everything, is in " + file)
		logger.Info("Copy it somewhere safe, and remove the file: it is not written again.")
	}

	// A server told to stop goes on answering for drainFor once /health says it is stopping:
	// for what is in front to see that, and send requests elsewhere ([SRV-038]).
	var draining atomic.Bool
	ready := func(ctx context.Context) []string {
		var problems []string
		if draining.Load() {
			problems = append(problems, "it is stopping")
		}
		if _, err := store.GetOwner(ctx); err != nil && !errors.Is(err, core.ErrNotFound) {
			problems = append(problems, "its database does not answer: "+err.Error())
		}
		if execSvc.Live() == 0 && execSvc.Start(ctx) != nil {
			problems = append(problems, "no process runs agents' code")
		}
		return problems
	}
	api := server.New(server.Deps{
		PublicURL:     givenPublicURL,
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
		Answered: func(a server.Answered) {
			told.Answered(a.Method, a.Route, a.Status, a.Duration, a.RequestID, a.By)
		},
		Report: told.Failed,
		Ready:  ready,
	})
	srv := &http.Server{
		Addr:              *addr,
		Handler:           api,
		ReadHeaderTimeout: 10 * time.Second,
		// Longer than what is in front keeps a connection it has no use for, so that it is
		// never the server that closes one a request is just being sent on.
		IdleTimeout: 65 * time.Second,
	}
	srv.RegisterOnShutdown(api.EndStreams)

	var metricsSrv *http.Server
	if strings.TrimSpace(*metricsAddr) != "" {
		metricsSrv = &http.Server{
			Addr:              *metricsAddr,
			Handler:           metricsReg.Handler(),
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			logger.Info("prometheus metrics server listening", "addr", *metricsAddr)
			if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("metrics server error", "error", err)
			}
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// A server whose database another server may now have stops: two would run the same schedules.
	lockLost := make(chan struct{})
	if dbLock != nil {
		go func() {
			select {
			case <-dbLock.Lost():
				logger.Error("the database is no longer this server's: stopping")
				close(lockLost)
				stop()
			case <-ctx.Done():
			}
		}()
	}

	// Commands that went on on machines while the engine was away are waited for again, before
	// any daemon connects to say how they ended.
	if err := machineSvc.ResumeCommands(ctx); err != nil {
		logger.Error("machine command recovery failed", "error", err)
	}
	if recovered, err := harnessSvc.RecoverAll(ctx); err != nil {
		logger.Error("boot recovery failed", "error", err)
	} else if recovered > 0 {
		logger.Info("recovered unfinished actors on startup", "count", recovered)
	}

	// Template builds the last run left unfinished have failed: what they left at a provider goes.
	if err := machineSvc.RecoverSandboxes(ctx); err != nil {
		logger.Error("sandbox recovery failed", "error", err)
	}

	retentionPolicy := core.RetentionPolicy{
		ArchivedActorTTL: s.RetainArchived,
		AuditTTL:         s.RetainAudit,
		UsageTTL:         s.RetainUsage,
	}

	go func() {
		secTicker := time.NewTicker(time.Second)
		backupTicker := time.NewTicker(30 * time.Second)
		retentionTicker := time.NewTicker(time.Hour)
		defer secTicker.Stop()
		defer backupTicker.Stop()
		defer retentionTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-secTicker.C:
				_ = harnessSvc.TickSchedules(ctx)
				_ = machineSvc.SweepIdleSandboxes(ctx)
			case <-backupTicker.C:
				if _, err := opsSvc.TickScheduledBackups(ctx); err != nil && ctx.Err() == nil {
					metricsReg.BackupFailed()
					logger.Error("a backup failed", "error", err)
				}
			case <-retentionTicker.C:
				res, err := opsSvc.SweepRetention(ctx, retentionPolicy)
				if err != nil {
					if ctx.Err() == nil {
						logger.Error("removing old data failed", "error", err)
					}
					continue
				}
				told.Removed(res)
			}
		}
	}()

	go func() {
		<-ctx.Done()
		logger.Info("stopping")
		draining.Store(true)
		select {
		case <-lockLost:
			// Another server may have the database already: this one stops at once.
		case <-time.After(drainFor):
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		if metricsSrv != nil {
			_ = metricsSrv.Shutdown(shutdownCtx)
		}
		_ = harnessSvc.Close(shutdownCtx)
		machineSvc.Close()
		registry.Close()
	}()

	logger.Info(fmt.Sprintf("acentric-server %s listening on http://%s", protocol.Version, *addr), "channel", protocol.Channel, "data", *dataDir)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server exited with error", "error", err)
		os.Exit(1)
	}
	select {
	case <-lockLost:
		os.Exit(1)
	default:
	}
}

// resolveWorkerd is the workerd program the server runs: the one named, or workerd on PATH.
func resolveWorkerd(named string) (string, error) {
	named = strings.TrimSpace(named)
	if named == "" {
		path, err := exec.LookPath("workerd")
		if err != nil {
			return "", fmt.Errorf("no workerd on PATH: install it, or name it with --workerd-bin or ACENTRIC_WORKERD_BIN")
		}
		return path, nil
	}
	info, err := os.Stat(named)
	if err != nil {
		return "", fmt.Errorf("ACENTRIC_WORKERD_BIN names %s, which is not there", named)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("ACENTRIC_WORKERD_BIN names %s, which is not a program", named)
	}
	return named, nil
}

// drainFor is how long a server told to stop goes on answering, once /health says it is
// stopping ([SRV-038]).
const drainFor = 3 * time.Second

// firstKeyFile is where in the data a server that had no key writes the first one it made.
const firstKeyFile = "first-admin-key"

// sealerOf is what values are sealed with: the server's key and the keys before it, or nothing
// for a server started without one ([SRV-037]).
func sealerOf(s settings, dataDir string) (core.Sealer, error) {
	if s.SecretKey == nil {
		// A key beside the database is in every copy of it: it is given to the server instead.
		if _, err := os.Stat(filepath.Join(dataDir, "master.key")); err == nil {
			return nil, fmt.Errorf("%s has master.key, which this version no longer reads beside the database: give it as ACENTRIC_SECRET_KEY_FILE=%s, or move it out of the data and give it from there", dataDir, filepath.Join(dataDir, "master.key"))
		}
		return core.NoKeySealer{}, nil
	}
	return core.NewMultiKeySealer(s.SecretKey.Key, oldKeyBytes(s)...)
}

// releaseFeed is where the server reads its releases: a feed given, GitHub's releases, or none.
func releaseFeed(feedURL string, check bool) core.ReleaseFeed {
	switch {
	case strings.TrimSpace(feedURL) != "":
		return &ops.HTTPReleaseFeed{URL: feedURL}
	case check:
		return &ops.GitHubReleaseFeed{}
	default:
		return nil
	}
}

func resolveStorageBackend(explicit, databaseURL string) core.StorageBackend {
	if strings.TrimSpace(explicit) != "" {
		return core.StorageBackend(strings.ToLower(strings.TrimSpace(explicit)))
	}
	u := strings.ToLower(strings.TrimSpace(databaseURL))
	if strings.HasPrefix(u, "postgres://") || strings.HasPrefix(u, "postgresql://") {
		return core.StoragePostgres
	}
	return core.StorageSQLite
}
