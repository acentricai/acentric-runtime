package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// UpdaterBridge coordinates update requests and live status with an external updater sidecar ([SRV-029]).
type UpdaterBridge interface {
	Status() *protocol.UpdaterStatus
	WriteRequest(req protocol.UpdateRequestRecord) error
	CancelRequest() error
}

// RetentionPolicy defines how long archived actors, audit events, and usage calls are kept ([SRV-026]).
type RetentionPolicy struct {
	ArchivedActorTTL time.Duration
	AuditTTL         time.Duration
	UsageTTL         time.Duration
}

// RetentionResult reports how many rows each retention pass removed.
type RetentionResult struct {
	ExpiredSessions int `json:"expiredSessions"`
	ArchivedActors  int `json:"archivedActors"`
	AuditEvents     int `json:"auditEvents"`
	UsageCalls      int `json:"usageCalls"`
}

// OpsService implements Usage & Stats, Immutable Audit Logging, Backups, Retention, and Self-Updates.
type OpsService struct {
	store     Store
	sealer    Sealer
	transport MachineTransport
	backups   BackupExecutor
	releases  ReleaseFeed
	// releasesFailed is why the releases were last not read: "" when they were.
	releasesMu     sync.Mutex
	releasesFailed string
	binaries       MachineBinaryProvider
	updater        UpdaterBridge
	deleteActor    func(ctx context.Context, actorID string) error
	onModelUsage   func(rec UsageCallRecord)
	startedAt      time.Time
	now            func() time.Time
}

// SetUpdater attaches an external updater sidecar folder bridge ([SRV-029]).
func (s *OpsService) SetUpdater(u UpdaterBridge) { s.updater = u }

// SetActorDeleter attaches the actor deletion callback used by data retention sweeps ([SRV-026]).
func (s *OpsService) SetActorDeleter(fn func(ctx context.Context, actorID string) error) {
	s.deleteActor = fn
}

// SetModelUsageHook registers an optional metrics callback invoked on every recorded model call ([SRV-028]).
func (s *OpsService) SetModelUsageHook(fn func(rec UsageCallRecord)) { s.onModelUsage = fn }

var (
	_ AuditRecorder = (*OpsService)(nil)
	_ UsageRecorder = (*OpsService)(nil)
)

// NewOpsService constructs an OpsService.
func NewOpsService(
	store Store,
	sealer Sealer,
	transport MachineTransport,
	backups BackupExecutor,
	releases ReleaseFeed,
	binaries MachineBinaryProvider,
	now func() time.Time,
) *OpsService {
	if now == nil {
		now = time.Now
	}
	return &OpsService{
		store:     store,
		sealer:    sealer,
		transport: transport,
		backups:   backups,
		releases:  releases,
		binaries:  binaries,
		startedAt: now(),
		now:       now,
	}
}

// --- Audit Trail ([SRV-017], [SRV-018]) ---

// RecordAudit appends an immutable control-plane audit event (best-effort; never leaks secret values).
func (s *OpsService) RecordAudit(ctx context.Context, p protocol.Principal, action, resType, resID, resName string, details map[string]any) {
	if s == nil || s.store == nil {
		return
	}
	idHex, err := randomHex(13)
	if err != nil {
		return
	}
	ap := protocol.AuditPrincipal{Kind: p.Kind}
	if p.Kind == protocol.PrincipalOwner {
		ap.Email = p.Email
	} else if p.Kind == protocol.PrincipalKey {
		ap.ID = p.ID
		ap.Name = p.Name
	}
	var rawDetails json.RawMessage
	if len(details) > 0 {
		rawDetails, _ = json.Marshal(details)
	}
	_ = s.store.AppendAuditEvent(ctx, AuditEventRecord{
		ID:        "aud_" + idHex,
		At:        s.now().UnixMilli(),
		Principal: ap,
		Action:    action,
		Resource: protocol.AuditResource{
			Type: resType,
			ID:   resID,
			Name: resName,
		},
		Details: rawDetails,
	})
}

func (s *OpsService) ListAuditEvents(ctx context.Context, p protocol.Principal, action, resource string, limit int, cursor string) (protocol.AuditEventListResponse, error) {
	if !p.CanEngine(protocol.PermAuditRead) {
		return protocol.AuditEventListResponse{}, fmt.Errorf("%w: requires audit:read permission", ErrForbidden)
	}
	limit = clampLimit(limit)
	recs, next, err := s.store.ListAuditEvents(ctx, strings.TrimSpace(action), strings.TrimSpace(resource), limit, cursor)
	if err != nil {
		return protocol.AuditEventListResponse{}, err
	}
	items := make([]protocol.AuditEvent, 0, len(recs))
	for _, r := range recs {
		items = append(items, protocol.AuditEvent{
			ID:        r.ID,
			At:        r.At,
			Principal: r.Principal,
			Action:    r.Action,
			Resource:  r.Resource,
			Details:   r.Details,
		})
	}
	return protocol.AuditEventListResponse{Items: items, NextCursor: next}, nil
}

