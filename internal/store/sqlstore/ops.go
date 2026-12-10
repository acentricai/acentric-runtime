package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/ops"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// --- Usage Calls ---

func (s *Store) RecordUsageCall(ctx context.Context, r kit.UsageCallRecord) error {
	var failure *string
	if r.Failure != nil {
		v := string(*r.Failure)
		failure = &v
	}
	failedInt := 0
	if r.Failed {
		failedInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO usage_calls (
			id, actor_id, root_actor_id, agent_id, version, account_id,
			provider, model, kind, failed, failure,
			total_input, input_tokens, cache_read, cache_write, output_tokens, reasoning,
			web_searches, cost, cost_source, duration_ms, at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.ActorID, r.RootActorID, r.AgentID, r.Version, r.AccountID,
		r.Provider, r.Model, r.Kind, failedInt, failure,
		r.TotalInput, r.Input, r.CacheRead, r.CacheWrite, r.Output, r.Reasoning,
		r.WebSearches, r.Cost, r.CostSource, r.DurationMs, r.At,
	)
	return err
}

func (s *Store) ListUsageCalls(ctx context.Context, f kit.UsageFilter, limit int, cursor string) ([]kit.UsageCallRecord, *string, error) {
	if limit <= 0 {
		limit = 50
	}
	var (
		where []string
		args  []any
	)
	if f.FromMs != nil {
		where = append(where, "at >= ?")
		args = append(args, *f.FromMs)
	}
	if f.ToMs != nil {
		where = append(where, "at <= ?")
		args = append(args, *f.ToMs)
	}
	if f.Agent != "" {
		where = append(where, "agent_id = ?")
		args = append(args, f.Agent)
	}
	if f.Actor != "" {
		where = append(where, "actor_id = ?")
		args = append(args, f.Actor)
	}
	if f.Root != "" {
		where = append(where, "root_actor_id = ?")
		args = append(args, f.Root)
	}
	if f.Account != "" {
		where = append(where, "account_id = ?")
		args = append(args, f.Account)
	}
	if f.Provider != "" {
		where = append(where, "provider = ?")
		args = append(args, f.Provider)
	}
	if f.Model != "" {
		where = append(where, "model = ?")
		args = append(args, f.Model)
	}
	if f.Kind != "" {
		where = append(where, "kind = ?")
		args = append(args, f.Kind)
	}
	if f.Failed != nil {
		v := 0
		if *f.Failed {
			v = 1
		}
		where = append(where, "failed = ?")
		args = append(args, v)
	}
	if cursor != "" {
		if seq, err := strconv.ParseInt(cursor, 10, 64); err == nil && seq > 0 {
			where = append(where, "seq < ?")
			args = append(args, seq)
		}
	}

	q := `SELECT seq, id, actor_id, root_actor_id, agent_id, version, account_id,
		provider, model, kind, failed, failure,
		total_input, input_tokens, cache_read, cache_write, output_tokens, reasoning,
		web_searches, cost, cost_source, duration_ms, at
		FROM usage_calls`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY seq DESC LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var (
		out      []kit.UsageCallRecord
		lastSeqs []int64
	)
	for rows.Next() {
		var (
			seq        int64
			rec        kit.UsageCallRecord
			failedInt  int
			failure    sql.NullString
			cost       sql.NullFloat64
			costSource sql.NullString
		)
		if err := rows.Scan(
			&seq, &rec.ID, &rec.ActorID, &rec.RootActorID, &rec.AgentID, &rec.Version, &rec.AccountID,
			&rec.Provider, &rec.Model, &rec.Kind, &failedInt, &failure,
			&rec.TotalInput, &rec.Input, &rec.CacheRead, &rec.CacheWrite, &rec.Output, &rec.Reasoning,
			&rec.WebSearches, &cost, &costSource, &rec.DurationMs, &rec.At,
		); err != nil {
			return nil, nil, err
		}
		rec.Failed = failedInt != 0
		if failure.Valid {
			fk := protocol.FailureKind(failure.String)
			rec.Failure = &fk
		}
		if cost.Valid {
			v := cost.Float64
			rec.Cost = &v
		}
		if costSource.Valid {
			v := costSource.String
			rec.CostSource = &v
		}
		out = append(out, rec)
		lastSeqs = append(lastSeqs, seq)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *string
	if len(out) > limit {
		out = out[:limit]
		c := strconv.FormatInt(lastSeqs[limit-1], 10)
		next = &c
	}
	return out, next, nil
}

// --- Live Stats: Running Tasks ---

func (s *Store) CountRunningTasksByKind(ctx context.Context) (protocol.TaskCounts, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind, COUNT(*) FROM actor_tasks WHERE status = 'running' GROUP BY kind`)
	if err != nil {
		return protocol.TaskCounts{}, err
	}
	defer rows.Close()

	var c protocol.TaskCounts
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return protocol.TaskCounts{}, err
		}
		c.Total += n
		switch protocol.TaskKind(kind) {
		case protocol.TaskBash:
			c.Bash += n
		case protocol.TaskCode:
			c.Code += n
		case protocol.TaskSchedule:
			c.Schedule += n
		}
	}
	return c, rows.Err()
}

// --- Immutable Audit Log ---

func (s *Store) AppendAuditEvent(ctx context.Context, r ops.AuditEventRecord) error {
	pJSON, err := json.Marshal(r.Principal)
	if err != nil {
		return err
	}
	var det *string
	if len(r.Details) > 0 {
		v := string(r.Details)
		det = &v
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO audit_events (id, at, principal_json, action, resource_type, resource_id, resource_name, details_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.At, string(pJSON), r.Action, r.Resource.Type, r.Resource.ID, r.Resource.Name, det,
	)
	return err
}

func (s *Store) ListAuditEvents(ctx context.Context, action, resource string, limit int, cursor string) ([]ops.AuditEventRecord, *string, error) {
	if limit <= 0 {
		limit = 50
	}
	var (
		where []string
		args  []any
	)
	if action != "" {
		where = append(where, "action = ?")
		args = append(args, action)
	}
	if resource != "" {
		where = append(where, "(resource_id = ? OR resource_type = ? OR resource_name = ?)")
		args = append(args, resource, resource, resource)
	}
	if cursor != "" {
		if seq, err := strconv.ParseInt(cursor, 10, 64); err == nil && seq > 0 {
			where = append(where, "seq < ?")
			args = append(args, seq)
		}
	}
	q := `SELECT seq, id, at, principal_json, action, resource_type, resource_id, resource_name, details_json FROM audit_events`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY seq DESC LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var (
		out      []ops.AuditEventRecord
		lastSeqs []int64
	)
	for rows.Next() {
		var (
			seq     int64
			rec     ops.AuditEventRecord
			pJSON   string
			detJSON sql.NullString
		)
		if err := rows.Scan(
			&seq, &rec.ID, &rec.At, &pJSON, &rec.Action,
			&rec.Resource.Type, &rec.Resource.ID, &rec.Resource.Name, &detJSON,
		); err != nil {
			return nil, nil, err
		}
		_ = json.Unmarshal([]byte(pJSON), &rec.Principal)
		if detJSON.Valid && detJSON.String != "" {
			rec.Details = json.RawMessage(detJSON.String)
		}
		out = append(out, rec)
		lastSeqs = append(lastSeqs, seq)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *string
	if len(out) > limit {
		out = out[:limit]
		c := strconv.FormatInt(lastSeqs[limit-1], 10)
		next = &c
	}
	return out, next, nil
}

// --- Backups ---

func (s *Store) GetBackupSettings(ctx context.Context) (*ops.BackupSettingsRecord, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT enabled, every_ms, keep, bucket_url, bucket_endpoint, bucket_region,
		       bucket_access_key_id, bucket_sealed_secret, changed_at, changed_by
		FROM backup_settings WHERE id = 1`)
	var (
		rec     ops.BackupSettingsRecord
		enabled int
		bucket  ops.BackupBucketRecord
	)
	if err := row.Scan(
		&enabled, &rec.EveryMs, &rec.Keep, &bucket.URL, &bucket.Endpoint, &bucket.Region,
		&bucket.AccessKeyID, &bucket.Secret, &rec.ChangedAt, &rec.ChangedBy,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, kit.ErrNotFound
		}
		return nil, err
	}
	rec.Enabled = enabled != 0
	if bucket.URL != "" {
		rec.Bucket = &bucket
	}
	return &rec, nil
}

