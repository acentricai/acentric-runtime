package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// --- Inputs, Messages, Store, Blobs, Subagents & Events ---

// SendInput queues a typed external input in the actor's mailbox (deduped by externalId).
func (s *ActorService) SendInput(ctx context.Context, p protocol.Principal, actorID string, req protocol.SendInputRequest) (protocol.SendInputResponse, error) {
	actor, agent, err := s.resolveActor(ctx, p, protocol.PermActorsSend, actorID)
	if err != nil {
		return protocol.SendInputResponse{}, err
	}
	if actor.Status == protocol.ActorArchived {
		return protocol.SendInputResponse{}, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	if req.ExternalID != nil {
		ext := strings.TrimSpace(*req.ExternalID)
		if ext == "" || len(ext) > 256 {
			return protocol.SendInputResponse{}, fmt.Errorf("%w: externalId must be 1..256 chars", kit.ErrInvalidRequest)
		}
		req.ExternalID = &ext
	}
	dep, err := s.store.GetDeployment(ctx, agent.ID, actor.DeploymentID)
	if err != nil {
		return protocol.SendInputResponse{}, err
	}
	known := false
	for _, in := range dep.Definition.Inputs {
		if in.Type == req.Type {
			known = true
			break
		}
	}
	if !known {
		return protocol.SendInputResponse{}, fmt.Errorf("%w: input type %q is not declared by this agent", kit.ErrUnknownInput, req.Type)
	}

	payload := req.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("null")
	}
	// Sent again, it is the input it was: nothing of the agent's is run for it.
	if req.ExternalID != nil {
		if existing, err := s.store.FindActorInput(ctx, actor.ID, *req.ExternalID); err == nil {
			return protocol.SendInputResponse{Input: toInputDTO(existing), Status: "duplicate"}, nil
		} else if !errors.Is(err, kit.ErrNotFound) {
			return protocol.SendInputResponse{}, err
		}
	}
	// The agent's handler makes of it what the actor reads, now: what it refuses is not taken.
	var content json.RawMessage
	if s.handleInput != nil {
		if content, err = s.handleInput(ctx, actor, agent, dep, req.Type, payload); err != nil {
			return protocol.SendInputResponse{}, err
		}
		// Re-check actor status after external handler returns (actor could have been archived or changed status).
		fresh, fErr := s.store.GetActor(ctx, actor.ID)
		if fErr != nil {
			return protocol.SendInputResponse{}, fErr
		}
		if fresh.Status == protocol.ActorArchived {
			return protocol.SendInputResponse{}, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
		}
		actor = fresh
	}
	idHex, err := kit.RandomHex(13)
	if err != nil {
		return protocol.SendInputResponse{}, err
	}
	rec, created, err := s.store.CreateActorInput(ctx, ActorInputRecord{
		ID:         "inp_" + idHex,
		ActorID:    actor.ID,
		Type:       req.Type,
		Payload:    payload,
		Content:    content,
		ExternalID: req.ExternalID,
		Status:     "pending",
		CreatedAt:  s.now().UnixMilli(),
	})
	if err != nil {
		return protocol.SendInputResponse{}, err
	}
	status := "duplicate"
	if created {
		status = "accepted"
		s.publishStatus(ctx, *actor)
		if s.onWake != nil {
			s.onWake(actor.ID)
		}
	}
	return protocol.SendInputResponse{
		Input:  toInputDTO(rec),
		Status: status,
	}, nil
}

func (s *ActorService) ListInputs(ctx context.Context, p protocol.Principal, actorID string, pendingOnly bool, limit int, cursor string) (protocol.InputListResponse, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.InputListResponse{}, err
	}
	limit = kit.ClampLimit(limit)
	recs, next, err := s.store.ListActorInputs(ctx, actor.ID, pendingOnly, limit, cursor)
	if err != nil {
		return protocol.InputListResponse{}, err
	}
	items := make([]protocol.ActorInput, 0, len(recs))
	for _, r := range recs {
		items = append(items, toInputDTO(r))
	}
	return protocol.InputListResponse{Items: items, NextCursor: next}, nil
}

func (s *ActorService) ListMessages(ctx context.Context, p protocol.Principal, actorID string, afterSeq, beforeSeq int64, asc bool, limit int) (protocol.MessageListResponse, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.MessageListResponse{}, err
	}
	limit = kit.ClampLimit(limit)
	items, next, err := s.store.ListMessages(ctx, actor.ID, afterSeq, beforeSeq, asc, limit)
	if err != nil {
		return protocol.MessageListResponse{}, err
	}
	if items == nil {
		items = []protocol.ConversationEntry{}
	}
	return protocol.MessageListResponse{Items: items, NextCursor: next}, nil
}

// AppendMessage persists one whole ConversationEntry and publishes a `message` event on kit.EventBus.
func (s *ActorService) AppendMessage(ctx context.Context, actorID, role string, data json.RawMessage) (protocol.ConversationEntry, error) {
	entry, err := s.store.AppendMessage(ctx, actorID, role, data, s.now().UnixMilli())
	if err != nil {
		return protocol.ConversationEntry{}, err
	}
	s.publishMessageEvent(ctx, actorID, entry)
	return entry, nil
}

func (s *ActorService) publishMessageEvent(ctx context.Context, actorID string, entry protocol.ConversationEntry) {
	e := entry
	s.publishEvent(ctx, actorID, protocol.ActorEvent{Type: "message", Entry: &e})
}