// --- Usage Tracking & Aggregation ([SRV-014], [SRV-015]) ---

func (s *OpsService) RecordUsage(ctx context.Context, rec UsageCallRecord) error {
	if rec.ID == "" {
		idHex, err := randomHex(13)
		if err != nil {
			return err
		}
		rec.ID = "usg_" + idHex
	}
	if rec.At == 0 {
		rec.At = s.now().UnixMilli()
	}
	if s.onModelUsage != nil {
		s.onModelUsage(rec)
	}
	return s.store.RecordUsageCall(ctx, rec)
}

func (s *OpsService) QueryUsage(ctx context.Context, p protocol.Principal, filter UsageFilter, by, split, tz string) (protocol.UsageReport, error) {
	scoped, err := s.enforceUsageScope(ctx, p, filter)
	if err != nil {
		return protocol.UsageReport{}, err
	}
	if by != "" && !isValidUsageDim(by) {
		return protocol.UsageReport{}, fmt.Errorf("%w: invalid usage group dimension %q", ErrInvalidRequest, by)
	}
	if split != "" {
		if by == "" {
			return protocol.UsageReport{}, fmt.Errorf("%w: split requires by dimension", ErrInvalidRequest)
		}
		if !isValidUsageDim(split) {
			return protocol.UsageReport{}, fmt.Errorf("%w: invalid usage split dimension %q", ErrInvalidRequest, split)
		}
	}
	loc := time.UTC
	if strings.TrimSpace(tz) != "" {
		loaded, err := time.LoadLocation(strings.TrimSpace(tz))
		if err != nil {
			return protocol.UsageReport{}, fmt.Errorf("%w: invalid tz %q", ErrInvalidRequest, tz)
		}
		loc = loaded
	}

	calls, _, err := s.store.ListUsageCalls(ctx, scoped, 100000, "")
	if err != nil {
		return protocol.UsageReport{}, err
	}
	return aggregateUsage(calls, by, split, loc), nil
}

func (s *OpsService) ListUsageCalls(ctx context.Context, p protocol.Principal, filter UsageFilter, limit int, cursor string) (protocol.UsageCallListResponse, error) {
	scoped, err := s.enforceUsageScope(ctx, p, filter)
	if err != nil {
		return protocol.UsageCallListResponse{}, err
	}
	limit = clampLimit(limit)
	recs, next, err := s.store.ListUsageCalls(ctx, scoped, limit, cursor)
	if err != nil {
		return protocol.UsageCallListResponse{}, err
	}
	items := make([]protocol.UsageCall, 0, len(recs))
	for _, r := range recs {
		items = append(items, toUsageCallDTO(r))
	}
	return protocol.UsageCallListResponse{Items: items, NextCursor: next}, nil
}

func (s *OpsService) GetActorUsage(ctx context.Context, p protocol.Principal, actorID string) (protocol.UsageReport, error) {
	actor, err := s.store.GetActor(ctx, actorID)
	if err != nil {
		// Even if actor was deleted, owner or engine key with usage:read can query historical usage by ID!
		if errors.Is(err, ErrNotFound) && p.CanEngine(protocol.PermUsageRead) {
			return s.QueryUsage(ctx, p, UsageFilter{Actor: actorID}, "", "", "")
		}
		return protocol.UsageReport{}, err
	}
	agent, err := s.store.GetAgent(ctx, actor.AgentID)
	if err != nil {
		return protocol.UsageReport{}, err
	}
	if !canActorByAgent(p, protocol.PermUsageRead, agent.ID, agent.Name, actor.ID) {
		return protocol.UsageReport{}, fmt.Errorf("%w: requires usage:read permission for this actor", ErrForbidden)
	}
	calls, _, err := s.store.ListUsageCalls(ctx, UsageFilter{Actor: actor.ID}, 100000, "")
	if err != nil {
		return protocol.UsageReport{}, err
	}
	return aggregateUsage(calls, "", "", time.UTC), nil
}

