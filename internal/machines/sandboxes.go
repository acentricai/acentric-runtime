package machines

// Sandbox providers, their accounts, templates and sandboxes (specs/machines/api.md, engine.md).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func (s *MachineService) ListSandboxProviders() []protocol.SandboxProvider {
	return s.sandboxes.ListSpecs()
}

func (s *MachineService) GetSandboxProvider(id string) (protocol.SandboxProvider, error) {
	p, ok := s.sandboxes.Get(id)
	if !ok {
		return protocol.SandboxProvider{}, fmt.Errorf("%w: sandbox provider %q not found", kit.ErrNotFound, id)
	}
	return p.Describe(), nil
}

func (s *MachineService) CreateSandboxAccount(ctx context.Context, p protocol.Principal, req protocol.CreateSandboxAccountRequest) (protocol.SandboxAccount, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	prov, ok := s.sandboxes.Get(req.Provider)
	if !ok {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: sandbox provider %q not found", kit.ErrNotFound, req.Provider)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: sandbox account name is required", kit.ErrInvalidRequest)
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: apiKey is required for provider %q", kit.ErrInvalidRequest, req.Provider)
	}

	label, err := prov.WhoAmI(ctx, protocol.NewSecret(apiKey), req.Config)
	if err != nil {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: %v", kit.ErrSandboxProviderError, err)
	}

	sealed, err := s.sealer.Seal([]byte(apiKey))
	if err != nil {
		return protocol.SandboxAccount{}, err
	}
	idHex, err := kit.RandomHex(13)
	if err != nil {
		return protocol.SandboxAccount{}, err
	}
	var labelPtr *string
	if label != "" {
		labelPtr = &label
	}
	nowMs := s.now().UnixMilli()
	rec := SandboxAccountRecord{
		ID:           "sba_" + idHex,
		Provider:     req.Provider,
		Name:         name,
		AccountLabel: labelPtr,
		Config:       cloneStringMap(req.Config),
		SealedAPIKey: sealed,
		CreatedAt:    nowMs,
	}
	if err := s.store.CreateSandboxAccount(ctx, rec); err != nil {
		return protocol.SandboxAccount{}, err
	}

	// Its base, built in the background while it is new (machines/engine.md). One that cannot be built
	// yet is built when a sandbox asks for it.
	if s.hasLinuxBinary() {
		if _, err := s.startTemplateBuild(ctx, prov, rec, baseTemplateName, true, ""); err != nil {
			slog.Warn("the base template of a new sandbox account could not be started", "account", rec.ID, "error", err)
		}
	}
	return s.toSandboxAccountDTO(ctx, rec)
}

func (s *MachineService) ListSandboxAccounts(ctx context.Context, p protocol.Principal, provider string) (protocol.SandboxAccountListResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxAccountListResponse{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	recs, err := s.store.ListSandboxAccounts(ctx, provider)
	if err != nil {
		return protocol.SandboxAccountListResponse{}, err
	}
	items := make([]protocol.SandboxAccount, 0, len(recs))
	for _, r := range recs {
		dto, err := s.toSandboxAccountDTO(ctx, r)
		if err != nil {
			return protocol.SandboxAccountListResponse{}, err
		}
		items = append(items, dto)
	}
	return protocol.SandboxAccountListResponse{Items: items}, nil
}

func (s *MachineService) GetSandboxAccount(ctx context.Context, p protocol.Principal, idOrName string) (protocol.SandboxAccount, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetSandboxAccount(ctx, idOrName)
	if err != nil {
		return protocol.SandboxAccount{}, err
	}
	return s.toSandboxAccountDTO(ctx, *rec)
}

func (s *MachineService) UpdateSandboxAccount(ctx context.Context, p protocol.Principal, idOrName string, req protocol.UpdateSandboxAccountRequest) (protocol.SandboxAccount, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetSandboxAccount(ctx, idOrName)
	if err != nil {
		return protocol.SandboxAccount{}, err
	}
	prov, ok := s.sandboxes.Get(rec.Provider)
	if !ok {
		return protocol.SandboxAccount{}, fmt.Errorf("%w: sandbox provider unavailable", kit.ErrUnavailable)
	}
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if n == "" {
			return protocol.SandboxAccount{}, fmt.Errorf("%w: name cannot be empty", kit.ErrInvalidRequest)
		}
		rec.Name = n
	}
	needVerify := false
	rawKey := ""
	if req.APIKey != nil {
		rawKey = strings.TrimSpace(*req.APIKey)
		if rawKey == "" {
			return protocol.SandboxAccount{}, fmt.Errorf("%w: apiKey cannot be empty", kit.ErrInvalidRequest)
		}
		needVerify = true
	}
	if req.Config != nil {
		rec.Config = cloneStringMap(req.Config)
		needVerify = true
	}
	if needVerify {
		if rawKey == "" && len(rec.SealedAPIKey) > 0 {
			opened, err := s.sealer.Open(rec.SealedAPIKey)
			if err != nil {
				return protocol.SandboxAccount{}, err
			}
			rawKey = string(opened)
		}
		label, err := prov.WhoAmI(ctx, protocol.NewSecret(rawKey), rec.Config)
		if err != nil {
			return protocol.SandboxAccount{}, fmt.Errorf("%w: %v", kit.ErrSandboxProviderError, err)
		}
		if label != "" {
			rec.AccountLabel = &label
		}
		if req.APIKey != nil {
			rec.SealedAPIKey, err = s.sealer.Seal([]byte(rawKey))
			if err != nil {
				return protocol.SandboxAccount{}, err
			}
		}
	}
	if err := s.store.UpdateSandboxAccount(ctx, *rec); err != nil {
		return protocol.SandboxAccount{}, err
	}
	return s.toSandboxAccountDTO(ctx, *rec)
}

