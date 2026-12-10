package ops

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

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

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

// OpsService implements Usage & Stats, Immutable Audit Logging, Retention, and Self-Updates.
type OpsService struct {
	store     Store
	sealer    kit.Sealer
	transport MachineOnlineChecker
	releases  ReleaseFeed
	// releasesFailed is why the releases were last not read: "" when they were.
	releasesMu     sync.Mutex
	releasesFailed string
	binaries       kit.MachineBinaryProvider
	updater        UpdaterBridge
	deleteActor    func(ctx context.Context, actorID string) error
	onModelUsage   func(rec kit.UsageCallRecord)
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
func (s *OpsService) SetModelUsageHook(fn func(rec kit.UsageCallRecord)) { s.onModelUsage = fn }

var (
	_ kit.AuditRecorder = (*OpsService)(nil)
	_ kit.UsageRecorder = (*OpsService)(nil)
)

// NewOpsService constructs an OpsService.
func NewOpsService(
	store Store,
	sealer kit.Sealer,
	transport MachineOnlineChecker,
	releases ReleaseFeed,
	binaries kit.MachineBinaryProvider,
	now func() time.Time,
) *OpsService {
	if now == nil {
		now = time.Now
	}
	return &OpsService{
		store:     store,
		sealer:    sealer,
		transport: transport,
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
	idHex, err := kit.RandomHex(13)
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
		return protocol.AuditEventListResponse{}, fmt.Errorf("%w: requires audit:read permission", kit.ErrForbidden)
	}
	limit = kit.ClampLimit(limit)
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

func (s *OpsService) RecordUsage(ctx context.Context, rec kit.UsageCallRecord) error {
	if rec.ID == "" {
		idHex, err := kit.RandomHex(13)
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

func (s *OpsService) QueryUsage(ctx context.Context, p protocol.Principal, filter kit.UsageFilter, by, split, tz string) (protocol.UsageReport, error) {
	scoped, err := s.enforceUsageScope(ctx, p, filter)
	if err != nil {
		return protocol.UsageReport{}, err
	}
	if by != "" && !isValidUsageDim(by) {
		return protocol.UsageReport{}, fmt.Errorf("%w: invalid usage group dimension %q", kit.ErrInvalidRequest, by)
	}
	if split != "" {
		if by == "" {
			return protocol.UsageReport{}, fmt.Errorf("%w: split requires by dimension", kit.ErrInvalidRequest)
		}
		if !isValidUsageDim(split) {
			return protocol.UsageReport{}, fmt.Errorf("%w: invalid usage split dimension %q", kit.ErrInvalidRequest, split)
		}
	}
	loc := time.UTC
	if strings.TrimSpace(tz) != "" {
		loaded, err := time.LoadLocation(strings.TrimSpace(tz))
		if err != nil {
			return protocol.UsageReport{}, fmt.Errorf("%w: invalid tz %q", kit.ErrInvalidRequest, tz)
		}
		loc = loaded
	}

	return s.aggregateUsageStream(ctx, scoped, by, split, loc)
}

func (s *OpsService) ListUsageCalls(ctx context.Context, p protocol.Principal, filter kit.UsageFilter, limit int, cursor string) (protocol.UsageCallListResponse, error) {
	scoped, err := s.enforceUsageScope(ctx, p, filter)
	if err != nil {
		return protocol.UsageCallListResponse{}, err
	}
	limit = kit.ClampLimit(limit)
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
	actor, err := s.store.OpsLookupActor(ctx, actorID)
	if err != nil {
		// Even if actor was deleted, owner or engine key with usage:read can query historical usage by ID!
		if errors.Is(err, kit.ErrNotFound) && p.CanEngine(protocol.PermUsageRead) {
			return s.QueryUsage(ctx, p, kit.UsageFilter{Actor: actorID}, "", "", "")
		}
		return protocol.UsageReport{}, err
	}
	agent, err := s.store.OpsLookupAgent(ctx, actor.AgentID)
	if err != nil {
		return protocol.UsageReport{}, err
	}
	if !kit.CanActorByAgent(p, protocol.PermUsageRead, agent.ID, agent.Name, actor.ID) {
		return protocol.UsageReport{}, fmt.Errorf("%w: requires usage:read permission for this actor", kit.ErrForbidden)
	}
	return s.aggregateUsageStream(ctx, kit.UsageFilter{Actor: actor.ID}, "", "", time.UTC)
}

func (s *OpsService) enforceUsageScope(ctx context.Context, p protocol.Principal, filter kit.UsageFilter) (kit.UsageFilter, error) {
	if p.Kind == protocol.PrincipalOwner {
		return s.resolveUsageFilterNames(ctx, filter), nil
	}
	if p.Kind != protocol.PrincipalKey || p.Scope == nil {
		return kit.UsageFilter{}, fmt.Errorf("%w: authentication required", kit.ErrUnauthorized)
	}
	if !slices.Contains(p.Permissions, protocol.PermUsageRead) {
		return kit.UsageFilter{}, fmt.Errorf("%w: requires usage:read permission", kit.ErrForbidden)
	}
	resolved := s.resolveUsageFilterNames(ctx, filter)
	switch p.Scope.Kind {
	case protocol.ScopeEngine:
		return resolved, nil
	case protocol.ScopeAgent:
		scopeAgentID := p.Scope.Agent
		if ag, err := s.store.OpsLookupAgent(ctx, scopeAgentID); err == nil {
			scopeAgentID = ag.ID
		}
		if resolved.Agent != "" && resolved.Agent != scopeAgentID && resolved.Agent != p.Scope.Agent {
			return kit.UsageFilter{}, fmt.Errorf("%w: key is scoped to agent %q", kit.ErrForbidden, p.Scope.Agent)
		}
		resolved.Agent = scopeAgentID
		return resolved, nil
	case protocol.ScopeActor:
		if resolved.Actor != "" && resolved.Actor != p.Scope.Actor {
			return kit.UsageFilter{}, fmt.Errorf("%w: key is scoped to actor %q", kit.ErrForbidden, p.Scope.Actor)
		}
		if resolved.Root != "" && resolved.Root != p.Scope.Actor {
			return kit.UsageFilter{}, fmt.Errorf("%w: key is scoped to actor %q", kit.ErrForbidden, p.Scope.Actor)
		}
		// Actor key can view its actor and subagents (which share Root == actorID).
		if resolved.Actor == "" {
			resolved.Root = p.Scope.Actor
		}
		return resolved, nil
	default:
		return kit.UsageFilter{}, fmt.Errorf("%w: unsupported key scope", kit.ErrForbidden)
	}
}

func (s *OpsService) resolveUsageFilterNames(ctx context.Context, f kit.UsageFilter) kit.UsageFilter {
	if f.Agent != "" {
		if ag, err := s.store.OpsLookupAgent(ctx, f.Agent); err == nil {
			f.Agent = ag.ID
		}
	}
	if f.Account != "" {
		if accID, err := s.store.OpsResolveAccountByName(ctx, f.Account); err == nil {
			f.Account = accID
		}
	}
	return f
}

// --- Live Engine Stats ([SRV-016]) ---

func (s *OpsService) GetStats(ctx context.Context, p protocol.Principal) (protocol.EngineStats, error) {
	if !p.CanEngine(protocol.PermUsageRead) && !p.CanEngine(protocol.PermOpsManage) {
		return protocol.EngineStats{}, fmt.Errorf("%w: requires usage:read or ops:manage permission", kit.ErrForbidden)
	}

	agents, err := s.store.OpsListAgents(ctx)
	if err != nil {
		return protocol.EngineStats{}, err
	}
	agentNames := make(map[string]string, len(agents))
	for _, a := range agents {
		agentNames[a.ID] = a.Name
	}

	actors, err := s.store.OpsListActors(ctx)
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

	machines, err := s.store.OpsListMachines(ctx)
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

// --- Self-Updates ([SRV-021]; downloads: machines/api.md) ---

func (s *OpsService) GetUpdates(ctx context.Context, p protocol.Principal, refresh bool) (protocol.UpdatesResponse, error) {
	if !p.CanEngine(protocol.PermOpsManage) {
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: requires ops:manage permission", kit.ErrForbidden)
	}
	state, err := s.store.GetUpdateState(ctx)
	if err != nil && !errors.Is(err, kit.ErrNotFound) {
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
		rels, fetchErr := s.releases.Fetch(ctx, protocol.Channel)
		s.releasesMu.Lock()
		// Re-read the latest persisted state so a concurrent RequestUpdate/CancelUpdate
		// executed while Fetch was in flight is never overwritten.
		latest, getErr := s.store.GetUpdateState(ctx)
		if getErr != nil && !errors.Is(getErr, kit.ErrNotFound) {
			s.releasesMu.Unlock()
			return protocol.UpdatesResponse{}, getErr
		}
		if latest == nil {
			latest = &UpdateStateRecord{Releases: []protocol.ReleaseInfo{}}
		}
		if fetchErr != nil {
			s.releasesFailed = fetchErr.Error()
		} else {
			s.releasesFailed = ""
			latest.Releases = rels
		}
		latest.CheckedAt = &nowMs
		putErr := s.store.PutUpdateState(ctx, *latest)
		s.releasesMu.Unlock()
		if putErr != nil {
			return protocol.UpdatesResponse{}, putErr
		}
		state = latest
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
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: requires ops:manage permission", kit.ErrForbidden)
	}
	if s.updater != nil {
		if st := s.updater.Status(); st != nil && st.State == "updating" {
			return protocol.UpdatesResponse{}, fmt.Errorf("%w: updater is currently applying an update", kit.ErrConflict)
		}
	}
	version := strings.TrimSpace(req.Version)
	if version == "" {
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: version is required", kit.ErrInvalidRequest)
	}
	state, err := s.store.GetUpdateState(ctx)
	if err != nil && !errors.Is(err, kit.ErrNotFound) {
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
			s.releasesMu.Lock()
			s.releasesFailed = ""
			s.releasesMu.Unlock()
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
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: release %q not found in channel %q", kit.ErrNotFound, version, protocol.Channel)
	}
	rec := protocol.UpdateRequestRecord{
		Version:     version,
		RequestedAt: s.now().UnixMilli(),
		ScheduledAt: req.ScheduledAt,
		Status:      "pending",
	}
	if s.updater != nil {
		if err := s.updater.WriteRequest(rec); err != nil {
			return protocol.UpdatesResponse{}, fmt.Errorf("%w: write updater request: %v", kit.ErrUnavailable, err)
		}
	}
	s.releasesMu.Lock()
	latest, getErr := s.store.GetUpdateState(ctx)
	if getErr != nil && !errors.Is(getErr, kit.ErrNotFound) {
		s.releasesMu.Unlock()
		return protocol.UpdatesResponse{}, getErr
	}
	if latest == nil {
		latest = state
	} else if len(latest.Releases) == 0 && len(state.Releases) > 0 {
		latest.Releases = state.Releases
		latest.CheckedAt = state.CheckedAt
	}
	latest.Request = &rec
	putErr := s.store.PutUpdateState(ctx, *latest)
	s.releasesMu.Unlock()
	if putErr != nil {
		return protocol.UpdatesResponse{}, putErr
	}
	state = latest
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
		return protocol.UpdatesResponse{}, fmt.Errorf("%w: requires ops:manage permission", kit.ErrForbidden)
	}
	if s.updater != nil {
		if st := s.updater.Status(); st != nil && st.State == "updating" {
			return protocol.UpdatesResponse{}, fmt.Errorf("%w: updater is currently applying an update", kit.ErrConflict)
		}
		_ = s.updater.CancelRequest()
	}
	s.releasesMu.Lock()
	state, err := s.store.GetUpdateState(ctx)
	if err != nil && !errors.Is(err, kit.ErrNotFound) {
		s.releasesMu.Unlock()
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
	putErr := s.store.PutUpdateState(ctx, *state)
	s.releasesMu.Unlock()
	if putErr != nil {
		return protocol.UpdatesResponse{}, putErr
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
			deletedInBatch := 0
			for _, id := range ids {
				if s.deleteActor != nil {
					if err := s.deleteActor(ctx, id); err == nil {
						res.ArchivedActors++
						deletedInBatch++
					}
				} else if err := s.store.DeleteActor(ctx, id); err == nil {
					res.ArchivedActors++
					deletedInBatch++
				}
			}
			seen += len(ids)
			if len(ids) < batchSize || deletedInBatch == 0 {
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
		return nil, "", fmt.Errorf("%w: machine binary downloads unavailable", kit.ErrNotFound)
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

func usageDimKey(c kit.UsageCallRecord, dim string, loc *time.Location) string {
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

func addUsageToTotals(t *protocol.UsageTotals, c kit.UsageCallRecord) {
	t.Calls++
	if c.Failed {
		t.FailedCalls++
	}
	t.TotalInput += c.TotalInput
	t.Input += c.Input
	t.CacheRead += c.CacheRead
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

const usageAggregatePageSize = 5000

type usageBucket struct {
	totals protocol.UsageTotals
	splits map[string]*protocol.UsageTotals
}

type usageAggregator struct {
	by     string
	split  string
	loc    *time.Location
	totals protocol.UsageTotals
	groups map[string]*usageBucket
}

func newUsageAggregator(by, split string, loc *time.Location) *usageAggregator {
	a := &usageAggregator{by: by, split: split, loc: loc}
	if by != "" {
		a.groups = make(map[string]*usageBucket)
	}
	return a
}

func (a *usageAggregator) add(c kit.UsageCallRecord) {
	addUsageToTotals(&a.totals, c)
	if a.by == "" {
		return
	}
	k := usageDimKey(c, a.by, a.loc)
	b := a.groups[k]
	if b == nil {
		b = &usageBucket{}
		if a.split != "" {
			b.splits = make(map[string]*protocol.UsageTotals)
		}
		a.groups[k] = b
	}
	addUsageToTotals(&b.totals, c)
	if a.split != "" {
		sk := usageDimKey(c, a.split, a.loc)
		st := b.splits[sk]
		if st == nil {
			st = &protocol.UsageTotals{}
			b.splits[sk] = st
		}
		addUsageToTotals(st, c)
	}
}

func (a *usageAggregator) finish() protocol.UsageReport {
	rep := protocol.UsageReport{By: a.by, Split: a.split, Totals: a.totals}
	if a.by == "" {
		return rep
	}
	keys := make([]string, 0, len(a.groups))
	for k := range a.groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rep.Groups = make([]protocol.UsageGroup, 0, len(keys))
	for _, k := range keys {
		b := a.groups[k]
		g := protocol.UsageGroup{Key: k, Totals: b.totals}
		if a.split != "" {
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
	return rep
}

func (s *OpsService) aggregateUsageStream(ctx context.Context, filter kit.UsageFilter, by, split string, loc *time.Location) (protocol.UsageReport, error) {
	agg := newUsageAggregator(by, split, loc)
	cursor := ""
	for {
		calls, next, err := s.store.ListUsageCalls(ctx, filter, usageAggregatePageSize, cursor)
		if err != nil {
			return protocol.UsageReport{}, err
		}
		for _, c := range calls {
			agg.add(c)
		}
		if next == nil || *next == "" || *next == cursor {
			break
		}
		cursor = *next
	}
	return agg.finish(), nil
}

// EstimateModelCost is a call's cost as its provider worked it out from its model's price, and
// where it came from. Nil when the provider could not price it. A plan's
// call has a cost too: what the same call through the API would.
func EstimateModelCost(u protocol.Usage) (*float64, *string) {
	if u.Cost == nil {
		return nil, nil
	}
	v := u.Cost.USD
	src := string(u.Cost.Source)
	if src == "" {
		src = string(protocol.CostReported)
	}
	return &v, &src
}

// --- DTO conversions ---

func toUsageCallDTO(r kit.UsageCallRecord) protocol.UsageCall {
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
		CacheRead:   r.CacheRead,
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