func (s *OpsService) enforceUsageScope(ctx context.Context, p protocol.Principal, filter UsageFilter) (UsageFilter, error) {
	if p.Kind == protocol.PrincipalOwner {
		return s.resolveUsageFilterNames(ctx, filter), nil
	}
	if p.Kind != protocol.PrincipalKey || p.Scope == nil {
		return UsageFilter{}, fmt.Errorf("%w: authentication required", ErrUnauthorized)
	}
	if !slices.Contains(p.Permissions, protocol.PermUsageRead) {
		return UsageFilter{}, fmt.Errorf("%w: requires usage:read permission", ErrForbidden)
	}
	resolved := s.resolveUsageFilterNames(ctx, filter)
	switch p.Scope.Kind {
	case protocol.ScopeEngine:
		return resolved, nil
	case protocol.ScopeAgent:
		scopeAgentID := p.Scope.Agent
		if ag, err := s.store.GetAgent(ctx, scopeAgentID); err == nil {
			scopeAgentID = ag.ID
		}
		if resolved.Agent != "" && resolved.Agent != scopeAgentID && resolved.Agent != p.Scope.Agent {
			return UsageFilter{}, fmt.Errorf("%w: key is scoped to agent %q", ErrForbidden, p.Scope.Agent)
		}
		resolved.Agent = scopeAgentID
		return resolved, nil
	case protocol.ScopeActor:
		if resolved.Actor != "" && resolved.Actor != p.Scope.Actor {
			return UsageFilter{}, fmt.Errorf("%w: key is scoped to actor %q", ErrForbidden, p.Scope.Actor)
		}
		if resolved.Root != "" && resolved.Root != p.Scope.Actor {
			return UsageFilter{}, fmt.Errorf("%w: key is scoped to actor %q", ErrForbidden, p.Scope.Actor)
		}
		// Actor key can view its actor and subagents (which share Root == actorID).
		if resolved.Actor == "" {
			resolved.Root = p.Scope.Actor
		}
		return resolved, nil
	default:
		return UsageFilter{}, fmt.Errorf("%w: unsupported key scope", ErrForbidden)
	}
}

func (s *OpsService) resolveUsageFilterNames(ctx context.Context, f UsageFilter) UsageFilter {
	if f.Agent != "" {
		if ag, err := s.store.GetAgent(ctx, f.Agent); err == nil {
			f.Agent = ag.ID
		}
	}
	if f.Account != "" {
		if acc, err := s.store.GetAccountByName(ctx, f.Account); err == nil {
			f.Account = acc.ID
		}
	}
	return f
}

// --- Live Engine Stats ([SRV-016]) ---

func (s *OpsService) GetStats(ctx context.Context, p protocol.Principal) (protocol.EngineStats, error) {
	if !p.CanEngine(protocol.PermUsageRead) && !p.CanEngine(protocol.PermOpsManage) {
		return protocol.EngineStats{}, fmt.Errorf("%w: requires usage:read or ops:manage permission", ErrForbidden)
	}

	agents, _, err := s.store.ListAgents(ctx, "", 1000, "")
	if err != nil {
		return protocol.EngineStats{}, err
	}
	agentNames := make(map[string]string, len(agents))
	for _, a := range agents {
		agentNames[a.ID] = a.Name
	}

	actors, _, err := s.store.ListActors(ctx, ActorListFilter{}, 10000, "")
	if err != nil {
		return protocol.EngineStats{}, err
	}
	var totalActors protocol.ActorCounts
	byAgentMap := make(map[string]*protocol.ActorCounts)
	for _, a := range actors {
		addActorStatus(&totalActors, a.Status)
		name := agentNames[a.AgentID]
		if name == "" {
			name = a.AgentID
		}
		c := byAgentMap[name]
		if c == nil {
			c = &protocol.ActorCounts{}
			byAgentMap[name] = c
		}
		addActorStatus(c, a.Status)
	}
	byAgent := make([]protocol.AgentActorCounts, 0, len(byAgentMap))
	for name, c := range byAgentMap {
		byAgent = append(byAgent, protocol.AgentActorCounts{Agent: name, Counts: *c})
	}
	sort.Slice(byAgent, func(i, j int) bool { return byAgent[i].Agent < byAgent[j].Agent })

	tasks, err := s.store.CountRunningTasksByKind(ctx)
	if err != nil {
		return protocol.EngineStats{}, err
	}

	machines, err := s.store.ListMachines(ctx, "", "", "")
	if err != nil {
		return protocol.EngineStats{}, err
	}
	var mCounts protocol.EngineMachineCounts
	for _, m := range machines {
		online := m.Online
		if s.transport != nil {
			online = s.transport.IsOnline(m.ID)
		}
		if m.Kind == protocol.MachineSandbox {
			mCounts.Sandbox.Total++
			if online {
				mCounts.Sandbox.Online++
			}
		} else {
			mCounts.Connected.Total++
			if online {
				mCounts.Connected.Online++
			}
		}
	}

	uptime := s.now().Sub(s.startedAt).Milliseconds()
	if uptime < 0 {
		uptime = 0
	}
	return protocol.EngineStats{
		Version:  protocol.Version,
		Channel:  protocol.Channel,
		UptimeMs: uptime,
		Actors:   totalActors,
		ByAgent:  byAgent,
		Tasks:    tasks,
		Machines: mCounts,
	}, nil
}

func addActorStatus(c *protocol.ActorCounts, st protocol.ActorStatus) {
	c.Total++
	switch st {
	case protocol.ActorWorking:
		c.Working++
	case protocol.ActorArchived:
		c.Archived++
	default:
		c.Idle++
	}
}

// --- Backups ([SRV-019], [SRV-020]) ---

