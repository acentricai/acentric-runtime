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

	"github.com/acentricai/acentric-runtime/internal/backups"
	"github.com/acentricai/acentric-runtime/internal/blob"
	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/executors/workerd"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/machines/sandbox"
	"github.com/acentricai/acentric-runtime/internal/mcp"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
	"github.com/acentricai/acentric-runtime/internal/providers/anthropic"
	"github.com/acentricai/acentric-runtime/internal/providers/antigravity"
	"github.com/acentricai/acentric-runtime/internal/providers/chatgpt"
	"github.com/acentricai/acentric-runtime/internal/providers/claude"
	"github.com/acentricai/acentric-runtime/internal/providers/fireworks"
	"github.com/acentricai/acentric-runtime/internal/providers/openai"
	"github.com/acentricai/acentric-runtime/internal/runtime"
	"github.com/acentricai/acentric-runtime/internal/store/postgres"
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
	"github.com/acentricai/acentric-runtime/internal/store/sqlstore"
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
		case "backup", "check-backup", "restore":
			os.Exit(runBackupCommand(s, os.Args[1], os.Args[2:]))
		case "compact":
			os.Exit(runCompact(s))
		case "reseal":
			runResealSubcommand(logger, s, os.Args[2:])
			return
		case "serve":
			os.Exit(runServe(logger, s, os.Args[2:]))
		}
	}
	os.Exit(runServe(logger, s, os.Args[1:]))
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
	var store *sqlstore.Store
	if backend == kit.StoragePostgres {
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
		store = pgStore.Store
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
		store = sqStore.Store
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

func runServe(logger *slog.Logger, s settings, args []string) int {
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
	storageBackend := fs.String("storage-backend", s.StorageBackend, "Storage backend mode (sqlite or postgres; plans require sqlite)")
	databaseURL := fs.String("database-url", s.DatabaseURL, "PostgreSQL connection URL (enables postgres backend when postgres:// or postgresql://)")
	enableChatGPT := fs.Bool("enable-chatgpt", s.ChatGPT, "Enable ChatGPT Plan OAuth subscription provider (SQLite only)")
	enableClaude := fs.Bool("enable-claude", s.Claude != nil, "Enable Claude Plan provider & lazy @anthropic-ai/claude-agent-sdk install (SQLite only)")
	enableAntigravity := fs.Bool("enable-antigravity", s.Antigravity != nil, "Enable Antigravity Plan provider & lazy Antigravity CLI download (SQLite only)")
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
	var enabledPlans []protocol.Provider
	if *enableChatGPT {
		enabledPlans = append(enabledPlans, chatgpt.Description())
	}
	if *enableClaude {
		enabledPlans = append(enabledPlans, claude.Description())
	}
	if *enableAntigravity {
		enabledPlans = append(enabledPlans, antigravity.Description())
	}
	if err := providers.ValidateProviderStorage(backend, enabledPlans); err != nil {
		logger.Error("invalid subscription provider configuration", "error", err)
		os.Exit(1)
	}
	if backend != kit.StorageSQLite && backend != kit.StoragePostgres {
		logger.Error("unsupported storage backend", "backend", backend)
		os.Exit(1)
	}

	if abs, err := filepath.Abs(*dataDir); err == nil {
		*dataDir = abs
	}
	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		logger.Error("create data directory", "error", err)
		os.Exit(1)
	}
	if backend == kit.StorageSQLite {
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
	if backend == kit.StoragePostgres {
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

	// A database this version changes is backed up first, as the backups are set; and meanwhile
	// its port says the server is upgrading, until the server itself takes it ([SRV-039]).
	var holding *backups.Holding
	if !s.BackupDirGiven {
		s.BackupDir = filepath.Join(*dataDir, "backups")
	}
	backupBase := backups.Options{
		Data:    *dataDir,
		Dir:     s.BackupDir,
		Version: protocol.Version,
		Keys:    keysOf(s),
		Log:     logger,
	}
	if backend == kit.StorageSQLite {
		upgrading, err := backups.Upgrading(*dataDir)
		if err != nil {
			logger.Error("The server was not started: its database could not be read: " + err.Error())
			os.Exit(1)
		}
		if upgrading {
			logger.Info(fmt.Sprintf("upgrading the database to %s: the server answers once it has", protocol.Version))
			if !strings.HasSuffix(*addr, ":0") {
				if holding, err = backups.HoldPort(*addr, protocol.Version); err != nil {
					logger.Error("The server was not started: " + err.Error())
					os.Exit(1)
				}
			}
		}
		if _, err := backups.BeforeUpgrade(context.Background(), backups.BeforeUpgradeOptions{Base: backupBase, Env: s.Backups, Sealer: sealer}); err != nil {
			holding.Close()
			logger.Error("The server was not started: " + err.Error())
			os.Exit(1)
		}
	}

	var (
		store       *sqlstore.Store
		backupStore backups.SettingsStore
	)
	if backend == kit.StoragePostgres {
		pgStore, err := postgres.Open(context.Background(), *databaseURL)
		if err != nil {
			logger.Error("open postgres store", "error", err)
			os.Exit(1)
		}
		defer pgStore.Close()
		store = pgStore.Store
	} else {
		sqStore, err := sqlite.Open(filepath.Join(*dataDir, "acentric.db"))
		if err != nil {
			logger.Error("open sqlite store", "error", err)
			os.Exit(1)
		}
		defer sqStore.Close()
		store = sqStore.Store
		backupStore = sqStore.Store
	}

	modelProviders := []providers.ModelProvider{
		anthropic.New(nil).WithBaseURL(s.AnthropicURL),
		openai.New(nil),
		fireworks.New(nil),
	}
	if *enableChatGPT {
		hostID, err := chatGPTHostID(*dataDir)
		if err != nil {
			logger.Error("load ChatGPT host ID", "error", err)
			os.Exit(1)
		}
		modelProviders = append(modelProviders, chatgpt.New(chatgpt.Options{HostID: hostID}))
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
		modelProviders = append(modelProviders, claudeProv)
		logger.Info("subscription provider enabled", "provider", "claude", "sdk_version", claude.SDKVersion)
	}
	if *enableAntigravity {
		as := s.Antigravity
		if as == nil {
			as = &antigravitySettings{Idle: 2 * time.Minute}
		}
		agyProv, err := antigravity.Bootstrap(context.Background(), antigravity.BootstrapOptions{
			DataDir:        *dataDir,
			BinaryOverride: as.Binary,
			IdleAfter:      as.Idle,
			MaxSessions:    as.MaxSessions,
			Report:         func(line string) { logger.Warn(line, "from", "antigravity") },
		})
		if err != nil {
			logger.Error("bootstrap antigravity plan provider", "error", err)
			os.Exit(1)
		}
		modelProviders = append(modelProviders, agyProv)
		logger.Info("subscription provider enabled", "provider", "antigravity", "cli_version", antigravity.CLIVersion)
	}

	blobStore, err := blob.OpenFS(filepath.Join(*dataDir, "blobs"))
	if err != nil {
		logger.Error("open blob store", "error", err)
		os.Exit(1)
	}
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
	execStartCtx, execStartCancel := context.WithCancel(context.Background())
	defer execStartCancel()
	// The processes start beside the rest: one that does not is said, and /health says it
	// until one runs.
	go func() {
		if err := execSvc.Start(execStartCtx); err != nil && execStartCtx.Err() == nil {
			logger.Error("workerd did not start", "error", err)
		}
	}()

	var binProv kit.MachineBinaryProvider
	if *downloadsDir != "" {
		binProv = &ops.DirBinaryProvider{Dir: *downloadsDir}
	}
	var updater ops.UpdaterBridge
	if strings.TrimSpace(*updaterDir) != "" {
		updater = ops.NewUpdaterFolder(*updaterDir, nil)
		logger.Info("updater sidecar folder attached", "dir", *updaterDir)
	}
	// The server's own backups, of its SQLite database and its blobs: a server whose database is
	// in Postgres takes none, as Postgres's own tools back that up.
	var backupsCfg *runtime.BackupsConfig
	if backend == kit.StorageSQLite {
		backupsCfg = &runtime.BackupsConfig{
			Store: backupStore,
			Env:   s.Backups,
			Base:  backupBase,
		}
	}

	rt, err := runtime.New(context.Background(), runtime.Config{
		Store:            store,
		Blobs:            blobStore,
		Sealer:           sealer,
		Executor:         execSvc,
		MCP:              mcp.NewClientWithOptions(mcp.Options{BlockPrivateNetworks: !s.NetworkAny, Allow: s.NetworkAllow}),
		Providers:        modelProviders,
		SandboxProviders: []machines.SandboxProvider{sandbox.NewBoatProvider(sandbox.BoatOptions{BaseURL: s.BoatURL})},
		ReleaseFeed:      releaseFeed(*releaseFeedURL, s.UpdateCheck),
		BinaryProvider:   binProv,
		Updater:          updater,
		Backups:          backupsCfg,
		AdminKey:         s.AdminKey,
		PublicURL:        *publicURL,
		Logger:           logger,
		HarnessOptions:   engine.HarnessOptions{MaxConcurrentTurns: *maxTurns},
	})
	if err != nil {
		holding.Close()
		logger.Error("The server was not started: " + err.Error())
		return 1
	}

	if _, err := store.GetOwner(context.Background()); errors.Is(err, kit.ErrNotFound) {
		logger.Info("first-time setup required: call POST /v1/setup with this one-time token", "setup_token", rt.SetupToken)
	}
	// Nothing could call a server with no key and no admin key: its first key is written to a
	// file of the data's, for its user alone, and never to the log.
	if first, err := rt.Auth.FirstKey(context.Background()); err != nil {
		logger.Error("make the first key", "error", err)
		return 1
	} else if first != "" {
		file := filepath.Join(*dataDir, firstKeyFile)
		if err := os.WriteFile(file, []byte(first+"\n"), 0o600); err != nil {
			logger.Error("write the first key", "error", err)
			return 1
		}
		if err := os.Chmod(file, 0o600); err != nil {
			logger.Error("chmod first key file", "error", err)
			return 1
		}
		logger.Info("key: the first key, which may do everything, is in " + file)
		logger.Info("Copy it somewhere safe, and remove the file: it is not written again.")
	}

	// A server told to stop goes on answering for drainFor once /health says it is stopping:
	// for what is in front to see that, and send requests elsewhere ([SRV-038]).
	var draining atomic.Bool
	api := rt.NewServer(runtime.ServerOptions{
		ExtraReady: func(ctx context.Context) []string {
			var problems []string
			if draining.Load() {
				problems = append(problems, "it is stopping")
				return problems
			}
			if execSvc.Live() == 0 && execSvc.Start(ctx) != nil {
				problems = append(problems, "no process runs agents' code")
			}
			return problems
		},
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
			Handler:           rt.MetricsHandler(),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       5 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       30 * time.Second,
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

	_, _ = rt.Recover(ctx)

	rt.StartLoops(ctx, runtime.LoopOptions{
		RetentionPolicy: ops.RetentionPolicy{
			ArchivedActorTTL: s.RetainArchived,
			AuditTTL:         s.RetainAudit,
			UsageTTL:         s.RetainUsage,
		},
	})

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		logger.Info("stopping")
		draining.Store(true)
		execStartCancel()
		select {
		case <-lockLost:
			// Another server may have the database already: this one stops at once.
		case <-time.After(drainFor):
		}
		httpCtx, httpCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = srv.Shutdown(httpCtx)
		if metricsSrv != nil {
			_ = metricsSrv.Shutdown(httpCtx)
		}
		httpCancel()

		// Dedicated runtime drain budget so slow HTTP shutdown does not starve active turns.
		rtCtx, rtCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = rt.Close(rtCtx)
		rtCancel()
	}()

	// The port is the server's own from here: the one held while it upgraded is handed over.
	var serve func() error = srv.ListenAndServe
	if holding != nil {
		ln := holding.Listener()
		serve = func() error { return srv.Serve(ln) }
	}
	logger.Info(fmt.Sprintf("acentric-server %s listening on http://%s", protocol.Version, *addr), "channel", protocol.Channel, "data", *dataDir)
	serveErr := serve()
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		logger.Error("server exited with error", "error", serveErr)
		stop()
	}
	// Wait for full graceful shutdown (HTTP drain + rt.Close) BEFORE deferred store/executor/lock closes run.
	<-shutdownDone
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return 1
	}
	select {
	case <-lockLost:
		return 1
	default:
		return 0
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
func sealerOf(s settings, dataDir string) (kit.Sealer, error) {
	if s.SecretKey == nil {
		// A key beside the database is in every copy of it: it is given to the server instead.
		if _, err := os.Stat(filepath.Join(dataDir, "master.key")); err == nil {
			return nil, fmt.Errorf("%s has master.key, which this version no longer reads beside the database: give it as ACENTRIC_SECRET_KEY_FILE=%s, or move it out of the data and give it from there", dataDir, filepath.Join(dataDir, "master.key"))
		}
		return kit.NoKeySealer{}, nil
	}
	return kit.NewMultiKeySealer(s.SecretKey.Key, oldKeyBytes(s)...)
}

// releaseFeed is where the server reads its releases: a feed given, GitHub's releases, or none.
func releaseFeed(feedURL string, check bool) ops.ReleaseFeed {
	switch {
	case strings.TrimSpace(feedURL) != "":
		return &ops.HTTPReleaseFeed{URL: feedURL}
	case check:
		return &ops.GitHubReleaseFeed{}
	default:
		return nil
	}
}

func resolveStorageBackend(explicit, databaseURL string) kit.StorageBackend {
	if strings.TrimSpace(explicit) != "" {
		return kit.StorageBackend(strings.ToLower(strings.TrimSpace(explicit)))
	}
	u := strings.ToLower(strings.TrimSpace(databaseURL))
	if strings.HasPrefix(u, "postgres://") || strings.HasPrefix(u, "postgresql://") {
		return kit.StoragePostgres
	}
	return kit.StorageSQLite
}
