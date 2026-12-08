package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// MachineConnector upgrades and serves outbound acentric-machine WebSocket connections.
// Defined as an interface in internal/server so server never imports internal/machine directly.
type MachineConnector interface {
	HandleConnect(w http.ResponseWriter, r *http.Request, machineID string)
}

// --- Sandbox Providers ---

func (s *Server) handleListSandboxProviders(w http.ResponseWriter, _ *http.Request, _ protocol.Principal) {
	if s.deps.Machines == nil {
		writeJSON(w, http.StatusOK, protocol.SandboxProviderListResponse{Items: []protocol.SandboxProvider{}})
		return
	}
	writeJSON(w, http.StatusOK, protocol.SandboxProviderListResponse{
		Items: s.deps.Machines.ListSandboxProviders(),
	})
}

func (s *Server) handleGetSandboxProvider(w http.ResponseWriter, r *http.Request, _ protocol.Principal) {
	if s.deps.Machines == nil {
		writeError(w, http.StatusNotFound, protocol.ErrNotFound, "sandbox provider not found", nil)
		return
	}
	spec, err := s.deps.Machines.GetSandboxProvider(r.PathValue("provider"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, spec)
}

// --- Sandbox Accounts ---

func (s *Server) handleListSandboxAccounts(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.ListSandboxAccounts(r.Context(), p, r.URL.Query().Get("provider"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCreateSandboxAccount(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.CreateSandboxAccountRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Machines.CreateSandboxAccount(r.Context(), p, req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleGetSandboxAccount(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.GetSandboxAccount(r.Context(), p, r.PathValue("account"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListAccountSandboxes(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.ListAccountSandboxes(r.Context(), p, r.PathValue("account"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpdateSandboxAccount(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.UpdateSandboxAccountRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Machines.UpdateSandboxAccount(r.Context(), p, r.PathValue("account"), req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteSandboxAccount(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Machines.DeleteSandboxAccount(r.Context(), p, r.PathValue("account")); err != nil {
		writeCoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Sandbox Templates ---

func (s *Server) handleListSandboxTemplates(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.ListSandboxTemplates(r.Context(), p, r.PathValue("account"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCreateSandboxTemplate(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.CreateSandboxTemplateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Machines.CreateSandboxTemplate(r.Context(), p, r.PathValue("account"), req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

func (s *Server) handleGetSandboxTemplate(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.GetSandboxTemplate(r.Context(), p, r.PathValue("account"), r.PathValue("template"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteSandboxTemplate(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Machines.DeleteSandboxTemplate(r.Context(), p, r.PathValue("account"), r.PathValue("template")); err != nil {
		writeCoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Sandboxes ---

func (s *Server) handleCreateSandbox(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.CreateSandboxRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Machines.CreateSandbox(r.Context(), p, req, s.serverOf(r))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

// --- Machines (Connected & Sandbox Unified) ---

func (s *Server) handleCreateMachine(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.CreateMachineRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Machines.CreateMachine(r.Context(), p, req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleListMachines(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	q := r.URL.Query()
	res, err := s.deps.Machines.ListMachines(r.Context(), p, core.MachineFilter{
		Name:    q.Get("name"),
		Kind:    q.Get("kind"),
		Account: q.Get("account"),
		Agents:  idList(q.Get("agent")),
		Actors:  idList(q.Get("actor")),
	})
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetMachine(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.GetMachine(r.Context(), p, r.PathValue("machine"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpdateMachine(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.UpdateMachineRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Machines.UpdateMachine(r.Context(), p, r.PathValue("machine"), req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteMachine(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	force := r.URL.Query().Get("force") == "true"
	if err := s.deps.Machines.DeleteMachine(r.Context(), p, r.PathValue("machine"), force); err != nil {
		writeCoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleIssueMachineToken(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.IssueToken(r.Context(), p, r.PathValue("machine"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleEnrolMachine is intentionally unauthenticated; security is enforced via the one-time enrollment token.
func (s *Server) handleEnrolMachine(w http.ResponseWriter, r *http.Request) {
	var req protocol.EnrolMachineRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Machines.Enrol(r.Context(), r.PathValue("machine"), req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleConnectMachine upgrades outbound daemon WebSockets; security is enforced via Ed25519 challenge-response.
func (s *Server) handleConnectMachine(w http.ResponseWriter, r *http.Request) {
	if s.deps.MachineWS == nil {
		writeError(w, http.StatusServiceUnavailable, protocol.ErrUnavailable, "machine websocket hub unavailable", nil)
		return
	}
	s.deps.MachineWS.HandleConnect(w, r, r.PathValue("machine"))
}

func (s *Server) handleStartMachine(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.StartSandboxRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "invalid JSON body: "+err.Error(), nil)
		return
	}
	res, err := s.deps.Machines.StartSandbox(r.Context(), p, r.PathValue("machine"), req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStopMachine(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.StopSandbox(r.Context(), p, r.PathValue("machine"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Direct Machine Commands ---

func (s *Server) handleRunMachineCommand(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.RunMachineCommandRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Machines.RunDirectCommand(r.Context(), p, r.PathValue("machine"), req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListMachineCommands(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	limit, ok := parseLimit(w, r)
	if !ok {
		return
	}
	res, err := s.deps.Machines.ListDirectCommands(r.Context(), p, r.PathValue("machine"), limit)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetMachineCommand(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	wait := 0
	if raw := r.URL.Query().Get("wait"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "wait is a number of seconds", nil)
			return
		}
		wait = n
	}
	res, err := s.deps.Machines.GetDirectCommand(r.Context(), p, r.PathValue("machine"), r.PathValue("command"), wait)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStopMachineCommand(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Machines.StopDirectCommand(r.Context(), p, r.PathValue("machine"), r.PathValue("command"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Direct Machine Chunked Files ---

func (s *Server) handleReadMachineFile(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	q := r.URL.Query()
	path := q.Get("path")
	from, _ := strconv.ParseInt(q.Get("from"), 10, 64)
	maxBytes, _ := strconv.ParseInt(q.Get("max"), 10, 64)

	data, totalSize, err := s.deps.Machines.ReadMachineFile(r.Context(), p, r.PathValue("machine"), path, from, maxBytes)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("x-file-size", strconv.FormatInt(totalSize, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleWriteMachineFile(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	q := r.URL.Query()
	path := q.Get("path")
	from, _ := strconv.ParseInt(q.Get("from"), 10, 64)

	limited := io.LimitReader(r.Body, protocol.BundleFilePartBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "failed reading body: "+err.Error(), nil)
		return
	}
	if len(data) > protocol.BundleFilePartBytes {
		writeError(w, http.StatusRequestEntityTooLarge, protocol.ErrTooLarge, "file chunk exceeds 8 MiB limit", nil)
		return
	}

	res, err := s.deps.Machines.WriteMachineFile(r.Context(), p, r.PathValue("machine"), path, from, data)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// idList is a list given as one value, separated by commas: none when it is empty.
func idList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
