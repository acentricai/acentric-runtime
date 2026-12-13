package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// AgentService is the narrow agent & deployment contract consumed by the HTTP server.
type AgentService interface {
	Deploy(ctx context.Context, p protocol.Principal, req protocol.DeployRequest) (protocol.DeployResponse, error)
	ListAgents(ctx context.Context, p protocol.Principal, nameFilter string, limit int, cursor string) (protocol.AgentListResponse, error)
	GetAgent(ctx context.Context, p protocol.Principal, idOrName string) (protocol.Agent, error)
	SetActiveVersion(ctx context.Context, p protocol.Principal, idOrName string, version int) (protocol.Agent, error)
	DeleteAgent(ctx context.Context, p protocol.Principal, idOrName string, force bool) error
	ListDeployments(ctx context.Context, p protocol.Principal, idOrName string, limit int, cursor string) (protocol.DeploymentListResponse, error)
	GetDeployment(ctx context.Context, p protocol.Principal, idOrName, deployID string) (protocol.Deployment, error)
	GetDeploymentCode(ctx context.Context, p protocol.Principal, idOrName, deployID string) (string, error)
	ListSecrets(ctx context.Context, p protocol.Principal, idOrName string) (protocol.SecretListResponse, error)
	SetSecret(ctx context.Context, p protocol.Principal, idOrName, name, value string) error
	DeleteSecret(ctx context.Context, p protocol.Principal, idOrName, name string) error
}

// ActorService is the narrow actor lifecycle & interaction contract consumed by the HTTP server.
type ActorService interface {
	CreateActor(ctx context.Context, p protocol.Principal, agentIDOrName string, req protocol.CreateActorRequest) (protocol.CreateActorResponse, error)
	ListActors(ctx context.Context, p protocol.Principal, filter engine.ActorListFilter, limit int, cursor string) (protocol.ActorListResponse, error)
	GetActor(ctx context.Context, p protocol.Principal, id string) (protocol.Actor, error)
	UpdateActor(ctx context.Context, p protocol.Principal, id string, req protocol.UpdateActorRequest) (protocol.Actor, error)
	DeleteActor(ctx context.Context, p protocol.Principal, id string, force bool) error
	ArchiveActor(ctx context.Context, p protocol.Principal, id string) (protocol.Actor, error)
	UnarchiveActor(ctx context.Context, p protocol.Principal, id string) (protocol.Actor, error)
	ListActorSecrets(ctx context.Context, p protocol.Principal, id string) (protocol.SecretListResponse, error)
	SetActorSecret(ctx context.Context, p protocol.Principal, id, name, value string) error
	DeleteActorSecret(ctx context.Context, p protocol.Principal, id, name string) error
	ListActorMCPs(ctx context.Context, p protocol.Principal, id string) (protocol.ActorMCPListResponse, error)
	UpsertActorMCP(ctx context.Context, p protocol.Principal, id, name string, req protocol.UpsertMCPRequest) (protocol.ActorMCP, error)
	DeleteActorMCP(ctx context.Context, p protocol.Principal, id, name string) error
	SetActorEnv(ctx context.Context, p protocol.Principal, id, name, value string) error
	DeleteActorEnv(ctx context.Context, p protocol.Principal, id, name string) error
	SendInput(ctx context.Context, p protocol.Principal, id string, req protocol.SendInputRequest) (protocol.SendInputResponse, error)
	ListInputs(ctx context.Context, p protocol.Principal, id string, pendingOnly bool, limit int, cursor string) (protocol.InputListResponse, error)
	ListMessages(ctx context.Context, p protocol.Principal, id string, afterSeq, beforeSeq int64, asc bool, limit int) (protocol.MessageListResponse, error)
	SubscribeEvents(ctx context.Context, p protocol.Principal, id string, afterSeq int64) ([]protocol.ActorEvent, <-chan []byte, func(), error)
	ListStore(ctx context.Context, p protocol.Principal, id, keyFilter string) (protocol.StoreListResponse, error)
	ListSubagents(ctx context.Context, p protocol.Principal, id string) (protocol.ActorListResponse, error)
	GetActorBlob(ctx context.Context, p protocol.Principal, id, digest string) ([]byte, string, error)
}

