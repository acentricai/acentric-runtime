package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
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
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "restore":
			runRestoreSubcommand(logger, os.Args[2:])
			return
		case "reseal":
			runResealSubcommand(logger, os.Args[2:])
			return
		case "serve":
			runServe(logger, os.Args[2:])
			return
		}
	}
	runServe(logger, os.Args[1:])
}

func runRestoreSubcommand(logger *slog.Logger, args []string) {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	archive := fs.String("archive", "", "Path to backup .tar.gz archive")
	dataDir := fs.String("data-dir", ".acentric", "Target data directory to restore into")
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

func runResealSubcommand(logger *slog.Logger, args []string) {
	fs := flag.NewFlagSet("reseal", flag.ExitOnError)
	dataDir := fs.String("data-dir", ".acentric", "Directory containing acentric.db and master.key")
	storageBackend := fs.String("storage-backend", os.Getenv("ACENTRIC_STORAGE_BACKEND"), "Storage backend (sqlite or postgres)")
	databaseURL := fs.String("database-url", os.Getenv("ACENTRIC_DATABASE_URL"), "PostgreSQL connection URL when using postgres backend")
	newKeyHex := fs.String("new-key", "", "Optional 64-char hex 32-byte master key (generated randomly if omitted)")
	oldKeysCSV := fs.String("old-keys", os.Getenv("ACENTRIC_OLD_MASTER_KEYS"), "Optional comma-separated legacy master keys (hex)")
	_ = fs.Parse(args)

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

	targetKey := strings.TrimSpace(*newKeyHex)
	if targetKey == "" {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			logger.Error("generate new master key", "error", err)
			os.Exit(1)
		}
		targetKey = hex.EncodeToString(raw)
	}

	var oldKeys []string
	if strings.TrimSpace(*oldKeysCSV) != "" {
		oldKeys = strings.Split(*oldKeysCSV, ",")
	}
	count, err := ops.ResealMasterKey(context.Background(), store, filepath.Join(*dataDir, "master.key"), targetKey, oldKeys...)
	if err != nil {
		logger.Error("reseal failed", "error", err)
		os.Exit(1)
	}
	logger.Info("master key rotated and values resealed", "resealed_rows", count, "backend", backend, "data_dir", *dataDir)
}

