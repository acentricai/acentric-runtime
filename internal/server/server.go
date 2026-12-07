package server

import (
	"encoding/json"
	"net/http"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// Server exposes Acentric's /v1 HTTP and WebSocket API.
type Server struct {
	mux *http.ServeMux
}

// New constructs a Server with all registered /v1 routes.
func New() *Server {
	s := &Server{mux: http.NewServeMux()}
	s.routes()
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /v1/health", s.handleHealth)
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