func (s *MachineService) DeleteSandboxAccount(ctx context.Context, p protocol.Principal, idOrName string) error {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetSandboxAccount(ctx, idOrName)
	if err != nil {
		return err
	}
	sbCount, err := s.store.CountAccountSandboxes(ctx, rec.ID)
	if err != nil {
		return err
	}
	if sbCount > 0 {
		return fmt.Errorf("%w: account still has %d active sandbox(es)", kit.ErrConflict, sbCount)
	}
	tpls, err := s.store.ListSandboxTemplates(ctx, rec.ID)
	if err != nil {
		return err
	}
	for _, tpl := range tpls {
		if !tpl.Base {
			return fmt.Errorf("%w: delete custom template %q before deleting account", kit.ErrConflict, tpl.Name)
		}
	}
	if prov, ok := s.sandboxes.Get(rec.Provider); ok {
		for i := range tpls {
			if err := s.removeTemplate(ctx, prov, *rec, &tpls[i]); err != nil {
				return err
			}
		}
	} else {
		for i := range tpls {
			s.stopTemplateBuild(tpls[i].ID)
		}
	}
	return s.store.DeleteSandboxAccount(ctx, rec.ID)
}

func (s *MachineService) ListSandboxTemplates(ctx context.Context, p protocol.Principal, accountIDOrName string) (protocol.SandboxTemplateListResponse, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxTemplateListResponse{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return protocol.SandboxTemplateListResponse{}, err
	}
	recs, err := s.store.ListSandboxTemplates(ctx, acc.ID)
	if err != nil {
		return protocol.SandboxTemplateListResponse{}, err
	}
	items := make([]protocol.SandboxTemplate, 0, len(recs))
	for _, r := range recs {
		items = append(items, toSandboxTemplateDTO(r))
	}
	return protocol.SandboxTemplateListResponse{Items: items}, nil
}

func (s *MachineService) CreateSandboxTemplate(ctx context.Context, p protocol.Principal, accountIDOrName string, req protocol.CreateSandboxTemplateRequest) (protocol.SandboxTemplate, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	prov, ok := s.sandboxes.Get(acc.Provider)
	if !ok {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: sandbox provider unavailable", kit.ErrUnavailable)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: template name is required", kit.ErrInvalidRequest)
	}
	if strings.TrimSpace(req.Script) == "" {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: a template is made by its script, and script is required", kit.ErrInvalidRequest)
	}
	if !s.hasLinuxBinary() {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: %s", kit.ErrUnavailable, noLinuxBinary)
	}
	// Built after this call: it is answered with the template as it is building (machines/engine.md).
	rec, err := s.startTemplateBuild(ctx, prov, *acc, name, false, req.Script)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	return toSandboxTemplateDTO(rec), nil
}