func runServe(logger *slog.Logger, args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "HTTP listen address")
	metricsAddr := fs.String("metrics-addr", os.Getenv("ACENTRIC_METRICS_ADDR"), "Optional internal Prometheus /metrics listen address (e.g. 127.0.0.1:9090)")
	dataDir := fs.String("data-dir", ".acentric", "Directory for SQLite database and master key")
	publicURL := fs.String("public-url", "http://127.0.0.1:8080", "Public server URL used for sandbox provisioning")
	downloadsDir := fs.String("downloads-dir", "", "Optional directory holding bundled acentric-machine binaries (<dir>/<os>/<arch>/acentric-machine)")
	releaseFeedURL := fs.String("release-feed", "", "Optional JSON release feed URL for /v1/updates")
	updaterDir := fs.String("updater-dir", os.Getenv("ACENTRIC_UPDATER_DIR"), "Optional shared updater sidecar directory")
	oldMasterKeysCSV := fs.String("old-master-keys", os.Getenv("ACENTRIC_OLD_MASTER_KEYS"), "Optional comma-separated legacy 32-byte hex master keys for decrypt fallback")
	retainArchived := fs.Duration("retain-archived", parseEnvDuration("ACENTRIC_RETAIN_ARCHIVED"), "Retention TTL for archived actors (0 disables)")
	retainAudit := fs.Duration("retain-audit", parseEnvDuration("ACENTRIC_RETAIN_AUDIT"), "Retention TTL for audit events (0 disables)")
	retainUsage := fs.Duration("retain-usage", parseEnvDuration("ACENTRIC_RETAIN_USAGE"), "Retention TTL for usage records (0 disables)")
	storageBackend := fs.String("storage-backend", os.Getenv("ACENTRIC_STORAGE_BACKEND"), "Storage backend mode (sqlite or postgres; subscription providers require sqlite)")
	databaseURL := fs.String("database-url", os.Getenv("ACENTRIC_DATABASE_URL"), "PostgreSQL connection URL (enables postgres backend when postgres:// or postgresql://)")
	enableChatGPT := fs.Bool("enable-chatgpt", core.ParseFeatureToggle(os.Getenv("ACENTRIC_CHATGPT")), "Enable ChatGPT Plan OAuth subscription provider (SQLite only)")
	enableClaude := fs.Bool("enable-claude", core.ParseFeatureToggle(os.Getenv("ACENTRIC_CLAUDE")), "Enable Claude Plan provider & lazy @anthropic-ai/claude-agent-sdk install (SQLite only)")
	claudeSDKDir := fs.String("claude-sdk-dir", os.Getenv("ACENTRIC_CLAUDE_SDK"), "Optional pre-installed @anthropic-ai/claude-agent-sdk directory")
	claudeIdle := fs.String("claude-idle", os.Getenv("ACENTRIC_CLAUDE_IDLE"), "With Claude: how long a conversation's Claude Code is kept with nothing to do before it is stopped, such as 90s (default 2m)")
	claudeSessions := fs.String("claude-sessions", os.Getenv("ACENTRIC_CLAUDE_SESSIONS"), "With Claude: how many conversations' Claude Code are kept at once (default one for each 600 MB of memory, 2 at least)")
	boatURL := fs.String("boat-url", os.Getenv("ACENTRIC_BOAT_URL"), "Optional Boat API base URL override (defaults to https://boat.dev/api/v1)")
	databaseWait := fs.Duration("database-wait", parseEnvDurationOr("ACENTRIC_DATABASE_WAIT", 30*time.Second), "With postgres: how long a server waits for another server to let the database go before it gives up")
	workerdBin := fs.String("workerd-bin", os.Getenv("ACENTRIC_WORKERD_BIN"), "The workerd program agents' code runs in (default: workerd on PATH)")
	maxTurnsRaw := fs.String("max-turns", os.Getenv("ACENTRIC_MAX_TURNS"), "How many actors are in a turn at once, from 1 to 10000 (default 1000); the rest wait their turn, in order")
	_ = fs.Parse(args)

	maxTurns, err := wholeNumber("ACENTRIC_MAX_TURNS", *maxTurnsRaw, 1000, 1, 10000)
	if err != nil {
		logger.Error("invalid settings", "error", err)
		os.Exit(1)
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
	// written, so that a second server makes no master key of its own.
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

	masterKey, err := loadOrCreateMasterKey(filepath.Join(*dataDir, "master.key"))
	if err != nil {
		logger.Error("load master key", "error", err)
		os.Exit(1)
	}
	oldKeys, err := parseHexKeys(*oldMasterKeysCSV)
	if err != nil {
		logger.Error("parse old master keys", "error", err)
		os.Exit(1)
	}
	sealer, err := core.NewMultiKeySealer(masterKey, oldKeys...)
	if err != nil {
		logger.Error("initialize sealer", "error", err)
		os.Exit(1)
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

	providers := []core.ModelProvider{
		anthropic.New(nil),
		openai.New(nil),
		fireworks.New(nil),
	}
	if *enableChatGPT {
		providers = append(providers, chatgpt.New(chatgpt.Options{}))
		logger.Info("subscription provider enabled", "provider", "chatgpt")
	}
	if !*enableClaude {
		for name, value := range map[string]string{"ACENTRIC_CLAUDE_IDLE": *claudeIdle, "ACENTRIC_CLAUDE_SESSIONS": *claudeSessions, "ACENTRIC_CLAUDE_SDK": *claudeSDKDir} {
			if strings.TrimSpace(value) != "" {
				logger.Error(name + " is for a server that has ACENTRIC_CLAUDE=on")
				os.Exit(1)
			}
		}
	}
	if *enableClaude {
		var idle time.Duration
		if v := strings.TrimSpace(*claudeIdle); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				logger.Error("ACENTRIC_CLAUDE_IDLE is a length of time, such as 90s or 2m", "value", v)
				os.Exit(1)
			}
			idle = d
		}
		var maxSessions int
		if v := strings.TrimSpace(*claudeSessions); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 1000 {
				logger.Error("ACENTRIC_CLAUDE_SESSIONS is a whole number from 1 to 1000", "value", v)
				os.Exit(1)
			}
			maxSessions = n
		}
		claudeProv, err := claude.Bootstrap(context.Background(), claude.BootstrapOptions{
			DataDir:        *dataDir,
			SDKDirOverride: *claudeSDKDir,
			IdleAfter:      idle,
			MaxSessions:    maxSessions,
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
	execSvc, err := workerd.New(workerd.Options{Binary: workerdPath})
	if err != nil {
		logger.Error("initialize workerd executor", "error", err)
		os.Exit(1)
	}
	defer execSvc.Close()

	agentSvc := core.NewAgentService(store, blobStore, sealer, execSvc, nil)
	actorSvc := core.NewActorService(store, blobStore, eventBus, sealer, execSvc, registry, nil)
	settingsSvc := core.NewSettingsService(store, sealer, os.Getenv, nil)
	harnessSvc := core.NewHarness(
		store, blobStore, eventBus, sealer, execSvc, registry, actorSvc, settingsSvc,
		quickjs.New(), mcp.NewClientWithOptions(mcp.Options{BlockPrivateNetworks: true}), search.NewClient(nil),
		nil, core.HarnessOptions{MaxConcurrentTurns: maxTurns},
	)
	machineHub := machine.NewHub()
	sandboxReg := core.NewSandboxProviderRegistry(sandbox.NewBoatProvider(sandbox.BoatOptions{
		BaseURL: *boatURL,
	}))
	machineSvc := core.NewMachineService(store, sealer, machineHub, sandboxReg, *publicURL, nil)
	// The public address when it was given: without it, the install script says the address each
	// request came to.
	givenPublicURL := ""
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "public-url" {
			givenPublicURL = *publicURL
		}
	})
	harnessSvc.SetMachines(machineSvc)
	machineHub.Bind(machineSvc, harnessSvc)

	var binProv core.MachineBinaryProvider
	if *downloadsDir != "" {
		binProv = &ops.DirBinaryProvider{Dir: *downloadsDir}
	}
	opsSvc := core.NewOpsService(
		store, sealer, machineHub,
		ops.NewBackupExecutor(snapshooter, filepath.Join(*dataDir, "blobs")),
		&ops.HTTPReleaseFeed{URL: *releaseFeedURL},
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
	opsSvc.SetModelUsageHook(metricsReg.ObserveModelCall)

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

	srv := &http.Server{
		Addr: *addr,
		Handler: server.New(server.Deps{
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
			OnHTTPRequest: metricsReg.ObserveHTTPRequest,
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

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
		ArchivedActorTTL: *retainArchived,
		AuditTTL:         *retainAudit,
		UsageTTL:         *retainUsage,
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
				_, _ = opsSvc.TickScheduledBackups(ctx)
			case <-retentionTicker.C:
				_, _ = opsSvc.SweepRetention(ctx, retentionPolicy)
			}
		}
	}()

	go func() {
		<-ctx.Done()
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

	logger.Info("acentric-server starting", "addr", *addr, "data_dir", *dataDir, "version", protocol.Version, "channel", protocol.Channel)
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

func loadOrCreateMasterKey(path string) ([]byte, error) {
	if raw, err := os.ReadFile(path); err == nil {
		key, err := hex.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil {
			return nil, err
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

func parseHexKeys(csv string) ([][]byte, error) {
	if strings.TrimSpace(csv) == "" {
		return nil, nil
	}
	var out [][]byte
	for _, part := range strings.Split(csv, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		raw, err := hex.DecodeString(part)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, nil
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

func parseEnvDuration(name string) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0
	}
	return d
}

// parseEnvDurationOr is the length of time an environment variable gives, or def when it gives none.
// wholeNumber is a setting that is a whole number from least to most, or otherwise when unset.
func wholeNumber(name, raw string, otherwise, least, most int) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return otherwise, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < least || n > most {
		return 0, fmt.Errorf("%s is a whole number from %d to %d, and is %s", name, least, most, raw)
	}
	return n, nil
}

func parseEnvDurationOr(name string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return def
	}
	return d
}