func (s *Store) PutBackupSettings(ctx context.Context, r ops.BackupSettingsRecord) error {
	enabled := 0
	if r.Enabled {
		enabled = 1
	}
	var bucket ops.BackupBucketRecord
	if r.Bucket != nil {
		bucket = *r.Bucket
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO backup_settings (
			id, enabled, every_ms, keep, bucket_url, bucket_endpoint, bucket_region,
			bucket_access_key_id, bucket_sealed_secret, changed_at, changed_by
		) VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			enabled = excluded.enabled,
			every_ms = excluded.every_ms,
			keep = excluded.keep,
			bucket_url = excluded.bucket_url,
			bucket_endpoint = excluded.bucket_endpoint,
			bucket_region = excluded.bucket_region,
			bucket_access_key_id = excluded.bucket_access_key_id,
			bucket_sealed_secret = excluded.bucket_sealed_secret,
			changed_at = excluded.changed_at,
			changed_by = excluded.changed_by`,
		enabled, r.EveryMs, r.Keep, bucket.URL, bucket.Endpoint, bucket.Region,
		bucket.AccessKeyID, bucket.Secret, r.ChangedAt, r.ChangedBy,
	)
	return err
}

// --- Self-Updates ---

func (s *Store) GetUpdateState(ctx context.Context) (*ops.UpdateStateRecord, error) {
	row := s.db.QueryRowContext(ctx, `SELECT checked_at, releases_json, request_json FROM update_state WHERE id = 1`)
	var (
		checkedAt sql.NullInt64
		relJSON   string
		reqJSON   sql.NullString
	)
	if err := row.Scan(&checkedAt, &relJSON, &reqJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, kit.ErrNotFound
		}
		return nil, err
	}
	rec := &ops.UpdateStateRecord{}
	if checkedAt.Valid {
		v := checkedAt.Int64
		rec.CheckedAt = &v
	}
	_ = json.Unmarshal([]byte(relJSON), &rec.Releases)
	if reqJSON.Valid && reqJSON.String != "" {
		var ur protocol.UpdateRequestRecord
		if err := json.Unmarshal([]byte(reqJSON.String), &ur); err == nil {
			rec.Request = &ur
		}
	}
	return rec, nil
}

func (s *Store) PutUpdateState(ctx context.Context, r ops.UpdateStateRecord) error {
	rels := r.Releases
	if rels == nil {
		rels = []protocol.ReleaseInfo{}
	}
	relBytes, err := json.Marshal(rels)
	if err != nil {
		return err
	}
	var reqStr *string
	if r.Request != nil {
		b, err := json.Marshal(r.Request)
		if err != nil {
			return err
		}
		v := string(b)
		reqStr = &v
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO update_state (id, checked_at, releases_json, request_json)
		VALUES (1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			checked_at = excluded.checked_at,
			releases_json = excluded.releases_json,
			request_json = excluded.request_json`,
		r.CheckedAt, string(relBytes), reqStr,
	)
	return err
}

