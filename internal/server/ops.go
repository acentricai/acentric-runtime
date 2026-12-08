package server

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// --- Usage & Live Stats ---

func parseUsageFilter(w http.ResponseWriter, r *http.Request) (core.UsageFilter, bool) {
	q := r.URL.Query()
	var f core.UsageFilter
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
		writeCoreError(w, err)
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
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetActorUsage(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Ops.GetActorUsage(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetStats(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Ops.GetStats(r.Context(), p)
	if err != nil {
		writeCoreError(w, err)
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
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Backups ---

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Ops.ListBackups(r.Context(), p)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCreateBackup(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Ops.TriggerBackup(r.Context(), p)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleGetBackupSettings(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Ops.GetBackupSettings(r.Context(), p)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePutBackupSettings(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.UpdateBackupSettingsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Ops.UpdateBackupSettings(r.Context(), p, req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Self-Updates & Bundled Machine Downloads ---

func (s *Server) handleGetUpdates(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	refresh := r.URL.Query().Get("refresh") == "true"
	res, err := s.deps.Ops.GetUpdates(r.Context(), p, refresh)
	if err != nil {
		writeCoreError(w, err)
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
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCancelUpdate(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Ops.CancelUpdate(r.Context(), p)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleInstallScript hands out the script that installs the machine program from this engine,
// with the engine's address written in ([MACH-020]).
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
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(text))
}

// serverOf is where this engine is reached, as a request to it says: its public address when it
// has one. Behind a proxy that ends HTTPS, the request came in over HTTPS.
func (s *Server) serverOf(r *http.Request) string {
	if s.deps.PublicURL != "" {
		return strings.TrimRight(s.deps.PublicURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); proto == "http" || proto == "https" {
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
		writeCoreError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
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
		writeCoreError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(shaHex + "  acentric-machine\n"))
}

// --- Machine Daemon Upgrades & Sandbox Template Rebuild ---

func (s *Server) handleUpgradeMachine(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.UpgradeMachine(r.Context(), p, r.PathValue("machine"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBulkUpgradeMachines(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.BulkUpgradeMachines(r.Context(), p)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRebuildSandboxTemplate(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.RebuildSandboxTemplate(r.Context(), p, r.PathValue("account"), r.PathValue("template"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}