// TransitionStatus atomically updates an actor's status using optimistic epoch checking and publishes `status`.
func (s *ActorService) TransitionStatus(ctx context.Context, actorID string, expectedEpoch int64, nextStatus protocol.ActorStatus, lastTurn *protocol.TurnEnd) (ActorRecord, error) {
	actor, err := s.store.GetActor(ctx, actorID)
	if err != nil {
		return ActorRecord{}, err
	}
	if actor.Status == protocol.ActorArchived && nextStatus != protocol.ActorArchived {
		return ActorRecord{}, fmt.Errorf("%w: actor is archived", kit.ErrActorArchived)
	}
	updated := *actor
	updated.Status = nextStatus
	if lastTurn != nil {
		updated.LastTurn = lastTurn
	}
	saved, err := s.store.UpdateActor(ctx, updated, expectedEpoch)
	if err != nil {
		return ActorRecord{}, err
	}
	s.publishStatus(ctx, saved)
	if actor.Status != protocol.ActorWorking && saved.Status == protocol.ActorWorking {
		s.observing.Started(saved.ID, saved.AgentID, s.now())
	}
	if lastTurn != nil {
		s.observing.Ended(saved.ID, saved.AgentID, lastTurn.End, lastTurn.Reason, s.now())
	}
	return saved, nil
}

// SubscribeEvents authorizes the caller, replays entries with seq > afterSeq + current status,
// and returns a live event channel + unsubscribe function.
func (s *ActorService) SubscribeEvents(ctx context.Context, p protocol.Principal, actorID string, afterSeq int64) ([]protocol.ActorEvent, <-chan []byte, func(), error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return nil, nil, nil, err
	}
	if s.bus == nil {
		return nil, nil, nil, fmt.Errorf("%w: event bus unavailable", kit.ErrUnavailable)
	}

	// Subscribe BEFORE reading backlog so no live events are missed between replay and live stream.
	ch, unsub, err := s.bus.Subscribe(ctx, actorTopic(actor.ID))
	if err != nil {
		return nil, nil, nil, err
	}

	// Paginate through all entries with seq > afterSeq so large histories are never truncated ([ACT-012]).
	var replay []protocol.ActorEvent
	curAfter := afterSeq
	for {
		msgs, next, err := s.store.ListMessages(ctx, actor.ID, curAfter, 0, true, 500)
		if err != nil {
			unsub()
			return nil, nil, nil, err
		}
		for i := range msgs {
			e := msgs[i]
			replay = append(replay, protocol.ActorEvent{Type: "message", Entry: &e})
		}
		if next == nil || len(msgs) == 0 {
			break
		}
		curAfter = msgs[len(msgs)-1].Seq
	}

	// Re-read actor state AFTER subscribing so the replayed status matches or follows live events.
	freshActor, err := s.store.GetActor(ctx, actor.ID)
	if err != nil {
		unsub()
		return nil, nil, nil, err
	}
	pending, err := s.store.CountPendingInputs(ctx, actor.ID)
	if err != nil {
		unsub()
		return nil, nil, nil, err
	}
	replay = append(replay, protocol.ActorEvent{
		Type:          "status",
		Status:        freshActor.Status,
		LastTurn:      freshActor.LastTurn,
		PendingInputs: pending,
	})
	return replay, ch, unsub, nil
}

func (s *ActorService) ListStore(ctx context.Context, p protocol.Principal, actorID, keyFilter string) (protocol.StoreListResponse, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.StoreListResponse{}, err
	}
	items, err := s.store.ListActorStoreKV(ctx, actor.ID, keyFilter)
	if err != nil {
		return protocol.StoreListResponse{}, err
	}
	return protocol.StoreListResponse{Items: items}, nil
}

// PutStoreKV writes one KV entry to an actor's durable code-mode store.
func (s *ActorService) PutStoreKV(ctx context.Context, actorID, key string, value json.RawMessage) error {
	return s.store.SetActorStoreKV(ctx, actorID, key, value, s.now().UnixMilli())
}

// PutActorBlob stores raw bytes in kit.BlobStore and links the digest to actorID.
func (s *ActorService) PutActorBlob(ctx context.Context, actorID, mediaType string, data []byte) (string, error) {
	digest, err := s.blobs.Put(ctx, data)
	if err != nil {
		return "", err
	}
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}
	if err := s.store.LinkActorBlob(ctx, actorID, digest, mediaType, int64(len(data))); err != nil {
		return "", err
	}
	return digest, nil
}

// GetActorBlob serves raw blob bytes only if linked to actorID.
func (s *ActorService) GetActorBlob(ctx context.Context, p protocol.Principal, actorID, digest string) ([]byte, string, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return nil, "", err
	}
	mediaType, linked, err := s.store.HasActorBlob(ctx, actor.ID, digest)
	if err != nil {
		return nil, "", err
	}
	if !linked {
		return nil, "", kit.ErrNotFound
	}
	data, err := s.blobs.Get(ctx, digest)
	if err != nil {
		return nil, "", err
	}
	return data, mediaType, nil
}

func (s *ActorService) ListSubagents(ctx context.Context, p protocol.Principal, actorID string) (protocol.ActorListResponse, error) {
	actor, _, err := s.resolveActor(ctx, p, protocol.PermActorsRead, actorID)
	if err != nil {
		return protocol.ActorListResponse{}, err
	}
	items := []protocol.Actor{}
	cursor := ""
	for {
		recs, next, err := s.store.ListActors(ctx, ActorListFilter{ParentID: actor.ID}, 200, cursor)
		if err != nil {
			return protocol.ActorListResponse{}, err
		}
		for _, r := range recs {
			dto, err := s.toActorDTO(ctx, r)
			if err != nil {
				return protocol.ActorListResponse{}, err
			}
			items = append(items, dto)
		}
		if next == nil || *next == "" {
			break
		}
		cursor = *next
	}
	return protocol.ActorListResponse{Items: items}, nil
}
