package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const (
	maxJSONBodyBytes = 25 << 20 // 25 MiB (covers 20 MiB agent bundles + JSON framing)
	maxAuthBodyBytes = 64 << 10 // 64 KiB for unauthenticated auth/enrolment JSON endpoints
)

// Deps supplies narrow service interfaces to the HTTP server without coupling server to concrete implementations.
type Deps struct {
	Auth      AuthService
	Accounts  AccountService
	Agents    AgentService
	Actors    ActorService
	Harness   HarnessService
	Settings  SettingsService
	Machines  MachineService
	MachineWS MachineConnector
	Ops       OpsService
	// Backups is the server's own backups: nil for one that keeps its database in Postgres.
	Backups Backups
	// Answered is told of each request once it is answered: for the log and the metrics.
	Answered func(Answered)
	// Report is told of what the server itself failed at, with the request's ID.
	Report func(err error, requestID string)
	// Ready is what keeps the server from taking requests now, such as a database that does
	// not answer: /health says the server is not ready while there is any.
	Ready func(ctx context.Context) []string
	// KeepAlive is how often a stream of events with nothing to say says it is there: 25 s
	// by default ([SRV-038]).
	KeepAlive time.Duration
	// PublicURL is where people reach the server, when it was told: without it, where each
	// request says it came to.
	PublicURL string
	// InstallScript is the script that installs the machine program from the engine at server,
	// or false when server is not an address it can carry (machines/daemon.md). Without it, the engine
	// serves none.
	InstallScript func(server string) (string, bool)
}

// Server exposes Acentric's /v1 HTTP and WebSocket API.
type Server struct {
	deps Deps
	mux  *http.ServeMux
	// streams ends with EndStreams: streams of events end then, which no request otherwise
	// ends.
	streams    context.Context
	endStreams context.CancelFunc
}

// EndStreams ends every stream of events, as the server stops: give it to
// http.Server.RegisterOnShutdown.
func (s *Server) EndStreams() { s.endStreams() }

