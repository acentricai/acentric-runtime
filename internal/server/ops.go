package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// OpsService is the narrow usage, stats, audit, self-update, and binary download contract consumed by the HTTP server.
type OpsService interface {
	QueryUsage(ctx context.Context, p protocol.Principal, f kit.UsageFilter, by, split, tz string) (protocol.UsageReport, error)
	ListUsageCalls(ctx context.Context, p protocol.Principal, f kit.UsageFilter, limit int, cursor string) (protocol.UsageCallListResponse, error)
	GetActorUsage(ctx context.Context, p protocol.Principal, actorID string) (protocol.UsageReport, error)
	GetStats(ctx context.Context, p protocol.Principal) (protocol.EngineStats, error)
	ListAuditEvents(ctx context.Context, p protocol.Principal, action, resource string, limit int, cursor string) (protocol.AuditEventListResponse, error)
	GetUpdates(ctx context.Context, p protocol.Principal, refresh bool) (protocol.UpdatesResponse, error)
	RequestUpdate(ctx context.Context, p protocol.Principal, req protocol.RequestUpdateBody) (protocol.UpdatesResponse, error)
	CancelUpdate(ctx context.Context, p protocol.Principal) (protocol.UpdatesResponse, error)
	GetMachineBinary(goos, goarch string) ([]byte, string, error)
}

// --- Usage & Live Stats ---

func parseUsageFilter(w http.ResponseWriter, r *http.Request) (kit.UsageFilter, bool) {
	q := r.URL.Query()
	var f kit.UsageFilter
	if raw := strings.TrimSpace(q.Get("from")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "invalid from timestamp", nil)
			return f, false
		}
		f.FromMs = &v
	}
	if raw := strings.TrimSpace(q.Get("to")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "invalid to timestamp", nil)
			return f, false
		}
		f.ToMs = &v
	}
	if raw := strings.TrimSpace(q.Get("failed")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "invalid failed boolean", nil)
			return f, false
		}
		f.Failed = &v
	}
	f.Agent = strings.TrimSpace(q.Get("agent"))
	f.Actor = strings.TrimSpace(q.Get("actor"))
	f.Root = strings.TrimSpace(q.Get("root"))
	f.Account = strings.TrimSpace(q.Get("account"))
	f.Provider = strings.TrimSpace(q.Get("provider"))
	f.Model = strings.TrimSpace(q.Get("model"))
	f.Kind = strings.TrimSpace(q.Get("kind"))
	return f, true
}

