package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/executors"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// --- Helpers ---

func (h *Harness) tryAutoUpgrade(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord) {
	newDep, err := h.store.GetDeployment(ctx, agent.ID, agent.ActiveDeployID)
	if err != nil {
		return
	}
	code, err := h.actors.loadDeploymentCode(ctx, newDep)
	if err != nil {
		return
	}
	validatedCfg, err := h.actors.validateConfiguration(ctx, newDep, code, actor.Configuration)
	if err != nil {
		updated := *actor
		updated.Behind = &protocol.ActorBehind{
			Deployment: protocol.DeploymentRef{ID: newDep.ID, Version: newDep.Version},
			Reason:     err.Error(),
		}
		_, _ = h.store.UpdateActor(ctx, updated, actor.Epoch)
		return
	}
	updated := *actor
	updated.DeploymentID = newDep.ID
	updated.DeploymentVersion = newDep.Version
	updated.Configuration = validatedCfg
	updated.Behind = nil
	if instr, err := h.actors.evalInstructions(ctx, agent, newDep, code, updated); err == nil {
		updated.CachedInstructions = instr
	}
	_, _ = h.store.UpdateActor(ctx, updated, actor.Epoch)
}

func (h *Harness) drainMailboxToMessages(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, code string) error {
	pending, err := h.store.DrainPendingInputs(ctx, actor.ID, h.now().UnixMilli())
	if err != nil {
		return err
	}
	for _, in := range pending {
		ts := time.UnixMilli(in.CreatedAt).UTC().Format("2006-01-02T15:04Z")
		switch in.Type {
		case "notice":
			var p struct {
				From string `json:"from"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(in.Payload, &p)
			tag := fmt.Sprintf(`<notice at="%s">`, ts)
			if p.From != "" {
				tag = fmt.Sprintf(`<notice from="%s" at="%s">`, p.From, ts)
			}
			wrapped := tag + "\n" + p.Text + "\n</notice>"
			raw, _ := json.Marshal(map[string]any{"text": wrapped})
			_, _ = h.actors.AppendMessage(ctx, actor.ID, "notice", raw)
		case "agent":
			var p struct {
				From string `json:"from"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(in.Payload, &p)
			wrapped := fmt.Sprintf("<message from=%q at=%q>\n%s\n</message>", p.From, ts, p.Text)
			raw, _ := json.Marshal(map[string]any{"text": wrapped})
			_, _ = h.actors.AppendMessage(ctx, actor.ID, "input", raw)
		default:
			// What the handler made of it as it was sent ([ACT-010]).
			if len(in.Content) > 0 {
				var handled struct {
					Text  string                 `json:"text"`
					Parts []protocol.ContentPart `json:"parts"`
				}
				_ = json.Unmarshal(in.Content, &handled)
				wrapped := fmt.Sprintf("<input type=%q at=%q>\n%s\n</input>", in.Type, ts, handled.Text)
				payload := map[string]any{"type": in.Type, "text": wrapped}
				if len(handled.Parts) > 0 {
					payload["parts"] = handled.Parts
				}
				raw, _ := json.Marshal(payload)
				_, _ = h.actors.AppendMessage(ctx, actor.ID, "input", raw)
				continue
			}
			text := string(in.Payload)
			outcome, callErr := h.executor.Call(ctx, executors.BundleCallParams{
				Key:            dep.Hash,
				Code:           code,
				AllowedSecrets: dep.Definition.Secrets,
				Op:             protocol.BundleOp{Op: protocol.BundleOpInputHandle, Type: in.Type, Payload: in.Payload},
				Context:        buildBundleContext(agent, actor),
				Host:           h.bundleHostFor(actor),
			})
			var parts []protocol.ContentPart
			if callErr == nil && outcome.OK {
				text, parts = h.parseContentParts(ctx, actor.ID, outcome.Value)
			}
			wrapped := fmt.Sprintf("<input type=%q at=%q>\n%s\n</input>", in.Type, ts, text)
			payload := map[string]any{"type": in.Type, "text": wrapped}
			if len(parts) > 0 {
				payload["parts"] = parts
			}
			raw, _ := json.Marshal(payload)
			_, _ = h.actors.AppendMessage(ctx, actor.ID, "input", raw)
		}
	}
	return nil
}

// handleInput runs the agent's handler of an input as it is sent, and is what the actor will read
// of it, as {text, parts}. A payload the handler refuses, or that it fails on, is invalid_input;
// code that does not answer is unavailable ([ACT-010]).
func (h *Harness) handleInput(ctx context.Context, actor *ActorRecord, agent *agents.AgentRecord, dep *agents.DeploymentRecord, typ string, payload json.RawMessage) (json.RawMessage, error) {
	code, err := h.actors.loadDeploymentCode(ctx, dep)
	if err != nil {
		return nil, err
	}
	outcome, err := h.executor.Call(ctx, executors.BundleCallParams{
		Key:            dep.Hash,
		Code:           code,
		AllowedSecrets: dep.Definition.Secrets,
		Op:             protocol.BundleOp{Op: protocol.BundleOpInputHandle, Type: typ, Payload: payload},
		Context:        buildBundleContext(agent, actor),
		Host:           h.bundleHostFor(actor),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: the agent's code did not take the input: %v", kit.ErrUnavailable, err)
	}
	if !outcome.OK {
		if outcome.Kind == "invalid" {
			said := make([]string, 0, len(outcome.Issues))
			for _, issue := range outcome.Issues {
				where := ""
				for _, step := range issue.Path {
					where += fmt.Sprintf(".%v", step)
				}
				if where != "" {
					said = append(said, strings.TrimPrefix(where, ".")+": "+issue.Message)
				} else {
					said = append(said, issue.Message)
				}
			}
			return nil, fmt.Errorf("%w: the input is not what %s takes. %s", kit.ErrInvalidInput, typ, strings.Join(said, "; "))
		}
		msg := "its handler failed"
		if outcome.Error != nil && outcome.Error.Message != "" {
			msg = outcome.Error.Message
		}
		return nil, fmt.Errorf("%w: %s", kit.ErrInvalidInput, msg)
	}
	text, parts := h.parseContentParts(ctx, actor.ID, outcome.Value)
	return json.Marshal(map[string]any{"text": text, "parts": parts})
}
func (h *Harness) generateWithRetry(ctx context.Context, prov providers.ModelProvider, req providers.GenerateRequest) (providers.GenerateResult, error) {
	backoff := h.opts.InitialBackoff
	var lastErr error
	for attempt := 0; attempt < h.opts.MaxRetries; attempt++ {
		res, err := prov.Generate(ctx, req)
		if err == nil {
			return res, nil
		}
		lastErr = err
		var pErr *providers.ProviderError
		if !errors.As(err, &pErr) || !pErr.Retryable || attempt == h.opts.MaxRetries-1 {
			return providers.GenerateResult{}, err
		}
		wait := backoff
		if pErr.RetryAfterMs > 0 {
			wait = time.Duration(pErr.RetryAfterMs) * time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return providers.GenerateResult{}, ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, h.opts.MaxBackoff)
	}
	return providers.GenerateResult{}, lastErr
}

type resolvedCredential struct {
	Secret    protocol.Secret
	BaseURL   string
	AccountID string
	CredKind  protocol.CredentialKind
	// Sealed is the account's credential as it was sealed when resolved.
	Sealed []byte
}

// markSignedOut keeps, on an account of a provider whose sign-in a refused call ends (as Claude
// Code's), that a call was refused as signed out: the account says so until it is signed in
// again. One signed in again meanwhile is left as it is.
func (h *Harness) markSignedOut(ctx context.Context, prov providers.ModelProvider, rc resolvedCredential, err error) {
	var pErr *providers.ProviderError
	if !prov.Describe().SignedOutOnAuthFailure || rc.CredKind == protocol.CredentialAPIKey || rc.AccountID == "" || !errors.As(err, &pErr) || pErr.Kind != protocol.FailureAuth {
		return
	}
	rec, gErr := h.store.GetAccount(ctx, rc.AccountID)
	if gErr != nil || rec.SignInSignedOut != "" || !bytes.Equal(rec.SealedCredential, rc.Sealed) {
		return
	}
	rec.SignInSignedOut = pErr.Message
	_, _ = h.store.UpdateAccount(ctx, *rec)
}

func (h *Harness) resolveActorProviderCredential(ctx context.Context, actor *ActorRecord) (resolvedCredential, error) {
	var rec *providers.AccountRecord
	if accID, ok := actor.Accounts[actor.Model.Provider]; ok && accID != "" {
		var err error
		rec, err = h.store.GetAccount(ctx, accID)
		if err != nil {
			return resolvedCredential{}, fmt.Errorf("configured account %q not found", accID)
		}
	} else {
		accs, _, err := h.store.ListAccounts(ctx, actor.Model.Provider, 50, "")
		if err != nil {
			return resolvedCredential{}, err
		}
		for i := range accs {
			if accs[i].Default {
				rec = &accs[i]
				break
			}
		}
		if rec == nil && len(accs) > 0 {
			rec = &accs[0]
		}
	}
	if rec == nil {
		return resolvedCredential{}, fmt.Errorf("no account configured for provider %q", actor.Model.Provider)
	}
	if rec.SignInSignedOut != "" {
		return resolvedCredential{}, &providers.ProviderError{
			Kind:    protocol.FailureAuth,
			Message: rec.SignInSignedOut,
		}
	}
	raw, err := h.sealer.Open(rec.SealedCredential)
	if err != nil {
		return resolvedCredential{}, err
	}
	baseURL := ""
	if rec.BaseURL != nil {
		baseURL = *rec.BaseURL
	}
	sec := protocol.NewSecret(string(raw))
	switch rec.Credential {
	case protocol.CredentialAPIKey:
		var payload providers.SealedAPIKeyPayload
		if err := json.Unmarshal(raw, &payload); err == nil && payload.APIKey != "" {
			sec = protocol.NewSecret(payload.APIKey)
		}
	case protocol.CredentialAccessToken:
		var env providers.AccessTokenEnvelope
		if err := json.Unmarshal(raw, &env); err == nil {
			// An access token is renewed when it has ended, or ends within the time its provider
			// renews before.
			prov, known := h.registry.Get(rec.Provider)
			if known && env.ExpiresAt > 0 && env.ExpiresAt <= h.now().Add(time.Duration(prov.Describe().RenewBefore)*time.Millisecond).UnixMilli() {
				if renewer, ok := prov.(providers.CredentialRenewer); ok {
					renewed, rErr := renewer.RenewAccount(ctx, raw)
					if rErr != nil {
						var pErr *providers.ProviderError
						if errors.As(rErr, &pErr) && pErr.Kind == protocol.FailureAuth {
							rec.SignInSignedOut = pErr.Message
							_, _ = h.store.UpdateAccount(ctx, *rec)
						}
						return resolvedCredential{}, rErr
					}
					if sealed, sErr := h.sealer.Seal(renewed.Payload); sErr == nil {
						rec.SealedCredential = sealed
						rec.SignInSignedOut = ""
						if renewed.Email != nil {
							rec.SignInEmail = renewed.Email
						}
						_, _ = h.store.UpdateAccount(ctx, *rec)
					}
					raw = renewed.Payload
					var updatedEnv providers.AccessTokenEnvelope
					if err := json.Unmarshal(raw, &updatedEnv); err == nil {
						env = updatedEnv
					}
				}
			}
			if env.AccessToken != "" {
				sec = protocol.NewSecret(env.AccessToken)
			}
		}
	}
	return resolvedCredential{
		Secret:    sec,
		BaseURL:   baseURL,
		AccountID: rec.ID,
		CredKind:  rec.Credential,
		Sealed:    rec.SealedCredential,
	}, nil
}

func (h *Harness) recordModelUsage(ctx context.Context, actor *ActorRecord, rc resolvedCredential, kind string, res providers.GenerateResult, genErr error, elapsedMs int64) {
	if h.usage == nil || actor == nil {
		return
	}
	rootID := actor.ID
	cur := actor
	for depth := 0; depth < 16 && cur != nil && cur.ParentID != nil && *cur.ParentID != ""; depth++ {
		parent, err := h.store.GetActor(ctx, *cur.ParentID)
		if err != nil {
			rootID = *cur.ParentID
			break
		}
		rootID = parent.ID
		cur = parent
	}
	dur := res.Usage.DurationMs
	if dur <= 0 && elapsedMs > 0 {
		dur = elapsedMs
	}
	rec := kit.UsageCallRecord{
		ActorID:     actor.ID,
		RootActorID: rootID,
		AgentID:     actor.AgentID,
		Version:     actor.DeploymentVersion,
		AccountID:   rc.AccountID,
		Provider:    actor.Model.Provider,
		Model:       actor.Model.ID,
		Kind:        kind,
		DurationMs:  dur,
		At:          h.now().UnixMilli(),
	}
	if genErr != nil {
		rec.Failed = true
		fk := protocol.FailureOther
		var pErr *providers.ProviderError
		if errors.As(genErr, &pErr) && pErr.Kind != "" {
			fk = pErr.Kind
		}
		rec.Failure = &fk
	} else {
		rec.TotalInput = int64(res.Usage.TotalInput)
		rec.Input = int64(res.Usage.Input)
		rec.CacheRead = int64(res.Usage.CacheRead)
		rec.CacheWrite = int64(res.Usage.CacheWrite)
		rec.Output = int64(res.Usage.Output)
		rec.Reasoning = int64(res.Usage.Reasoning)
		rec.WebSearches = res.Usage.WebSearches
		rec.Cost, rec.CostSource = ops.EstimateModelCost(res.Usage)
	}
	_ = h.usage.RecordUsage(ctx, rec)
}

func (h *Harness) buildPostCompactionNotice(ctx context.Context, actor *ActorRecord) string {
	var lines []string
	lines = append(lines, "Conversation compacted.")
	if tasks, err := h.store.ListTasks(ctx, actor.ID, true); err == nil && len(tasks) > 0 {
		parts := make([]string, 0, len(tasks))
		for _, t := range tasks {
			parts = append(parts, fmt.Sprintf("%s (%s · %s)", t.ID, t.Kind, t.Label))
		}
		lines = append(lines, "Running tasks: "+strings.Join(parts, ", "))
	}
	if subs, _, err := h.store.ListActors(ctx, ActorListFilter{ParentID: actor.ID}, 50, ""); err == nil && len(subs) > 0 {
		parts := make([]string, 0, len(subs))
		for _, s := range subs {
			n := s.ID
			if s.ParentName != nil && *s.ParentName != "" {
				n = *s.ParentName
			} else if s.Name != nil && *s.Name != "" {
				n = *s.Name
			}
			parts = append(parts, fmt.Sprintf("%s (%s)", n, s.Status))
		}
		lines = append(lines, "Subagents: "+strings.Join(parts, ", "))
	}
	if mcps, err := h.store.ListActorMCPs(ctx, actor.ID); err == nil && len(mcps) > 0 {
		parts := make([]string, 0, len(mcps))
		for _, m := range mcps {
			parts = append(parts, m.Name)
		}
		lines = append(lines, "MCP servers: "+strings.Join(parts, ", "))
	}
	if storeEntries, err := h.store.ListActorStoreKV(ctx, actor.ID, ""); err == nil && len(storeEntries) > 0 {
		keys := make([]string, 0, len(storeEntries))
		for _, e := range storeEntries {
			keys = append(keys, e.Key)
		}
		lines = append(lines, "Store keys: "+strings.Join(keys, ", "))
	}
	return fmt.Sprintf("<notice at=%q>\n%s\n</notice>", h.now().UTC().Format("2006-01-02T15:04Z"), strings.Join(lines, "\n"))
}

func (h *Harness) enqueueNotice(ctx context.Context, actorID, from, text string) error {
	return h.enqueueMail(ctx, actorID, "notice", "", from, text)
}

// enqueueMail puts mail of the engine's in the actor's mailbox: a notice, or an agent's message.
// Mail with a key is put there once.
func (h *Harness) enqueueMail(ctx context.Context, actorID, typ, key, from, text string) error {
	idHex, err := kit.RandomHex(13)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]string{"from": from, "text": text})
	rec := ActorInputRecord{
		ID:        "inp_" + idHex,
		ActorID:   actorID,
		Type:      typ,
		Payload:   payload,
		Status:    "pending",
		CreatedAt: h.now().UnixMilli(),
	}
	if key != "" {
		rec.ExternalID = &key
	}
	_, _, err = h.store.CreateActorInput(ctx, rec)
	return err
}