// --- Server Settings ---

func (s *Store) GetServerSetting(ctx context.Context, key string) (*ops.ServerSettingRecord, error) {
	var (
		rec    ops.ServerSettingRecord
		valStr string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT key, value_json, sealed_secret, updated_at FROM server_settings WHERE key = ?`,
		key,
	).Scan(&rec.Key, &valStr, &rec.SealedSecret, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.ValueJSON = []byte(valStr)
	return &rec, nil
}

func (s *Store) PutServerSetting(ctx context.Context, rec ops.ServerSettingRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO server_settings (key, value_json, sealed_secret, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, sealed_secret = excluded.sealed_secret, updated_at = excluded.updated_at`,
		rec.Key, string(rec.ValueJSON), rec.SealedSecret, rec.UpdatedAt,
	)
	return err
}

func (s *Store) DeleteServerSetting(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`, key)
	return err
}

// --- Ops Cross-Domain Read Models ---

func (s *Store) OpsLookupActor(ctx context.Context, id string) (*ops.ActorRef, error) {
	a, err := s.GetActor(ctx, id)
	if err != nil {
		return nil, err
	}
	return &ops.ActorRef{ID: a.ID, AgentID: a.AgentID, Status: a.Status}, nil
}

func (s *Store) OpsLookupAgent(ctx context.Context, idOrName string) (*ops.AgentRef, error) {
	ag, err := s.GetAgent(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	return &ops.AgentRef{ID: ag.ID, Name: ag.Name}, nil
}

func (s *Store) OpsResolveAccountByName(ctx context.Context, name string) (string, error) {
	acc, err := s.GetAccountByName(ctx, name)
	if err != nil {
		return "", err
	}
	return acc.ID, nil
}

func (s *Store) OpsListAgents(ctx context.Context) ([]ops.AgentRef, error) {
	ags, _, err := s.ListAgents(ctx, "", 1000, "")
	if err != nil {
		return nil, err
	}
	out := make([]ops.AgentRef, 0, len(ags))
	for _, a := range ags {
		out = append(out, ops.AgentRef{ID: a.ID, Name: a.Name})
	}
	return out, nil
}

func (s *Store) OpsListActors(ctx context.Context) ([]ops.ActorRef, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, agent_id, status FROM actors LIMIT 10000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ops.ActorRef
	for rows.Next() {
		var r ops.ActorRef
		var status string
		if err := rows.Scan(&r.ID, &r.AgentID, &status); err != nil {
			return nil, err
		}
		r.Status = protocol.ActorStatus(status)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) OpsListMachines(ctx context.Context) ([]ops.MachineRef, error) {
	ms, err := s.ListMachines(ctx, "", "", "")
	if err != nil {
		return nil, err
	}
	out := make([]ops.MachineRef, 0, len(ms))
	for _, m := range ms {
		out = append(out, ops.MachineRef{ID: m.ID, Kind: m.Kind, Online: m.Online})
	}
	return out, nil
}