func (s *Server) handleQueryUsage(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	f, ok := parseUsageFilter(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	res, err := s.deps.Ops.QueryUsage(r.Context(), p, f, q.Get("by"), q.Get("split"), q.Get("tz"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListUsageCalls(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	f, ok := parseUsageFilter(w, r)
	if !ok {
		return
	}
	limit, ok := parseLimit(w, r)
	if !ok {
		return
	}
	res, err := s.deps.Ops.ListUsageCalls(r.Context(), p, f, limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetActorUsage(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Ops.GetActorUsage(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetStats(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Ops.GetStats(r.Context(), p)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Audit Log ---

func (s *Server) handleListAuditEvents(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	limit, ok := parseLimit(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	res, err := s.deps.Ops.ListAuditEvents(r.Context(), p, q.Get("action"), q.Get("resource"), limit, q.Get("cursor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Backups ([SRV-019], [SRV-020]) ---

// Backups is the server's own backups.
type Backups interface {
	// List is where they stand: nil while they are off.
	List(ctx context.Context) (*protocol.Backups, error)
	// Take takes one now, by by: nil while they are off.
	Take(ctx context.Context, by protocol.Principal) (*protocol.Backup, error)
	Settings() protocol.BackupSettings
	Configure(ctx context.Context, req protocol.SetBackupSettingsRequest, by protocol.Principal) (protocol.BackupSettings, error)
}

// noBackups is what a server that takes none answers with.
func (s *Server) noBackups(w http.ResponseWriter) {
	message := "This server takes no backups of its own: they are off, in its settings or as set through the API"
	if s.deps.Backups == nil {
		message = "This server keeps its database in Postgres, which is backed up with Postgres's own tools: it takes no backups of its own"
	}
	writeError(w, http.StatusServiceUnavailable, protocol.ErrUnavailable, message, nil)
}

// backupsFor is the server's backups, for one who may manage them: false, answered, otherwise.
func (s *Server) backupsFor(w http.ResponseWriter, p protocol.Principal) (Backups, bool) {
	if !p.CanEngine(protocol.PermOpsManage) {
		writeError(w, http.StatusForbidden, protocol.ErrForbidden, "backups need the ops:manage permission", nil)
		return nil, false
	}
	if s.deps.Backups == nil {
		s.noBackups(w)
		return nil, false
	}
	return s.deps.Backups, true
}

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	b, ok := s.backupsFor(w, p)
	if !ok {
		return
	}
	res, err := b.List(r.Context())
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if res == nil {
		s.noBackups(w)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCreateBackup(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	b, ok := s.backupsFor(w, p)
	if !ok {
		return
	}
	res, err := b.Take(r.Context(), p)
	if err != nil {
		writeDomainError(w, fmt.Errorf("%w: the backup failed: %v", kit.ErrUnavailable, err))
		return
	}
	if res == nil {
		s.noBackups(w)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleGetBackupSettings(w http.ResponseWriter, _ *http.Request, p protocol.Principal) {
	b, ok := s.backupsFor(w, p)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, b.Settings())
}

func (s *Server) handlePutBackupSettings(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	b, ok := s.backupsFor(w, p)
	if !ok {
		return
	}
	var req protocol.SetBackupSettingsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := b.Configure(r.Context(), req, p)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Self-Updates & Bundled Machine Downloads ---

func (s *Server) handleGetUpdates(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	refresh := r.URL.Query().Get("refresh") == "true"
	res, err := s.deps.Ops.GetUpdates(r.Context(), p, refresh)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRequestUpdate(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.RequestUpdateBody
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Ops.RequestUpdate(r.Context(), p, req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCancelUpdate(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Ops.CancelUpdate(r.Context(), p)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleInstallScript hands out the script that installs the machine program from this engine,
// with the engine's address written in (machines/daemon.md).
func (s *Server) handleInstallScript(w http.ResponseWriter, r *http.Request) {
	if s.deps.InstallScript == nil {
		writeError(w, http.StatusNotFound, protocol.ErrNotFound, "this engine hands out no install script", nil)
		return
	}
	text, ok := s.deps.InstallScript(s.serverOf(r))
	if !ok {
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "the server's address is not one the install script can carry", nil)
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if s.deps.PublicURL == "" {
		w.Header().Set("Vary", "Host, X-Forwarded-Proto")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(text))
}

// serverOf is where this engine is reached, as a request to it says: its public address when it
// has one. Behind a proxy that ends HTTPS, the request came in over HTTPS.
func (s *Server) serverOf(r *http.Request) string {
	if s.deps.PublicURL != "" {
		return strings.TrimRight(s.deps.PublicURL, "/")
	}
	if r.Host == "" {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])); proto == "http" || proto == "https" {
		scheme = proto
	}
	return scheme + "://" + r.Host
}

func (s *Server) handleDownloadMachineBinary(w http.ResponseWriter, r *http.Request) {
	if s.deps.Ops == nil {
		writeError(w, http.StatusNotFound, protocol.ErrNotFound, "downloads unavailable", nil)
		return
	}
	data, shaHex, err := s.deps.Ops.GetMachineBinary(r.PathValue("os"), r.PathValue("arch"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("X-Content-SHA256", shaHex)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleDownloadMachineBinarySHA256(w http.ResponseWriter, r *http.Request) {
	if s.deps.Ops == nil {
		writeError(w, http.StatusNotFound, protocol.ErrNotFound, "downloads unavailable", nil)
		return
	}
	_, shaHex, err := s.deps.Ops.GetMachineBinary(r.PathValue("os"), r.PathValue("arch"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(shaHex + "  acentric-machine\n"))
}

// --- Machine Daemon Upgrades & Sandbox Template Rebuild ---

func (s *Server) handleUpgradeMachine(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.UpgradeMachine(r.Context(), p, r.PathValue("machine"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBulkUpgradeMachines(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.BulkUpgradeMachines(r.Context(), p)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRebuildSandboxTemplate(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.RebuildSandboxTemplate(r.Context(), p, r.PathValue("account"), r.PathValue("template"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}
