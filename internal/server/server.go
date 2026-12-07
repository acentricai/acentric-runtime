package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

const maxJSONBodyBytes = 1 << 20 // 1 MiB

// Deps supplies core services to the HTTP server without coupling server to concrete adapters.
type Deps struct {
	Auth *core.AuthService
}

// Server exposes Acentric's /v1 HTTP and WebSocket API.
type Server struct {
	deps Deps
	mux  *http.ServeMux
}

// New constructs a Server with all registered /v1 routes.
func New(deps Deps) *Server {
	s := &Server{
		deps: deps,
		mux:  http.NewServeMux(),
	}
	s.routes()
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /v1/health", s.handleHealth)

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
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "request body is required", nil)
			return false
		}
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "invalid JSON body: "+err.Error(), nil)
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
			Code:    code,
			Message: message,
			Details: details,
		},
	})
}

func writeCoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, core.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, err.Error(), nil)
	case errors.Is(err, core.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, protocol.ErrUnauthorized, err.Error(), nil)
	case errors.Is(err, core.ErrForbidden):
		writeError(w, http.StatusForbidden, protocol.ErrForbidden, err.Error(), nil)
	case errors.Is(err, core.ErrNotFound):
		writeError(w, http.StatusNotFound, protocol.ErrNotFound, err.Error(), nil)
	case errors.Is(err, core.ErrConflict):
		writeError(w, http.StatusConflict, protocol.ErrConflict, err.Error(), nil)
	default:
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "internal server error", nil)
	}
}