func (s *OpsService) GetBackupSettings(ctx context.Context, p protocol.Principal) (protocol.BackupSettings, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.BackupSettings{}, fmt.Errorf("%w: requires ops:manage permission", ErrForbidden)
	}
	rec, err := s.store.GetBackupSettings(ctx)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return protocol.BackupSettings{Destination: "none"}, nil
		}
		return protocol.BackupSettings{}, err
	}
	return toBackupSettingsDTO(*rec), nil
}

func (s *OpsService) UpdateBackupSettings(ctx context.Context, p protocol.Principal, req protocol.UpdateBackupSettingsRequest) (protocol.BackupSettings, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.BackupSettings{}, fmt.Errorf("%w: requires ops:manage permission", ErrForbidden)
	}
	dest := strings.TrimSpace(req.Destination)
	if dest == "" {
		dest = "none"
	}
	if req.Cron != "" {
		if _, err := NextCronRun(req.Cron, req.TZ, s.now()); err != nil {
			return protocol.BackupSettings{}, fmt.Errorf("%w: invalid backup cron: %v", ErrInvalidRequest, err)
		}
	}
	if req.Retention < 0 {
		return protocol.BackupSettings{}, fmt.Errorf("%w: retention must be non-negative", ErrInvalidRequest)
	}

	existing, _ := s.store.GetBackupSettings(ctx)
	nowMs := s.now().UnixMilli()
	rec := BackupSettingsRecord{
		Destination: dest,
		Cron:        strings.TrimSpace(req.Cron),
		TZ:          strings.TrimSpace(req.TZ),
		Retention:   req.Retention,
		UpdatedAt:   nowMs,
	}

	var destCfg BackupDestConfig
	destCfg.Destination = dest

	switch dest {
	case "none":
	case "local":
		if req.Local == nil || strings.TrimSpace(req.Local.Dir) == "" {
			return protocol.BackupSettings{}, fmt.Errorf("%w: local.dir is required", ErrInvalidRequest)
		}
		rec.LocalDir = strings.TrimSpace(req.Local.Dir)
		destCfg.LocalDir = rec.LocalDir
	case "s3":
		if req.S3 == nil || strings.TrimSpace(req.S3.Bucket) == "" {
			return protocol.BackupSettings{}, fmt.Errorf("%w: s3.bucket is required", ErrInvalidRequest)
		}
		rec.S3Endpoint = strings.TrimSpace(req.S3.Endpoint)
		rec.S3Region = strings.TrimSpace(req.S3.Region)
		rec.S3Bucket = strings.TrimSpace(req.S3.Bucket)
		rec.S3Prefix = strings.TrimSpace(req.S3.Prefix)
		rec.S3AccessKeyID = strings.TrimSpace(req.S3.AccessKeyID)

		rawSecret := req.S3.SecretAccessKey
		if rawSecret != "" {
			sealed, err := s.sealer.Seal([]byte(rawSecret))
			if err != nil {
				return protocol.BackupSettings{}, err
			}
			rec.S3SealedSecret = sealed
		} else if existing != nil && len(existing.S3SealedSecret) > 0 {
			rec.S3SealedSecret = existing.S3SealedSecret
			if opened, err := s.sealer.Open(existing.S3SealedSecret); err == nil {
				rawSecret = string(opened)
			}
		} else {
			return protocol.BackupSettings{}, fmt.Errorf("%w: s3.secretAccessKey is required", ErrInvalidRequest)
		}
		destCfg.S3Endpoint = rec.S3Endpoint
		destCfg.S3Region = rec.S3Region
		destCfg.S3Bucket = rec.S3Bucket
		destCfg.S3Prefix = rec.S3Prefix
		destCfg.S3AccessKeyID = rec.S3AccessKeyID
		destCfg.S3SecretKey = protocol.NewSecret(rawSecret)
	default:
		return protocol.BackupSettings{}, fmt.Errorf("%w: destination must be none, local, or s3", ErrInvalidRequest)
	}

	if dest != "none" && s.backups != nil {
		if err := s.backups.Verify(ctx, destCfg); err != nil {
			return protocol.BackupSettings{}, fmt.Errorf("%w: backup destination check failed: %v", ErrProviderFailed, err)
		}
	}

	if err := s.store.PutBackupSettings(ctx, rec); err != nil {
		return protocol.BackupSettings{}, err
	}
	s.RecordAudit(ctx, p, "backups.settings.update", "backup_settings", "default", dest, map[string]any{
		"destination": dest,
		"cron":        rec.Cron,
		"retention":   rec.Retention,
	})
	return toBackupSettingsDTO(rec), nil
}