func (s *MachineService) GetSandboxTemplate(ctx context.Context, p protocol.Principal, accountIDOrName, tplIDOrName string) (protocol.SandboxTemplate, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	rec, err := s.store.GetSandboxTemplate(ctx, acc.ID, tplIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	return toSandboxTemplateDTO(*rec), nil
}

func (s *MachineService) DeleteSandboxTemplate(ctx context.Context, p protocol.Principal, accountIDOrName, tplIDOrName string) error {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return err
	}
	tpl, err := s.store.GetSandboxTemplate(ctx, acc.ID, tplIDOrName)
	if err != nil {
		return err
	}
	// A build under way is stopped first (machines/engine.md).
	if prov, ok := s.sandboxes.Get(acc.Provider); ok {
		if err := s.removeTemplate(ctx, prov, *acc, tpl); err != nil {
			return err
		}
	} else {
		s.stopTemplateBuild(tpl.ID)
		if err := s.store.DeleteSandboxTemplate(ctx, acc.ID, tpl.ID); err != nil {
			return err
		}
	}
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "sandbox_template.delete", "sandbox_template", tpl.ID, tpl.Name, map[string]any{"account": acc.ID})
	}
	return nil
}

// RebuildSandboxTemplate rebuilds an existing snapshot template with the server's current daemon (machines/api.md).
func (s *MachineService) RebuildSandboxTemplate(ctx context.Context, p protocol.Principal, accountIDOrName, tplIDOrName string) (protocol.SandboxTemplate, error) {
	if !p.CanEngine(protocol.PermMachinesManage) && !p.CanEngine(protocol.PermOpsManage) {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: requires machines:manage or ops:manage permission", kit.ErrForbidden)
	}
	acc, err := s.store.GetSandboxAccount(ctx, accountIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	tpl, err := s.store.GetSandboxTemplate(ctx, acc.ID, tplIDOrName)
	if err != nil {
		return protocol.SandboxTemplate{}, err
	}
	prov, ok := s.sandboxes.Get(acc.Provider)
	if !ok {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: sandbox provider unavailable", kit.ErrUnavailable)
	}

	if !s.hasLinuxBinary() {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: %s", kit.ErrUnavailable, noLinuxBinary)
	}
	s.life.mu.Lock()
	_, under := s.life.building[tpl.ID]
	s.life.mu.Unlock()
	if under || tpl.Status == "building" {
		return protocol.SandboxTemplate{}, fmt.Errorf("%w: the template %s is being built", kit.ErrConflict, tpl.Name)
	}
	// Rebuilt after this call. Its snapshot is kept, and sandboxes are made from it, until the
	// new one is saved.
	tpl.Status = "building"
	tpl.Error = nil
	tpl.FinishedAt = nil
	if err := s.store.UpdateSandboxTemplate(ctx, *tpl); err != nil {
		return protocol.SandboxTemplate{}, err
	}
	s.runBuildInBackground(prov, *acc, *tpl, true)
	if s.audit != nil {
		s.audit.RecordAudit(ctx, p, "sandbox_template.rebuild", "sandbox_template", tpl.ID, tpl.Name, map[string]any{
			"account": acc.ID,
			"version": protocol.Version,
		})
	}
	return toSandboxTemplateDTO(*tpl), nil
}

// checkIdle says what is wrong with a sandbox's idle time, if anything.
func checkIdle(seconds int) error {
	if seconds < protocol.SandboxIdleMin || seconds > protocol.SandboxIdleMax {
		return fmt.Errorf("%w: idleTimeoutSeconds is a whole number from %d to %d", kit.ErrInvalidRequest, protocol.SandboxIdleMin, protocol.SandboxIdleMax)
	}
	return nil
}

// CreateSandbox makes a sandbox, as a machine, and answers once its daemon has connected or
// after the wait. origin is where the request came to: what the daemon connects to, when the
// server was not told where it is reached.
func (s *MachineService) CreateSandbox(ctx context.Context, p protocol.Principal, req protocol.CreateSandboxRequest, origin string) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	idleTimeout := req.IdleTimeoutSeconds
	if idleTimeout == 0 {
		idleTimeout = protocol.SandboxIdleDefault
	}
	if err := checkIdle(idleTimeout); err != nil {
		return protocol.Machine{}, err
	}
	wait := protocol.SandboxWaitDefault
	if req.Wait != nil {
		wait = *req.Wait
	}
	if wait < 0 || wait > protocol.SandboxWaitMax {
		return protocol.Machine{}, fmt.Errorf("%w: wait is from 0 to %d seconds", kit.ErrInvalidRequest, protocol.SandboxWaitMax)
	}
	server := s.serverURL
	if server == "" {
		server = strings.TrimRight(origin, "/")
	}
	if server == "" {
		return protocol.Machine{}, fmt.Errorf("%w: this server does not know where a sandbox reaches it: start it with --public-url", kit.ErrUnavailable)
	}
	agents, err := s.resolveAgents(ctx, req.Agents)
	if err != nil {
		return protocol.Machine{}, err
	}
	acc, err := s.store.GetSandboxAccount(ctx, req.Account)
	if err != nil {
		return protocol.Machine{}, err
	}
	prov, ok := s.sandboxes.Get(acc.Provider)
	if !ok {
		return protocol.Machine{}, fmt.Errorf("%w: sandbox provider unavailable", kit.ErrUnavailable)
	}

	size, err := sizeOf(prov.Describe(), req.Size)
	if err != nil {
		return protocol.Machine{}, err
	}

	idHex, err := kit.RandomHex(13)
	if err != nil {
		return protocol.Machine{}, err
	}
	machineID := "mch_" + idHex
	name := strings.TrimSpace(req.Name)
	if name == "" {
		suffix, err := kit.RandomHex(4)
		if err != nil {
			return protocol.Machine{}, err
		}
		name = "sandbox-" + suffix
	} else if !kit.IsValidSlug(name) {
		return protocol.Machine{}, fmt.Errorf("%w: invalid sandbox name %q", kit.ErrInvalidRequest, req.Name)
	}

	var tplID *string
	var provTplID string
	if req.Template != "" {
		tpl, err := s.store.GetSandboxTemplate(ctx, acc.ID, req.Template)
		if err != nil {
			return protocol.Machine{}, err
		}
		// One being rebuilt still has the snapshot it had.
		if tpl.ProviderTemplateID == nil || (tpl.Status != "ready" && tpl.Status != "building") {
			if tpl.Status == "building" {
				return protocol.Machine{}, fmt.Errorf("%w: the template %s is still being built", kit.ErrConflict, tpl.Name)
			}
			return protocol.Machine{}, fmt.Errorf("%w: the template %s failed to build: build it again", kit.ErrConflict, tpl.Name)
		}
		id := tpl.ID
		tplID = &id
		provTplID = *tpl.ProviderTemplateID
	} else {
		// What it is made from has the daemon in it: the account's base.
		base, err := s.baseTemplate(ctx, prov, *acc)
		if err != nil {
			return protocol.Machine{}, err
		}
		id := base.ID
		tplID = &id
		provTplID = *base.ProviderTemplateID
	}

	rawTok, err := kit.RandomHex(24)
	if err != nil {
		return protocol.Machine{}, err
	}
	now := s.now()
	exp := now.Add(enrolTokenTTL).UnixMilli()
	rec := MachineRecord{
		ID:             machineID,
		Name:           name,
		Kind:           protocol.MachineSandbox,
		Agents:         agents,
		EnrolTokenHash: kit.HashToken(rawTok),
		EnrolExpiresAt: &exp,
		Sandbox: &protocol.SandboxDetails{
			Account:            acc.ID,
			Provider:           acc.Provider,
			Template:           tplID,
			Size:               size,
			IdleTimeoutSeconds: idleTimeout,
			State:              protocol.SandboxStarting,
		},
		CreatedAt:      now.UnixMilli(),
		LastActivityAt: now.UnixMilli(),
	}
	if err := s.store.CreateMachine(ctx, rec); err != nil {
		return protocol.Machine{}, err
	}

	// Its idle time starts when the provider handles the create: one counted from before is never later.
	asked := s.now()
	provSandboxID, err := prov.Create(ctx, SandboxCreateParams{
		MachineID:          machineID,
		AccountID:          acc.ID,
		Name:               name,
		TemplateID:         provTplID,
		Size:               size,
		IdleTimeoutSeconds: idleTimeout,
		IdempotencyKey:     machineID,
		Labels: map[string]string{
			LabelMachine: machineID,
			LabelAccount: acc.ID,
		},
		Provision: SandboxProvisionPayload{
			ServerURL: server,
			MachineID: machineID,
			Token:     rawTok,
		},
		APIKey: s.openSandboxKey(acc.SealedAPIKey),
		Config: acc.Config,
	})
	if err != nil {
		// The machine never had a sandbox. If the provider made one all the same, and its answer
		// was lost, it is found by its label and deleted; nothing can enrol as it either way: what
		// it would enrol with goes with the machine.
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		s.deleteLeftovers(cleanCtx, prov, *acc, s.openSandboxKey(acc.SealedAPIKey), LabelMachine, machineID)
		cancel()
		_ = s.store.DeleteMachine(ctx, machineID)
		return protocol.Machine{}, fmt.Errorf("%w: %v", kit.ErrSandboxProviderError, err)
	}

	// One removed while it was being made has its sandbox deleted with it.
	// What its daemon wrote of it meanwhile (its enrolment, that it is online) is kept.
	s.stateMu.Lock()
	latest, gone := s.store.GetMachine(ctx, machineID)
	if gone == nil && latest.Sandbox != nil {
		latest.Sandbox.ProviderSandboxID = &provSandboxID
		latest.Sandbox.State = protocol.SandboxRunning
		_ = s.store.UpdateMachine(ctx, *latest)
	}
	s.stateMu.Unlock()
	if errors.Is(gone, kit.ErrNotFound) {
		_ = prov.Delete(context.WithoutCancel(ctx), s.openSandboxKey(acc.SealedAPIKey), acc.Config, provSandboxID)
		return protocol.Machine{}, fmt.Errorf("%w: the sandbox was removed while it was being made", kit.ErrNotFound)
	}
	s.setDeadline(machineID, asked.Add(time.Duration(idleTimeout)*time.Second))

	if wait > 0 && s.transport != nil {
		waitCtx, cancel := context.WithTimeout(ctx, time.Duration(wait)*time.Second)
		defer cancel()
		_ = s.transport.WaitOnline(waitCtx, machineID, time.Time{})
	}
	if refreshed, err := s.store.GetMachine(ctx, machineID); err == nil {
		rec = *refreshed
	}
	return s.toMachineDTO(rec), nil
}

