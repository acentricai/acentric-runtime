package server

import (
	"context"
	"net/http"
	"strconv"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// AccountService is the narrow provider & account management contract consumed by the HTTP server.
type AccountService interface {
	ListProviders() []protocol.Provider
	GetProvider(id string) (protocol.Provider, error)
	CreateAccount(ctx context.Context, principal protocol.Principal, req protocol.CreateAccountRequest) (protocol.Account, error)
	GetAccount(ctx context.Context, principal protocol.Principal, id string) (protocol.Account, error)
	ListAccounts(ctx context.Context, principal protocol.Principal, provider string, limit int, cursor string) (protocol.AccountListResponse, error)
	UpdateAccount(ctx context.Context, principal protocol.Principal, id string, req protocol.UpdateAccountRequest) (protocol.Account, error)
	DeleteAccount(ctx context.Context, principal protocol.Principal, id string) error
	StartSignIn(ctx context.Context, principal protocol.Principal, req protocol.StartSignInRequest) (protocol.SignIn, error)
	GetSignIn(ctx context.Context, principal protocol.Principal, id string) (protocol.SignIn, error)
	CompleteSignIn(ctx context.Context, principal protocol.Principal, id string, req protocol.CompleteSignInRequest) (protocol.Account, error)
	CancelSignIn(ctx context.Context, principal protocol.Principal, id string) error
}

func (s *Server) handleListProviders(w http.ResponseWriter, _ *http.Request, _ protocol.Principal) {
	if s.deps.Accounts == nil {
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "provider service unavailable", nil)
		return
	}
	writeJSON(w, http.StatusOK, protocol.ProviderListResponse{
		Items: s.deps.Accounts.ListProviders(),
	})
}

func (s *Server) handleGetProvider(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if s.deps.Accounts == nil {
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "provider service unavailable", nil)
		return
	}
	prov, err := s.deps.Accounts.GetProvider(r.PathValue("provider"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if q := r.URL.Query(); q.Has("account") {
		w.Header().Set("Cache-Control", "private, no-store")
		prov.Models, err = s.deps.Harness.AccountModels(r.Context(), p, prov.ID, q.Get("account"))
		if err != nil {
			writeDomainError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, prov)
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.CreateAccountRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	acc, err := s.deps.Accounts.CreateAccount(r.Context(), p, req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, acc)
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	limit := 50
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "limit must be a positive integer", nil)
			return
		}
		limit = n
	}
	res, err := s.deps.Accounts.ListAccounts(
		r.Context(),
		p,
		r.URL.Query().Get("provider"),
		limit,
		r.URL.Query().Get("cursor"),
	)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetAccount(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	acc, err := s.deps.Accounts.GetAccount(r.Context(), p, r.PathValue("account"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, acc)
}

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.UpdateAccountRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	acc, err := s.deps.Accounts.UpdateAccount(r.Context(), p, r.PathValue("account"), req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, acc)
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Accounts.DeleteAccount(r.Context(), p, r.PathValue("account")); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStartSignIn(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.StartSignInRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	si, err := s.deps.Accounts.StartSignIn(r.Context(), p, req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, si)
}

func (s *Server) handleGetSignIn(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	si, err := s.deps.Accounts.GetSignIn(r.Context(), p, r.PathValue("signIn"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, si)
}

func (s *Server) handleCompleteSignIn(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.CompleteSignInRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	acc, err := s.deps.Accounts.CompleteSignIn(r.Context(), p, r.PathValue("signIn"), req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, acc)
}

func (s *Server) handleCancelSignIn(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Accounts.CancelSignIn(r.Context(), p, r.PathValue("signIn")); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