func (s *OpsService) TriggerBackup(ctx context.Context, p protocol.Principal) (protocol.Backup, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.Backup{}, fmt.Errorf("%w: requires ops:manage permission", ErrForbidden)
	}
	settings, err := s.store.GetBackupSettings(ctx)
	if err != nil || settings.Destination == "none" {
		return protocol.Backup{}, fmt.Errorf("%w: configure a backup destination first", ErrConflict)
	}
	if s.backups == nil {
		return protocol.Backup{}, fmt.Errorf("%w: backup executor unavailable", ErrUnavailable)
	}

	destCfg := BackupDestConfig{
		Destination:   settings.Destination,
		LocalDir:      settings.LocalDir,
		S3Endpoint:    settings.S3Endpoint,
		S3Region:      settings.S3Region,
		S3Bucket:      settings.S3Bucket,
		S3Prefix:      settings.S3Prefix,
		S3AccessKeyID: settings.S3AccessKeyID,
	}
	if len(settings.S3SealedSecret) > 0 {
		if raw, err := s.sealer.Open(settings.S3SealedSecret); err == nil {
			destCfg.S3SecretKey = protocol.NewSecret(string(raw))
		}
	}

	idHex, err := randomHex(13)
	if err != nil {
		return protocol.Backup{}, err
	}
	backupID := "bkp_" + idHex
	startedAt := s.now().UnixMilli()

	art, runErr := s.backups.Run(ctx, backupID, destCfg)
	finishedAt := s.now().UnixMilli()
	rec := BackupRecord{
		ID:          backupID,
		Destination: settings.Destination,
		Location:    art.Location,
		SizeBytes:   art.SizeBytes,
		SHA256:      art.SHA256,
		StartedAt:   startedAt,
		FinishedAt:  &finishedAt,
	}
	if runErr != nil {
		errMsg := runErr.Error()
		rec.Status = "failed"
		rec.Error = &errMsg
	} else {
		rec.Status = "ok"
	}
	if err := s.store.CreateBackup(ctx, rec); err != nil {
		return protocol.Backup{}, err
	}
	s.RecordAudit(ctx, p, "backups.create", "backup", rec.ID, rec.Destination, map[string]any{
		"status":    rec.Status,
		"sizeBytes": rec.SizeBytes,
	})
	if runErr != nil {
		return protocol.Backup{}, fmt.Errorf("%w: backup failed: %v", ErrProviderFailed, runErr)
	}

	// Prune excess archives beyond settings.Retention ([SRV-025]).
	if settings.Retention > 0 {
		if deleter, ok := s.backups.(BackupDeleter); ok {
			if history, lErr := s.store.ListBackups(ctx, 500); lErr == nil {
				kept := 0
				for _, b := range history {
					if b.Status != "ok" || b.Destination != settings.Destination {
						continue
					}
					kept++
					if kept > settings.Retention && b.Location != "" {
						_ = deleter.Delete(ctx, destCfg, b.Location)
					}
				}
			}
		}
	}

	return toBackupDTO(rec), nil
}

// TickScheduledBackups checks configured backup cron/tz and executes a backup when due ([SRV-025]).
func (s *OpsService) TickScheduledBackups(ctx context.Context) (bool, error) {
	settings, err := s.store.GetBackupSettings(ctx)
	if err != nil || settings == nil || settings.Destination == "none" || strings.TrimSpace(settings.Cron) == "" {
		return false, nil
	}
	now := s.now()
	ref := time.UnixMilli(settings.UpdatedAt)
	if history, err := s.store.ListBackups(ctx, 1); err == nil && len(history) > 0 {
		if history[0].StartedAt > settings.UpdatedAt {
			ref = time.UnixMilli(history[0].StartedAt)
		}
	}
	nextDue, err := NextCronRun(settings.Cron, settings.TZ, ref)
	if err != nil {
		return false, err
	}
	if nextDue.After(now) {
		return false, nil
	}
	_, err = s.TriggerBackup(ctx, protocol.Principal{Kind: protocol.PrincipalOwner})
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *OpsService) ListBackups(ctx context.Context, p protocol.Principal) (protocol.BackupsResponse, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.BackupsResponse{}, fmt.Errorf("%w: requires ops:manage permission", ErrForbidden)
	}
	recs, err := s.store.ListBackups(ctx, 100)
	if err != nil {
		return protocol.BackupsResponse{}, err
	}
	items := make([]protocol.Backup, 0, len(recs))
	for _, r := range recs {
		items = append(items, toBackupDTO(r))
	}
	var last *protocol.Backup
	if len(items) > 0 {
		c := items[0]
		last = &c
	}
	return protocol.BackupsResponse{Items: items, Last: last}, nil
}

// --- Self-Updates ([SRV-021], [SRV-022]) ---