// New constructs a Server with all registered /v1 routes.
func New(deps Deps) *Server {
	s := &Server{
		deps: deps,
		mux:  http.NewServeMux(),
	}
	s.streams, s.endStreams = context.WithCancel(context.Background())
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /health", s.handleReady)
	s.mux.HandleFunc("GET /health/live", s.handleLive)

	// Single-owner auth & sessions
	s.mux.HandleFunc("POST /v1/setup", s.handleSetup)
	s.mux.HandleFunc("POST /v1/sign-in", s.handleSignIn)
	s.mux.HandleFunc("POST /v1/sign-out", s.requireAuth(s.handleSignOut))
	s.mux.HandleFunc("GET /v1/me", s.requireAuth(s.handleMe))
	s.mux.HandleFunc("POST /v1/me/password", s.requireAuth(s.handleChangePassword))
	s.mux.HandleFunc("GET /v1/sessions", s.requireAuth(s.handleListSessions))
	s.mux.HandleFunc("DELETE /v1/sessions/{session}", s.requireAuth(s.handleDeleteSession))

	// Scoped API keys
	s.mux.HandleFunc("POST /v1/keys", s.requireAuth(s.handleCreateKey))
	s.mux.HandleFunc("GET /v1/keys", s.requireAuth(s.handleListKeys))
	s.mux.HandleFunc("GET /v1/keys/{key}", s.requireAuth(s.handleGetKey))
	s.mux.HandleFunc("DELETE /v1/keys/{key}", s.requireAuth(s.handleDeleteKey))

	// Providers, Accounts & Unified Sign-Ins
	s.mux.HandleFunc("GET /v1/providers", s.requireAuth(s.handleListProviders))
	s.mux.HandleFunc("GET /v1/providers/{provider}", s.requireAuth(s.handleGetProvider))
	s.mux.HandleFunc("GET /v1/accounts", s.requireAuth(s.handleListAccounts))
	s.mux.HandleFunc("POST /v1/accounts", s.requireAuth(s.handleCreateAccount))
	s.mux.HandleFunc("GET /v1/accounts/{account}", s.requireAuth(s.handleGetAccount))
	s.mux.HandleFunc("PATCH /v1/accounts/{account}", s.requireAuth(s.handleUpdateAccount))
	s.mux.HandleFunc("DELETE /v1/accounts/{account}", s.requireAuth(s.handleDeleteAccount))
	s.mux.HandleFunc("POST /v1/sign-ins", s.requireAuth(s.handleStartSignIn))
	s.mux.HandleFunc("GET /v1/sign-ins/{signIn}", s.requireAuth(s.handleGetSignIn))
	s.mux.HandleFunc("POST /v1/sign-ins/{signIn}/complete", s.requireAuth(s.handleCompleteSignIn))
	s.mux.HandleFunc("DELETE /v1/sign-ins/{signIn}", s.requireAuth(s.handleCancelSignIn))

	// Deployments, Agents & Agent Secrets
	s.mux.HandleFunc("POST /v1/deployments", s.requireAuth(s.handleDeploy))
	s.mux.HandleFunc("GET /v1/agents", s.requireAuth(s.handleListAgents))
	s.mux.HandleFunc("GET /v1/agents/{agent}", s.requireAuth(s.handleGetAgent))
	s.mux.HandleFunc("PATCH /v1/agents/{agent}", s.requireAuth(s.handleUpdateAgent))
	s.mux.HandleFunc("DELETE /v1/agents/{agent}", s.requireAuth(s.handleDeleteAgent))
	s.mux.HandleFunc("GET /v1/agents/{agent}/deployments", s.requireAuth(s.handleListDeployments))
	s.mux.HandleFunc("GET /v1/agents/{agent}/deployments/{deployment}", s.requireAuth(s.handleGetDeployment))
	s.mux.HandleFunc("GET /v1/agents/{agent}/deployments/{deployment}/code", s.requireAuth(s.handleGetDeploymentCode))
	s.mux.HandleFunc("GET /v1/agents/{agent}/secrets", s.requireAuth(s.handleListAgentSecrets))
	s.mux.HandleFunc("PUT /v1/agents/{agent}/secrets/{name}", s.requireAuth(s.handleSetAgentSecret))
	s.mux.HandleFunc("DELETE /v1/agents/{agent}/secrets/{name}", s.requireAuth(s.handleDeleteAgentSecret))

	// Actors, Sealed Sub-Resources, Lifecycle & Interaction
	s.mux.HandleFunc("POST /v1/agents/{agent}/actors", s.requireAuth(s.handleCreateActor))
	s.mux.HandleFunc("GET /v1/actors", s.requireAuth(s.handleListActors))
	s.mux.HandleFunc("GET /v1/actors/{actor}", s.requireAuth(s.handleGetActor))
	s.mux.HandleFunc("PATCH /v1/actors/{actor}", s.requireAuth(s.handleUpdateActor))
	s.mux.HandleFunc("DELETE /v1/actors/{actor}", s.requireAuth(s.handleDeleteActor))
	s.mux.HandleFunc("POST /v1/actors/{actor}/archive", s.requireAuth(s.handleArchiveActor))
	s.mux.HandleFunc("POST /v1/actors/{actor}/unarchive", s.requireAuth(s.handleUnarchiveActor))
	s.mux.HandleFunc("GET /v1/actors/{actor}/secrets", s.requireAuth(s.handleListActorSecrets))
	s.mux.HandleFunc("PUT /v1/actors/{actor}/secrets/{name}", s.requireAuth(s.handleSetActorSecret))
	s.mux.HandleFunc("DELETE /v1/actors/{actor}/secrets/{name}", s.requireAuth(s.handleDeleteActorSecret))
	s.mux.HandleFunc("GET /v1/actors/{actor}/mcps", s.requireAuth(s.handleListActorMCPs))
	s.mux.HandleFunc("PUT /v1/actors/{actor}/mcps/{name}", s.requireAuth(s.handleUpsertActorMCP))
	s.mux.HandleFunc("DELETE /v1/actors/{actor}/mcps/{name}", s.requireAuth(s.handleDeleteActorMCP))
	s.mux.HandleFunc("PUT /v1/actors/{actor}/env/{name}", s.requireAuth(s.handleSetActorEnv))
	s.mux.HandleFunc("DELETE /v1/actors/{actor}/env/{name}", s.requireAuth(s.handleDeleteActorEnv))
	s.mux.HandleFunc("POST /v1/actors/{actor}/inputs", s.requireAuth(s.handleSendInput))
	s.mux.HandleFunc("GET /v1/actors/{actor}/inputs", s.requireAuth(s.handleListInputs))
	s.mux.HandleFunc("GET /v1/actors/{actor}/messages", s.requireAuth(s.handleListMessages))
	s.mux.HandleFunc("GET /v1/actors/{actor}/events", s.requireAuth(s.handleActorEvents))
	s.mux.HandleFunc("GET /v1/actors/{actor}/store", s.requireAuth(s.handleListActorStore))
	s.mux.HandleFunc("GET /v1/actors/{actor}/subagents", s.requireAuth(s.handleListActorSubagents))
	s.mux.HandleFunc("GET /v1/actors/{actor}/blobs/{digest}", s.requireAuth(s.handleGetActorBlob))

	// Harness Lifecycle, Tasks & Compaction
	s.mux.HandleFunc("POST /v1/actors/{actor}/interrupt", s.requireAuth(s.handleInterruptActor))
	s.mux.HandleFunc("POST /v1/actors/{actor}/abort", s.requireAuth(s.handleAbortActor))
	s.mux.HandleFunc("POST /v1/actors/{actor}/retry", s.requireAuth(s.handleRetryActor))
	s.mux.HandleFunc("POST /v1/actors/{actor}/compact", s.requireAuth(s.handleCompactActor))
	s.mux.HandleFunc("GET /v1/actors/{actor}/compactions", s.requireAuth(s.handleListCompactions))
	s.mux.HandleFunc("GET /v1/actors/{actor}/tasks", s.requireAuth(s.handleListTasks))
	s.mux.HandleFunc("GET /v1/actors/{actor}/tasks/{task}", s.requireAuth(s.handleGetTask))
	s.mux.HandleFunc("POST /v1/actors/{actor}/tasks/{task}/stop", s.requireAuth(s.handleStopTask))

	// Server Settings
	s.mux.HandleFunc("GET /v1/settings/search", s.requireAuth(s.handleGetSearchSettings))
	s.mux.HandleFunc("PUT /v1/settings/search", s.requireAuth(s.handlePutSearchSettings))
	s.mux.HandleFunc("DELETE /v1/settings/search", s.requireAuth(s.handleDeleteSearchSettings))

	// Machines, Daemon WebSocket & Sandboxes
	s.mux.HandleFunc("GET /v1/sandbox-providers", s.requireAuth(s.handleListSandboxProviders))
	s.mux.HandleFunc("GET /v1/sandbox-providers/{provider}", s.requireAuth(s.handleGetSandboxProvider))
	s.mux.HandleFunc("GET /v1/sandbox-accounts", s.requireAuth(s.handleListSandboxAccounts))
	s.mux.HandleFunc("POST /v1/sandbox-accounts", s.requireAuth(s.handleCreateSandboxAccount))
	s.mux.HandleFunc("GET /v1/sandbox-accounts/{account}", s.requireAuth(s.handleGetSandboxAccount))
	s.mux.HandleFunc("PATCH /v1/sandbox-accounts/{account}", s.requireAuth(s.handleUpdateSandboxAccount))
	s.mux.HandleFunc("DELETE /v1/sandbox-accounts/{account}", s.requireAuth(s.handleDeleteSandboxAccount))
	s.mux.HandleFunc("GET /v1/sandbox-accounts/{account}/sandboxes", s.requireAuth(s.handleListAccountSandboxes))
	s.mux.HandleFunc("GET /v1/sandbox-accounts/{account}/templates", s.requireAuth(s.handleListSandboxTemplates))
	s.mux.HandleFunc("POST /v1/sandbox-accounts/{account}/templates", s.requireAuth(s.handleCreateSandboxTemplate))
	s.mux.HandleFunc("GET /v1/sandbox-accounts/{account}/templates/{template}", s.requireAuth(s.handleGetSandboxTemplate))
	s.mux.HandleFunc("DELETE /v1/sandbox-accounts/{account}/templates/{template}", s.requireAuth(s.handleDeleteSandboxTemplate))
	s.mux.HandleFunc("POST /v1/sandboxes", s.requireAuth(s.handleCreateSandbox))
	s.mux.HandleFunc("POST /v1/machines", s.requireAuth(s.handleCreateMachine))
	s.mux.HandleFunc("GET /v1/machines", s.requireAuth(s.handleListMachines))
	s.mux.HandleFunc("GET /v1/machines/{machine}", s.requireAuth(s.handleGetMachine))
	s.mux.HandleFunc("PATCH /v1/machines/{machine}", s.requireAuth(s.handleUpdateMachine))
	s.mux.HandleFunc("DELETE /v1/machines/{machine}", s.requireAuth(s.handleDeleteMachine))
	s.mux.HandleFunc("POST /v1/machines/{machine}/token", s.requireAuth(s.handleIssueMachineToken))
	s.mux.HandleFunc("POST /v1/machines/{machine}/enrol", s.handleEnrolMachine)
	s.mux.HandleFunc("GET /v1/machines/{machine}/connect", s.handleConnectMachine)
	s.mux.HandleFunc("POST /v1/machines/{machine}/start", s.requireAuth(s.handleStartMachine))
	s.mux.HandleFunc("POST /v1/machines/{machine}/stop", s.requireAuth(s.handleStopMachine))
	s.mux.HandleFunc("POST /v1/machines/{machine}/commands", s.requireAuth(s.handleRunMachineCommand))
	s.mux.HandleFunc("GET /v1/machines/{machine}/commands", s.requireAuth(s.handleListMachineCommands))
	s.mux.HandleFunc("GET /v1/machines/{machine}/commands/{command}", s.requireAuth(s.handleGetMachineCommand))
	s.mux.HandleFunc("POST /v1/machines/{machine}/commands/{command}/stop", s.requireAuth(s.handleStopMachineCommand))
	s.mux.HandleFunc("GET /v1/machines/{machine}/files", s.requireAuth(s.handleReadMachineFile))
	s.mux.HandleFunc("PUT /v1/machines/{machine}/files", s.requireAuth(s.handleWriteMachineFile))
	s.mux.HandleFunc("POST /v1/machines/upgrade", s.requireAuth(s.handleBulkUpgradeMachines))
	s.mux.HandleFunc("POST /v1/machines/{machine}/upgrade", s.requireAuth(s.handleUpgradeMachine))
	s.mux.HandleFunc("POST /v1/sandbox-accounts/{account}/templates/{template}/rebuild", s.requireAuth(s.handleRebuildSandboxTemplate))

	// Usage, Live Stats, Audit, Backups & Self-Updates
	s.mux.HandleFunc("GET /v1/usage", s.requireAuth(s.handleQueryUsage))
	s.mux.HandleFunc("GET /v1/usage/calls", s.requireAuth(s.handleListUsageCalls))
	s.mux.HandleFunc("GET /v1/actors/{actor}/usage", s.requireAuth(s.handleGetActorUsage))
	s.mux.HandleFunc("GET /v1/stats", s.requireAuth(s.handleGetStats))
	s.mux.HandleFunc("GET /v1/audit-events", s.requireAuth(s.handleListAuditEvents))
	s.mux.HandleFunc("GET /v1/backups", s.requireAuth(s.handleListBackups))
	s.mux.HandleFunc("POST /v1/backups", s.requireAuth(s.handleCreateBackup))
	s.mux.HandleFunc("GET /v1/backups/settings", s.requireAuth(s.handleGetBackupSettings))
	s.mux.HandleFunc("PUT /v1/backups/settings", s.requireAuth(s.handlePutBackupSettings))
	s.mux.HandleFunc("GET /v1/updates", s.requireAuth(s.handleGetUpdates))
	s.mux.HandleFunc("POST /v1/updates/request", s.requireAuth(s.handleRequestUpdate))
	s.mux.HandleFunc("DELETE /v1/updates/request", s.requireAuth(s.handleCancelUpdate))
	s.mux.HandleFunc("GET /install.sh", s.handleInstallScript)
	s.mux.HandleFunc("GET /downloads/machine/{os}/{arch}/acentric-machine", s.handleDownloadMachineBinary)
	s.mux.HandleFunc("GET /downloads/machine/{os}/{arch}/acentric-machine.sha256", s.handleDownloadMachineBinarySHA256)

	s.mux.HandleFunc("/", s.handleNotFound)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, protocol.HealthResponse{
		OK:      true,
		Version: protocol.Version,
		Channel: protocol.Channel,
	})
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, protocol.ErrNotFound, "route not found: "+r.Method+" "+r.URL.Path, nil)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeJSONLimit(w, r, dst, maxJSONBodyBytes)
}