// StartSandbox has a sandbox up, as a command would: started when it sleeps, and waited for.
func (s *MachineService) StartSandbox(ctx context.Context, p protocol.Principal, idOrName string) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.Machine{}, err
	}
	if rec.Kind != protocol.MachineSandbox || rec.Sandbox == nil {
		return protocol.Machine{}, fmt.Errorf("%w: start is only supported for sandbox machines", kit.ErrConflict)
	}
	if rec.Sandbox.ProviderSandboxID == nil {
		return protocol.Machine{}, fmt.Errorf("%w: the sandbox is still being made", kit.ErrConflict)
	}
	if err := s.wakeSandbox(ctx, rec); err != nil {
		return protocol.Machine{}, err
	}
	refreshed, _ := s.store.GetMachine(ctx, rec.ID)
	if refreshed != nil {
		rec = refreshed
	}
	return s.toMachineDTO(*rec), nil
}

func (s *MachineService) StopSandbox(ctx context.Context, p protocol.Principal, idOrName string) (protocol.Machine, error) {
	if !p.CanEngine(protocol.PermMachinesManage) {
		return protocol.Machine{}, fmt.Errorf("%w: requires machines:manage permission", kit.ErrForbidden)
	}
	rec, err := s.store.GetMachine(ctx, idOrName)
	if err != nil {
		return protocol.Machine{}, err
	}
	if rec.Kind != protocol.MachineSandbox || rec.Sandbox == nil {
		return protocol.Machine{}, fmt.Errorf("%w: stop is only supported for sandbox machines", kit.ErrConflict)
	}
	if rec.Sandbox.ProviderSandboxID != nil {
		prov, acc, key, err := s.sandboxAccount(ctx, rec.Sandbox.Account)
		if err != nil {
			return protocol.Machine{}, err
		}
		err = s.exclusive(rec.ID, func() error { return s.stopSandboxLocked(ctx, prov, acc, key, rec) })
		if err != nil && !errors.Is(err, ErrSandboxGone) {
			return protocol.Machine{}, fmt.Errorf("%w: %v", kit.ErrSandboxProviderError, err)
		}
	}
	refreshed, _ := s.store.GetMachine(ctx, rec.ID)
	if refreshed != nil {
		rec = refreshed
	}
	return s.toMachineDTO(*rec), nil
}