func (s *OpsService) GetUpdates(ctx context.Context, p protocol.Principal, refresh bool) (protocol.UpdatesResponse, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: requires ops:manage permission", ErrForbidden)
	}
	state, err := s.store.GetUpdateState(ctx)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return protocol.UpdatesResponse{}, err
	}
	if state == nil {
		state = &UpdateStateRecord{Releases: []protocol.ReleaseInfo{}}
	}

	// Asked again every few hours while someone looks, and now when asked to, but not more than
	// once a minute. What was read before stays when they cannot be read now.
	nowMs := s.now().UnixMilli()
	stale := state.CheckedAt == nil || nowMs-*state.CheckedAt >= releasesFreshMs
	again := refresh && (state.CheckedAt == nil || nowMs-*state.CheckedAt >= releasesAgainMs)
	if (stale || again) && s.releases != nil {
		rels, err := s.releases.Fetch(ctx, protocol.Channel)
		s.releasesMu.Lock()
		if err != nil {
			s.releasesFailed = err.Error()
		} else {
			s.releasesFailed = ""
			state.Releases = rels
		}
		s.releasesMu.Unlock()
		state.CheckedAt = &nowMs
		if err := s.store.PutUpdateState(ctx, *state); err != nil {
			return protocol.UpdatesResponse{}, err
		}
	}
	res := toUpdatesDTO(*state)
	s.releasesMu.Lock()
	switch {
	case s.releases == nil:
		res.Check = "off"
	case s.releasesFailed != "":
		res.Check = "failed"
		failed := s.releasesFailed
		res.Error = &failed
	default:
		res.Check = "ok"
	}
	s.releasesMu.Unlock()
	if s.updater != nil {
		res.Updater = s.updater.Status()
	}
	return res, nil
}

func (s *OpsService) RequestUpdate(ctx context.Context, p protocol.Principal, req protocol.RequestUpdateBody) (protocol.UpdatesResponse, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: requires ops:manage permission", ErrForbidden)
	}
	if s.updater != nil {
		if st := s.updater.Status(); st != nil && st.State == "updating" {
			return protocol.UpdatesResponse{}, fmt.Errorf("%w: updater is currently applying an update", ErrConflict)
		}
	}
	version := strings.TrimSpace(req.Version)
	if version == "" {
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: version is required", ErrInvalidRequest)
	}
	state, err := s.store.GetUpdateState(ctx)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return protocol.UpdatesResponse{}, err
	}
	if state == nil {
		state = &UpdateStateRecord{Releases: []protocol.ReleaseInfo{}}
	}
	if len(state.Releases) == 0 && s.releases != nil {
		if rels, err := s.releases.Fetch(ctx, protocol.Channel); err == nil {
			nowMs := s.now().UnixMilli()
			state.CheckedAt = &nowMs
			state.Releases = rels
		}
	}
	found := false
	for _, r := range state.Releases {
		if r.Version == version {
			found = true
			break
		}
	}
	if !found {
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: release %q not found in channel %q", ErrNotFound, version, protocol.Channel)
	}
	rec := protocol.UpdateRequestRecord{
		Version:     version,
		RequestedAt: s.now().UnixMilli(),
		ScheduledAt: req.ScheduledAt,
		Status:      "pending",
	}
	if s.updater != nil {
		if err := s.updater.WriteRequest(rec); err != nil {
			return protocol.UpdatesResponse{}, fmt.Errorf("%w: write updater request: %v", ErrUnavailable, err)
		}
	}
	state.Request = &rec
	if err := s.store.PutUpdateState(ctx, *state); err != nil {
		return protocol.UpdatesResponse{}, err
	}
	s.RecordAudit(ctx, p, "updates.request", "server", version, version, map[string]any{
		"scheduledAt": req.ScheduledAt,
	})
	res := toUpdatesDTO(*state)
	if s.updater != nil {
		res.Updater = s.updater.Status()
	}
	return res, nil
}

func (s *OpsService) CancelUpdate(ctx context.Context, p protocol.Principal) (protocol.UpdatesResponse, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: requires ops:manage permission", ErrForbidden)
	}
	if s.updater != nil {
		if st := s.updater.Status(); st != nil && st.State == "updating" {
			return protocol.UpdatesResponse{}, fmt.Errorf("%w: updater is currently applying an update", ErrConflict)
		}
		_ = s.updater.CancelRequest()
	}
	state, err := s.store.GetUpdateState(ctx)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return protocol.UpdatesResponse{}, err
	}
	if state == nil {
		state = &UpdateStateRecord{Releases: []protocol.ReleaseInfo{}}
	}
	prevVer := ""
	if state.Request != nil {
		prevVer = state.Request.Version
	}
	state.Request = nil
	if err := s.store.PutUpdateState(ctx, *state); err != nil {
		return protocol.UpdatesResponse{}, err
	}
	s.RecordAudit(ctx, p, "updates.cancel", "server", prevVer, prevVer, nil)
	res := toUpdatesDTO(*state)
	if s.updater != nil {
		res.Updater = s.updater.Status()
	}
	return res, nil
}