// --- Deployments, Agents & Agent Secrets ---

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.DeployRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Agents.Deploy(r.Context(), p, req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	status := http.StatusCreated
	if !res.Created {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	limit, ok := parseLimit(w, r)
	if !ok {
		return
	}
	res, err := s.deps.Agents.ListAgents(r.Context(), p, r.URL.Query().Get("name"), limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetAgent(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	ag, err := s.deps.Agents.GetAgent(r.Context(), p, r.PathValue("agent"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ag)
}

func (s *Server) handleUpdateAgent(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.UpdateAgentRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ag, err := s.deps.Agents.SetActiveVersion(r.Context(), p, r.PathValue("agent"), req.ActiveVersion)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ag)
}

func (s *Server) handleDeleteAgent(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	force := r.URL.Query().Get("force") == "true"
	if err := s.deps.Agents.DeleteAgent(r.Context(), p, r.PathValue("agent"), force); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListDeployments(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	limit, ok := parseLimit(w, r)
	if !ok {
		return
	}
	res, err := s.deps.Agents.ListDeployments(r.Context(), p, r.PathValue("agent"), limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetDeployment(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	dep, err := s.deps.Agents.GetDeployment(r.Context(), p, r.PathValue("agent"), r.PathValue("deployment"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dep)
}

func (s *Server) handleGetDeploymentCode(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	code, err := s.deps.Agents.GetDeploymentCode(r.Context(), p, r.PathValue("agent"), r.PathValue("deployment"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, protocol.DeploymentCodeResponse{Code: code})
}

func (s *Server) handleListAgentSecrets(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Agents.ListSecrets(r.Context(), p, r.PathValue("agent"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSetAgentSecret(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.SetSecretRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.deps.Agents.SetSecret(r.Context(), p, r.PathValue("agent"), r.PathValue("name"), req.Value); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteAgentSecret(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Agents.DeleteSecret(r.Context(), p, r.PathValue("agent"), r.PathValue("name")); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Actors, Sealed Sub-Resources & Lifecycle ---

func (s *Server) handleCreateActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.CreateActorRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.deps.Actors.CreateActor(r.Context(), p, r.PathValue("agent"), req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	status := http.StatusCreated
	if !res.Created {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (s *Server) handleListActors(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	limit, ok := parseLimit(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	res, err := s.deps.Actors.ListActors(r.Context(), p, engine.ActorListFilter{
		AgentID:    q.Get("agent"),
		Provider:   q.Get("provider"),
		Status:     q.Get("status"),
		Name:       q.Get("name"),
		ExternalID: q.Get("externalId"),
		ParentID:   q.Get("parent"),
	}, limit, q.Get("cursor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	actor, err := s.deps.Actors.GetActor(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, actor)
}

func (s *Server) handleUpdateActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.UpdateActorRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	actor, err := s.deps.Actors.UpdateActor(r.Context(), p, r.PathValue("actor"), req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, actor)
}

func (s *Server) handleDeleteActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	force := r.URL.Query().Get("force") == "true"
	if err := s.deps.Actors.DeleteActor(r.Context(), p, r.PathValue("actor"), force); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleArchiveActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	actor, err := s.deps.Actors.ArchiveActor(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, actor)
}

func (s *Server) handleUnarchiveActor(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	actor, err := s.deps.Actors.UnarchiveActor(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, actor)
}

func (s *Server) handleListActorSecrets(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Actors.ListActorSecrets(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSetActorSecret(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.SetSecretRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.deps.Actors.SetActorSecret(r.Context(), p, r.PathValue("actor"), r.PathValue("name"), req.Value); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteActorSecret(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Actors.DeleteActorSecret(r.Context(), p, r.PathValue("actor"), r.PathValue("name")); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListActorMCPs(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Actors.ListActorMCPs(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUpsertActorMCP(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.UpsertMCPRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	mcp, err := s.deps.Actors.UpsertActorMCP(r.Context(), p, r.PathValue("actor"), r.PathValue("name"), req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mcp)
}

func (s *Server) handleDeleteActorMCP(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Actors.DeleteActorMCP(r.Context(), p, r.PathValue("actor"), r.PathValue("name")); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSetActorEnv(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.SetSecretRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.deps.Actors.SetActorEnv(r.Context(), p, r.PathValue("actor"), r.PathValue("name"), req.Value); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteActorEnv(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	if err := s.deps.Actors.DeleteActorEnv(r.Context(), p, r.PathValue("actor"), r.PathValue("name")); err != nil {
		writeDomainError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Inputs, Messages, Store, Blobs, Subagents & Whole-Message SSE ---

func (s *Server) handleSendInput(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var req protocol.SendInputRequest
	if !decodeJSONLimit(w, r, &req, protocol.MediaEnvelopeBytes) {
		return
	}
	res, err := s.deps.Actors.SendInput(r.Context(), p, r.PathValue("actor"), req)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

func (s *Server) handleListInputs(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	limit, ok := parseLimit(w, r)
	if !ok {
		return
	}
	pendingOnly := r.URL.Query().Get("pending") == "true"
	res, err := s.deps.Actors.ListInputs(r.Context(), p, r.PathValue("actor"), pendingOnly, limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	limit, ok := parseLimit(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	var afterSeq, beforeSeq int64
	if raw := q.Get("after"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "after must be a non-negative integer", nil)
			return
		}
		afterSeq = n
	}
	if raw := q.Get("before"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "before must be a positive integer", nil)
			return
		}
		beforeSeq = n
	}
	asc := q.Get("order") != "desc"
	res, err := s.deps.Actors.ListMessages(r.Context(), p, r.PathValue("actor"), afterSeq, beforeSeq, asc, limit)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleActorEvents(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	var afterSeq int64
	rawAfter := r.Header.Get("Last-Event-ID")
	if rawAfter == "" {
		rawAfter = r.URL.Query().Get("after")
	}
	if rawAfter != "" {
		n, err := strconv.ParseInt(rawAfter, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "after / Last-Event-ID must be a non-negative integer", nil)
			return
		}
		afterSeq = n
	}

	subCtx, cancelSub := context.WithCancel(r.Context())
	defer cancelSub()
	stopWatch := context.AfterFunc(s.streams, cancelSub)
	defer stopWatch()

	replay, liveCh, unsub, err := s.deps.Actors.SubscribeEvents(subCtx, p, r.PathValue("actor"), afterSeq)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	defer unsub()

	// Check actual underlying flusher (not *answer's unconditional wrapper) before writing headers.
	rc := http.NewResponseController(w)
	if !supportsFlush(w) {
		writeError(w, http.StatusInternalServerError, protocol.ErrInternal, "streaming unsupported", nil)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	const sseWriteTimeout = 10 * time.Second
	writeSSE := func(fn func() error) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		err := fn()
		if err == nil {
			err = rc.Flush()
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return err == nil
	}

	var lastSeq = afterSeq
	writeRaw := func(evType string, seq int64, raw []byte) bool {
		if evType == "message" && seq > 0 {
			if seq <= lastSeq {
				return true
			}
			lastSeq = seq
			return writeSSE(func() error {
				_, err := fmt.Fprintf(w, "id: %d\nevent: message\ndata: %s\n\n", seq, raw)
				return err
			})
		}
		return writeSSE(func() error {
			_, err := fmt.Fprintf(w, "event: status\ndata: %s\n\n", raw)
			return err
		})
	}

	for _, ev := range replay {
		if s.streams.Err() != nil || r.Context().Err() != nil {
			return
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			return
		}
		var seq int64
		if ev.Type == "message" && ev.Entry != nil {
			seq = ev.Entry.Seq
		}
		if !writeRaw(ev.Type, seq, raw) {
			return
		}
	}

	// A stream with nothing to say says it is there, so that what is between does not close it
	// as idle ([SRV-038]).
	every := s.deps.KeepAlive
	if every <= 0 {
		every = 25 * time.Second
	}
	beat := time.NewTicker(every)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.streams.Done():
			return
		case <-beat.C:
			if !writeSSE(func() error {
				_, err := io.WriteString(w, ": alive\n\n")
				return err
			}) {
				return
			}
		case raw, open := <-liveCh:
			if !open {
				return
			}
			var meta struct {
				Type  string `json:"type"`
				Entry *struct {
					Seq int64 `json:"seq"`
				} `json:"entry"`
			}
			if err := json.Unmarshal(raw, &meta); err != nil {
				continue
			}
			var seq int64
			if meta.Type == "message" && meta.Entry != nil {
				seq = meta.Entry.Seq
			}
			if !writeRaw(meta.Type, seq, raw) {
				return
			}
		}
	}
}

func supportsFlush(w http.ResponseWriter) bool {
	if a := answerOf(w); a != nil {
		w = a.ResponseWriter
	}
	_, ok := w.(http.Flusher)
	return ok
}

func (s *Server) handleListActorStore(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Actors.ListStore(r.Context(), p, r.PathValue("actor"), r.URL.Query().Get("key"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListActorSubagents(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	res, err := s.deps.Actors.ListSubagents(r.Context(), p, r.PathValue("actor"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetActorBlob(w http.ResponseWriter, r *http.Request, p protocol.Principal) {
	data, mediaType, err := s.deps.Actors.GetActorBlob(r.Context(), p, r.PathValue("actor"), r.PathValue("digest"))
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func parseLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 50, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		writeError(w, http.StatusBadRequest, protocol.ErrInvalidRequest, "limit must be a positive integer", nil)
		return 0, false
	}
	return n, true
}
