package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/acentricai/acentric-runtime/internal/blob"
	"github.com/acentricai/acentric-runtime/internal/bus"
	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/executor/coderunner"
	"github.com/acentricai/acentric-runtime/internal/executor/workerd"
	"github.com/acentricai/acentric-runtime/internal/machine"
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
	"github.com/acentricai/acentric-runtime/internal/store/sqlite"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	dataDir := flag.String("data-dir", ".acentric", "Directory for SQLite database and master key")
	publicURL := flag.String("public-url", "http://127.0.0.1:8080", "Public server URL used for sandbox provisioning")
	downloadsDir := flag.String("downloads-dir", "", "Optional directory holding bundled acentric-machine binaries (<dir>/<os>/<arch>/acentric-machine)")
	releaseFeedURL := flag.String("release-feed", "", "Optional JSON release feed URL for /v1/updates")
	defaultBackend := os.Getenv("ACENTRIC_STORAGE_BACKEND")
	if defaultBackend == "" {
		defaultBackend = string(core.StorageSQLite)
	}
	storageBackend := flag.String("storage-backend", defaultBackend, "Storage backend mode (sqlite; subscription providers require single-node sqlite)")
	enableChatGPT := flag.Bool("enable-chatgpt", core.ParseFeatureToggle(os.Getenv("ACENTRIC_CHATGPT")), "Enable ChatGPT Plan OAuth subscription provider (SQLite only)")
	enableClaude := flag.Bool("enable-claude", core.ParseFeatureToggle(os.Getenv("ACENTRIC_CLAUDE")), "Enable Claude Plan provider & lazy @anthropic-ai/claude-agent-sdk install (SQLite only)")
	claudeSDKDir := flag.String("claude-sdk-dir", os.Getenv("ACENTRIC_CLAUDE_SDK"), "Optional pre-installed @anthropic-ai/claude-agent-sdk directory")
	boatURL := flag.String("boat-url", os.Getenv("ACENTRIC_BOAT_URL"), "Optional Boat API base URL override (defaults to https://boat.dev/api/v1)")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	if err := core.ValidateSubscriptionConfig(core.SubscriptionConfig{
		StorageBackend: core.StorageBackend(*storageBackend),
		EnableChatGPT:  *enableChatGPT,
		EnableClaude:   *enableClaude,
	}); err != nil {
		logger.Error("invalid subscription provider configuration", "error", err)
		os.Exit(1)
	}
	if core.StorageBackend(*storageBackend) != core.StorageSQLite {
		logger.Error("unsupported storage backend", "backend", *storageBackend)
		os.Exit(1)
	}

	dataLock, err := ops.AcquireDataLock(*dataDir)
	if err != nil {
		logger.Error("lock data directory", "error", err)
		os.Exit(1)
	}
	defer dataLock.Release()

	masterKey, err := loadOrCreateMasterKey(filepath.Join(*dataDir, "master.key"))
	if err != nil {
		logger.Error("load master key", "error", err)
		os.Exit(1)
	}
	sealer, err := core.NewAESGCMSealer(masterKey)
	if err != nil {
		logger.Error("initialize sealer", "error", err)
		os.Exit(1)
	}

	store, err := sqlite.Open(filepath.Join(*dataDir, "acentric.db"))
	if err != nil {
		logger.Error("open sqlite store", "error", err)
		os.Exit(1)
	}
	defer store.Close()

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
	if *enableClaude {
		claudeProv, err := claude.Bootstrap(context.Background(), claude.BootstrapOptions{
			DataDir:        *dataDir,
			SDKDirOverride: *claudeSDKDir,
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
	execSvc, err := workerd.New(workerd.Options{})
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
		coderunner.NewNodeRunner(), mcp.NewClientWithOptions(mcp.Options{BlockPrivateNetworks: true}), search.NewClient(nil),
		nil, core.HarnessOptions{},
	)
	machineHub := machine.NewHub()
	sandboxReg := core.NewSandboxProviderRegistry(sandbox.NewBoatProvider(sandbox.BoatOptions{
		BaseURL: *boatURL,
	}))
	machineSvc := core.NewMachineService(store, sealer, machineHub, sandboxReg, *publicURL, nil)
	harnessSvc.SetMachines(machineSvc)
	machineHub.Bind(machineSvc, harnessSvc)

	var binProv core.MachineBinaryProvider
	if *downloadsDir != "" {
		binProv = &ops.DirBinaryProvider{Dir: *downloadsDir}
	}
	opsSvc := core.NewOpsService(
		store, sealer, machineHub,
		ops.NewBackupExecutor(store, filepath.Join(*dataDir, "blobs")),
		&ops.HTTPReleaseFeed{URL: *releaseFeedURL},
		binProv,
		nil,
	)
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
			Auth:      authSvc,
			Accounts:  accountSvc,
			Agents:    agentSvc,
			Actors:    actorSvc,
			Harness:   harnessSvc,
			Settings:  settingsSvc,
			Machines:  machineSvc,
			MachineWS: machineHub,
			Ops:       opsSvc,
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if recovered, err := harnessSvc.RecoverAll(ctx); err != nil {
		logger.Error("boot recovery failed", "error", err)
	} else if recovered > 0 {
		logger.Info("recovered unfinished actors on startup", "count", recovered)
	}

	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = harnessSvc.TickSchedules(ctx)
				_ = machineSvc.SweepIdleSandboxes(ctx)
			}
		}
	}()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		_ = harnessSvc.Close(shutdownCtx)
	}()

	logger.Info("acentric-server starting", "addr", *addr, "data_dir", *dataDir, "version", protocol.Version, "channel", protocol.Channel)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server exited with error", "error", err)
		os.Exit(1)
	}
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