// SweepRetention deletes expired sessions and prunes archived actors, audit events, and usage calls
// older than the configured policy TTLs, then reclaims SQLite space ([SRV-026]).
func (s *OpsService) SweepRetention(ctx context.Context, policy RetentionPolicy) (RetentionResult, error) {
	nowMs := s.now().UnixMilli()
	var res RetentionResult

	expired, err := s.store.DeleteExpiredSessions(ctx, nowMs)
	if err != nil {
		return res, err
	}
	res.ExpiredSessions = expired

	const batchSize = 500
	const maxPerRun = 50_000

	if policy.ArchivedActorTTL > 0 {
		cutoff := nowMs - policy.ArchivedActorTTL.Milliseconds()
		for seen := 0; seen < maxPerRun; {
			ids, err := s.store.ListArchivedActorsBefore(ctx, cutoff, batchSize)
			if err != nil {
				return res, err
			}
			for _, id := range ids {
				if s.deleteActor != nil {
					if err := s.deleteActor(ctx, id); err == nil {
						res.ArchivedActors++
					}
				} else if err := s.store.DeleteActor(ctx, id); err == nil {
					res.ArchivedActors++
				}
			}
			seen += len(ids)
			if len(ids) < batchSize {
				break
			}
		}
	}

	if policy.AuditTTL > 0 {
		cutoff := nowMs - policy.AuditTTL.Milliseconds()
		for res.AuditEvents < maxPerRun {
			n, err := s.store.PruneAuditEventsBefore(ctx, cutoff, batchSize)
			if err != nil {
				return res, err
			}
			res.AuditEvents += n
			if n < batchSize {
				break
			}
		}
	}

	if policy.UsageTTL > 0 {
		cutoff := nowMs - policy.UsageTTL.Milliseconds()
		for res.UsageCalls < maxPerRun {
			n, err := s.store.PruneUsageCallsBefore(ctx, cutoff, batchSize)
			if err != nil {
				return res, err
			}
			res.UsageCalls += n
			if n < batchSize {
				break
			}
		}
	}

	_ = s.store.ReclaimSpace(ctx)

	if res.ArchivedActors+res.AuditEvents+res.UsageCalls > 0 {
		s.RecordAudit(ctx, protocol.Principal{Kind: protocol.PrincipalOwner, Email: "system"}, "retention.removed", "server", "retention", "retention", map[string]any{
			"archivedActors": res.ArchivedActors,
			"auditEvents":    res.AuditEvents,
			"usageCalls":     res.UsageCalls,
		})
	}
	return res, nil
}

func (s *OpsService) GetMachineBinary(osName, arch string) ([]byte, string, error) {
	if s.binaries == nil {
		return nil, "", fmt.Errorf("%w: machine binary downloads unavailable", ErrNotFound)
	}
	return s.binaries.GetBinary(osName, arch)
}

// --- Pure Usage Aggregation & Pricing ---

func isValidUsageDim(d string) bool {
	switch d {
	case "agent", "actor", "root", "account", "provider", "model", "day", "hour", "failure", "kind", "version":
		return true
	default:
		return false
	}
}

func usageDimKey(c UsageCallRecord, dim string, loc *time.Location) string {
	switch dim {
	case "agent":
		return c.AgentID
	case "actor":
		return c.ActorID
	case "root":
		return c.RootActorID
	case "account":
		return c.AccountID
	case "provider":
		return c.Provider
	case "model":
		return c.Model
	case "kind":
		return c.Kind
	case "version":
		return strconv.Itoa(c.Version)
	case "failure":
		if c.Failure != nil {
			return string(*c.Failure)
		}
		return "none"
	case "day":
		return time.UnixMilli(c.At).In(loc).Format("2006-01-02")
	case "hour":
		return time.UnixMilli(c.At).In(loc).Format("2006-01-02T15:00")
	default:
		return ""
	}
}

func addUsageToTotals(t *protocol.UsageTotals, c UsageCallRecord) {
	t.Calls++
	if c.Failed {
		t.FailedCalls++
	}
	t.TotalInput += c.TotalInput
	t.Input += c.Input
	t.CachedInput += c.CachedInput
	t.CacheWrite += c.CacheWrite
	t.Output += c.Output
	t.Reasoning += c.Reasoning
	t.WebSearches += int64(c.WebSearches)
	t.DurationMs += c.DurationMs
	if c.Cost != nil {
		if t.Cost == nil {
			v := *c.Cost
			t.Cost = &v
		} else {
			*t.Cost += *c.Cost
		}
	}
}