func decodeJSONLimit(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, protocol.ErrTooLarge, "request body exceeds size limit", nil)
			return false
		}
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "request body is required", nil)
			return false
		}
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "invalid JSON body: "+err.Error(), nil)
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, protocol.ErrTooLarge, "request body exceeds size limit", nil)
			return false
		}
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "invalid JSON body: trailing data", nil)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code protocol.ErrorCode, message string, details map[string]any) {
	writeJSON(w, status, protocol.ErrorEnvelope{
		Error: protocol.ErrorBody{
			Code:      code,
			Message:   message,
			Details:   details,
			RequestID: requestIDOf(w),
		},
	})
}

func writeDomainError(w http.ResponseWriter, err error) {
	waitOf(w, err)
	switch {
	case errors.Is(err, kit.ErrRateLimited):
		writeError(w, http.StatusTooManyRequests, protocol.ErrRateLimited, err.Error(), nil)
	case errors.Is(err, kit.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, err.Error(), nil)
	case errors.Is(err, kit.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, protocol.ErrUnauthorized, err.Error(), nil)
	case errors.Is(err, kit.ErrForbidden):
		writeError(w, http.StatusForbidden, protocol.ErrForbidden, err.Error(), nil)
	case errors.Is(err, kit.ErrNotFound):
		writeError(w, http.StatusNotFound, protocol.ErrNotFound, err.Error(), nil)
	case errors.Is(err, kit.ErrConflict):
		writeError(w, http.StatusConflict, protocol.ErrConflict, err.Error(), nil)
	case errors.Is(err, kit.ErrNameTaken):
		writeError(w, http.StatusConflict, protocol.ErrNameTaken, err.Error(), nil)
	case errors.Is(err, kit.ErrProviderFailed):
		writeError(w, http.StatusUnprocessableEntity, protocol.ErrProviderFailed, err.Error(), nil)
	case errors.Is(err, kit.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, protocol.ErrUnavailable, err.Error(), nil)
	case errors.Is(err, kit.ErrUnsupportedProtocol):
		writeError(w, http.StatusBadRequest, protocol.ErrUnsupportedProtocol, err.Error(), nil)
	case errors.Is(err, kit.ErrInvalidAgent):
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidAgent, err.Error(), nil)
	case errors.Is(err, kit.ErrUnsupportedFeature):
		writeError(w, http.StatusBadRequest, protocol.ErrUnsupportedFeature, err.Error(), nil)
	case errors.Is(err, kit.ErrInvalidConfiguration):
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidConfiguration, err.Error(), nil)
	case errors.Is(err, kit.ErrActorBusy):
		writeError(w, http.StatusConflict, protocol.ErrActorBusy, err.Error(), nil)
	case errors.Is(err, kit.ErrActorArchived):
		writeError(w, http.StatusConflict, protocol.ErrActorArchived, err.Error(), nil)
	case errors.Is(err, kit.ErrUnknownInput):
		writeError(w, http.StatusBadRequest, protocol.ErrUnknownInput, err.Error(), nil)
	case errors.Is(err, kit.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidInput, err.Error(), nil)
	case errors.Is(err, kit.ErrMachineOffline):
		writeError(w, http.StatusConflict, protocol.ErrMachineOffline, err.Error(), nil)
	case errors.Is(err, kit.ErrMachineRefused):
		writeError(w, http.StatusForbidden, protocol.ErrMachineRefused, err.Error(), nil)
	case errors.Is(err, kit.ErrSandboxProviderError):
		writeError(w, http.StatusBadGateway, protocol.ErrSandboxProviderError, err.Error(), nil)
	case errors.Is(err, kit.ErrTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, protocol.ErrTooLarge, err.Error(), nil)
	default:
		failedOf(w, err)
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "internal server error", nil)
	}
}
