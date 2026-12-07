package server

import (
	"net/http"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func (s *Server) handleInterruptActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	actor, err := s.deps.Harness.Interrupt(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, actor)
}

func (s *Server) handleAbortActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Harness.Abort(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRetryActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	actor, err := s.deps.Harness.Retry(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, actor)
}

func (s *Server) handleCompactActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Harness.Compact(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListCompactions(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Harness.ListCompactions(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	runningOnly := r.URL.Query().Get("running") == "true"
	res, err := s.deps.Harness.ListTasks(r.Context(), p, r.PathValue("actor"), runningOnly)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Harness.GetTask(r.Context(), p, r.PathValue("actor"), r.PathValue("task"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStopTask(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Harness.StopTask(r.Context(), p, r.PathValue("actor"), r.PathValue("task"))
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetSearchSettings(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Settings.GetSearchSettings(r.Context(), p)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePutSearchSettings(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.UpdateSearchSettingsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Settings.UpdateSearchSettings(r.Context(), p, req)
	if err != nil {
		writeCoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteSearchSettings(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Settings.DeleteSearchSettings(r.Context(), p); err != nil {
		writeCoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