func aggregateUsage(calls []UsageCallRecord, by, split string, loc *time.Location) protocol.UsageReport {
	rep := protocol.UsageReport{By: by, Split: split}
	type bucket struct {
		totals protocol.UsageTotals
		splits map[string]*protocol.UsageTotals
	}
	groups := make(map[string]*bucket)
	for _, c := range calls {
		addUsageToTotals(&rep.Totals, c)
		if by == "" {
			continue
		}
		k := usageDimKey(c, by, loc)
		b := groups[k]
		if b == nil {
			b = &bucket{splits: make(map[string]*protocol.UsageTotals)}
			groups[k] = b
		}
		addUsageToTotals(&b.totals, c)
		if split != "" {
			sk := usageDimKey(c, split, loc)
			st := b.splits[sk]
			if st == nil {
				st = &protocol.UsageTotals{}
				b.splits[sk] = st
			}
			addUsageToTotals(st, c)
		}
	}
	if by != "" {
		keys := make([]string, 0, len(groups))
		for k := range groups {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		rep.Groups = make([]protocol.UsageGroup, 0, len(keys))
		for _, k := range keys {
			b := groups[k]
			g := protocol.UsageGroup{Key: k, Totals: b.totals}
			if split != "" {
				skeys := make([]string, 0, len(b.splits))
				for sk := range b.splits {
					skeys = append(skeys, sk)
				}
				sort.Strings(skeys)
				g.Splits = make([]protocol.UsageGroup, 0, len(skeys))
				for _, sk := range skeys {
					g.Splits = append(g.Splits, protocol.UsageGroup{Key: sk, Totals: *b.splits[sk]})
				}
			}
			rep.Groups = append(rep.Groups, g)
		}
	}
	return rep
}

// EstimateModelCost returns (cost, source) given provider usage and credential kind.
func EstimateModelCost(model string, u protocol.Usage, credKind protocol.CredentialKind) (*float64, *string) {
	if credKind != protocol.CredentialAPIKey {
		return nil, nil
	}
	if u.Cost != nil {
		v := u.Cost.USD
		src := string(u.Cost.Source)
		if src == "" {
			src = string(protocol.CostReported)
		}
		return &v, &src
	}
	// Per-million-token pricing table for common models + deterministic fake models.
	type price struct{ inPerM, outPerM float64 }
	table := map[string]price{
		"claude-sonnet-4-6": {3.0, 15.0},
		"claude-opus-4-6":   {15.0, 75.0},
		"gpt-5":             {5.0, 15.0},
		"gpt-4.1":           {2.0, 8.0},
		"fake-default":      {1.0, 2.0},
		"fake-alt-default":  {2.0, 4.0},
	}
	p, ok := table[model]
	if !ok {
		return nil, nil
	}
	cost := (float64(u.Input)/1_000_000.0)*p.inPerM + (float64(u.Output)/1_000_000.0)*p.outPerM
	src := string(protocol.CostEstimated)
	return &cost, &src
}

// --- DTO conversions ---

func toUsageCallDTO(r UsageCallRecord) protocol.UsageCall {
	return protocol.UsageCall{
		ID:          r.ID,
		Actor:       r.ActorID,
		Root:        r.RootActorID,
		Agent:       r.AgentID,
		Version:     r.Version,
		Account:     r.AccountID,
		Provider:    r.Provider,
		Model:       r.Model,
		Kind:        r.Kind,
		Failed:      r.Failed,
		Failure:     r.Failure,
		TotalInput:  r.TotalInput,
		Input:       r.Input,
		CachedInput: r.CachedInput,
		CacheWrite:  r.CacheWrite,
		Output:      r.Output,
		Reasoning:   r.Reasoning,
		WebSearches: r.WebSearches,
		Cost:        r.Cost,
		CostSource:  r.CostSource,
		DurationMs:  r.DurationMs,
		At:          r.At,
	}
}

func toBackupSettingsDTO(r BackupSettingsRecord) protocol.BackupSettings {
	var updated *int64
	if r.UpdatedAt > 0 {
		u := r.UpdatedAt
		updated = &u
	}
	out := protocol.BackupSettings{
		Destination: r.Destination,
		Cron:        r.Cron,
		TZ:          r.TZ,
		Retention:   r.Retention,
		UpdatedAt:   updated,
	}
	if r.Destination == "local" {
		out.Local = &protocol.BackupLocalConfig{Dir: r.LocalDir}
	} else if r.Destination == "s3" {
		out.S3 = &protocol.BackupS3Config{
			Endpoint:     r.S3Endpoint,
			Region:       r.S3Region,
			Bucket:       r.S3Bucket,
			Prefix:       r.S3Prefix,
			AccessKeyID:  r.S3AccessKeyID,
			HasSecretKey: len(r.S3SealedSecret) > 0,
		}
	}
	return out
}

func toBackupDTO(r BackupRecord) protocol.Backup {
	return protocol.Backup{
		ID:          r.ID,
		Destination: r.Destination,
		Location:    r.Location,
		Status:      r.Status,
		SizeBytes:   r.SizeBytes,
		SHA256:      r.SHA256,
		Error:       r.Error,
		StartedAt:   r.StartedAt,
		FinishedAt:  r.FinishedAt,
	}
}

const (
	// releasesFreshMs is how long the releases read are taken as so.
	releasesFreshMs = 6 * 60 * 60 * 1000
	// releasesAgainMs is how soon after reading them they are read again when asked to.
	releasesAgainMs = 60 * 1000
)

func toUpdatesDTO(r UpdateStateRecord) protocol.UpdatesResponse {
	rels := r.Releases
	if rels == nil {
		rels = []protocol.ReleaseInfo{}
	}
	return protocol.UpdatesResponse{
		Version:   protocol.Version,
		Channel:   protocol.Channel,
		CheckedAt: r.CheckedAt,
		Releases:  rels,
		Request:   r.Request,
	}
}
