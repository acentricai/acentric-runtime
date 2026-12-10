package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// AuthService is the narrow authentication contract consumed by the HTTP server.
type AuthService interface {
	Setup(ctx context.Context, req protocol.SetupRequest) (protocol.AuthResponse, string, error)
	SignIn(ctx context.Context, req protocol.SignInRequest) (protocol.AuthResponse, string, error)
	AuthenticateSession(ctx context.Context, rawToken string) (protocol.Principal, error)
	AuthenticateBearer(ctx context.Context, rawToken string) (protocol.Principal, error)
	SignOut(ctx context.Context, p protocol.Principal) error
	ChangePassword(ctx context.Context, p protocol.Principal, req protocol.ChangePasswordRequest) error
	ListSessions(ctx context.Context, p protocol.Principal) ([]protocol.Session, error)
	DeleteSession(ctx context.Context, p protocol.Principal, sessionID string) error
	CreateAPIKey(ctx context.Context, p protocol.Principal, req protocol.CreateKeyRequest) (protocol.CreateKeyResponse, error)
	ListAPIKeys(ctx context.Context, p protocol.Principal, limit int, cursor string) (protocol.KeyListResponse, error)
	GetAPIKey(ctx context.Context, p protocol.Principal, id string) (protocol.APIKey, error)
	DeleteAPIKey(ctx context.Context, p protocol.Principal, id string) error
}

const (
	sessionCookieName = "acentric_session"
	sessionCookieAge  = int((30 * 24 * time.Hour) / time.Second)
)

type authedHandler func(w http.ResponseWriter, r *http.Request, principal protocol.Principal)

func (s *Server) requireAuth(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.deps.Auth == nil {
			writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "auth service unavailable", nil)
			return
		}

		if authHeader := strings.TrimSpace(r.Header.Get("Authorization")); authHeader != "" {
			scheme, token, ok := strings.Cut(authHeader, " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
				writeError(w, http.StatusUnauthorized, protocol.ErrUnauthorized, "invalid Authorization header", nil)
				return
			}
			p, err := s.deps.Auth.AuthenticateBearer(r.Context(), strings.TrimSpace(token))
			if err != nil {
				writeDomainError(w, err)
				return
			}
			whose(w, p)
			next(w, r, p)
			return
		}

		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || cookie.Value == "" {
			writeError(w, http.StatusUnauthorized, protocol.ErrUnauthorized, "authentication required", nil)
			return
		}
		if !s.allowCookieOrigin(r) {
			writeError(w, http.StatusForbidden, protocol.ErrForbidden, "cross-origin cookie mutation rejected", nil)
			return
		}
		p, err := s.deps.Auth.AuthenticateSession(r.Context(), cookie.Value)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		whose(w, p)
		next(w, r, p)
	}
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if s.deps.Auth == nil {
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "auth service unavailable", nil)
		return
	}
	var req protocol.SetupRequest
	if !decodeJSONLimit(w, r, &req, maxAuthBodyBytes) {
		return
	}
	res, rawToken, err := s.deps.Auth.Setup(r.Context(), req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	s.setSessionCookie(w, r, rawToken)
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleSignIn(w http.ResponseWriter, r *http.Request) {
	if s.deps.Auth == nil {
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "auth service unavailable", nil)
		return
	}
	var req protocol.SignInRequest
	if !decodeJSONLimit(w, r, &req, maxAuthBodyBytes) {
		return
	}
	res, rawToken, err := s.deps.Auth.SignIn(r.Context(), req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	s.setSessionCookie(w, r, rawToken)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSignOut(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Auth.SignOut(r.Context(), p); err != nil {
		writeDomainError(w, err)
		return
	}
	s.clearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, _ *http.Request, p protocol.Principal) {
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.ChangePasswordRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.deps.Auth.ChangePassword(r.Context(), p, req); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	items, err := s.deps.Auth.ListSessions(r.Context(), p)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, protocol.SessionListResponse{Items: items})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	sessionID := r.PathValue("session")
	if err := s.deps.Auth.DeleteSession(r.Context(), p, sessionID); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.CreateKeyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Auth.CreateAPIKey(r.Context(), p, req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	limit := 50
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "limit must be a positive integer", nil)
			return
		}
		limit = n
	}
	cursor := r.URL.Query().Get("cursor")
	res, err := s.deps.Auth.ListAPIKeys(r.Context(), p, limit, cursor)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetKey(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	keyID := r.PathValue("key")
	key, err := s.deps.Auth.GetAPIKey(r.Context(), p, keyID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, key)
}

func (s *Server) handleDeleteKey(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	keyID := r.PathValue("key")
	if err := s.deps.Auth.DeleteAPIKey(r.Context(), p, keyID); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isHTTPS(r),
		MaxAge:   sessionCookieAge,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isHTTPS(r),
		MaxAge:   -1,
	})
}

func (s *Server) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.deps.PublicURL)), "https://") {
		return true
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(proto, "https")
}

// allowCookieOrigin rejects cross-origin browser mutations (e.g. sibling subdomains or localhost
// ports where SameSite=Lax still attaches cookies) when an Origin header is present.
func (s *Server) allowCookieOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	origin := strings.TrimRight(strings.TrimSpace(r.Header.Get("Origin")), "/")
	if origin == "" {
		return true
	}
	expected := s.serverOf(r)
	if expected == "" {
		return false
	}
	return strings.EqualFold(origin, expected)
}
