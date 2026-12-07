package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// SnapshotTo creates a consistent SQLite database snapshot at dstPath via VACUUM INTO.
func (s *Store) SnapshotTo(ctx context.Context, dstPath string) error {
	escaped := strings.ReplaceAll(dstPath, "'", "''")
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped))
	return err
}

// --- Usage Calls ---

func (s *Store) RecordUsageCall(ctx context.Context, r core.UsageCallRecord) error {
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
			total_input, input_tokens, cached_input, cache_write, output_tokens, reasoning,
			web_searches, cost, cost_source, duration_ms, at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.ActorID, r.RootActorID, r.AgentID, r.Version, r.AccountID,
		r.Provider, r.Model, r.Kind, failedInt, failure,
		r.TotalInput, r.Input, r.CachedInput, r.CacheWrite, r.Output, r.Reasoning,
		r.WebSearches, r.Cost, r.CostSource, r.DurationMs, r.At,
	)
	return err
}

func (s *Store) ListUsageCalls(ctx context.Context, f core.UsageFilter, limit int, cursor string) ([]core.UsageCallRecord, *string, error) {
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
		total_input, input_tokens, cached_input, cache_write, output_tokens, reasoning,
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
		out      []core.UsageCallRecord
		lastSeqs []int64
	)
	for rows.Next() {
		var (
			seq        int64
			rec        core.UsageCallRecord
			failedInt  int
			failure    sql.NullString
			cost       sql.NullFloat64
			costSource sql.NullString
		)
		if err := rows.Scan(
			&seq, &rec.ID, &rec.ActorID, &rec.RootActorID, &rec.AgentID, &rec.Version, &rec.AccountID,
			&rec.Provider, &rec.Model, &rec.Kind, &failedInt, &failure,
			&rec.TotalInput, &rec.Input, &rec.CachedInput, &rec.CacheWrite, &rec.Output, &rec.Reasoning,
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

func (s *Store) AppendAuditEvent(ctx context.Context, r core.AuditEventRecord) error {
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

func (s *Store) ListAuditEvents(ctx context.Context, action, resource string, limit int, cursor string) ([]core.AuditEventRecord, *string, error) {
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
		out      []core.AuditEventRecord
		lastSeqs []int64
	)
	for rows.Next() {
		var (
			seq     int64
			rec     core.AuditEventRecord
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

func (s *Store) GetBackupSettings(ctx context.Context) (*core.BackupSettingsRecord, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT destination, local_dir, s3_endpoint, s3_region, s3_bucket, s3_prefix,
		       s3_access_key_id, s3_sealed_secret, cron, tz, retention, updated_at
		FROM backup_settings WHERE id = 1`)
	var rec core.BackupSettingsRecord
	if err := row.Scan(
		&rec.Destination, &rec.LocalDir, &rec.S3Endpoint, &rec.S3Region, &rec.S3Bucket, &rec.S3Prefix,
		&rec.S3AccessKeyID, &rec.S3SealedSecret, &rec.Cron, &rec.TZ, &rec.Retention, &rec.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, core.ErrNotFound
		}
		return nil, err
	}
	return &rec, nil
}

func (s *Store) PutBackupSettings(ctx context.Context, r core.BackupSettingsRecord) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO backup_settings (
			id, destination, local_dir, s3_endpoint, s3_region, s3_bucket, s3_prefix,
			s3_access_key_id, s3_sealed_secret, cron, tz, retention, updated_at
		) VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			destination = excluded.destination,
			local_dir = excluded.local_dir,
			s3_endpoint = excluded.s3_endpoint,
			s3_region = excluded.s3_region,
			s3_bucket = excluded.s3_bucket,
			s3_prefix = excluded.s3_prefix,
			s3_access_key_id = excluded.s3_access_key_id,
			s3_sealed_secret = excluded.s3_sealed_secret,
			cron = excluded.cron,
			tz = excluded.tz,
			retention = excluded.retention,
			updated_at = excluded.updated_at`,
		r.Destination, r.LocalDir, r.S3Endpoint, r.S3Region, r.S3Bucket, r.S3Prefix,
		r.S3AccessKeyID, r.S3SealedSecret, r.Cron, r.TZ, r.Retention, r.UpdatedAt,
	)
	return err
}

func (s *Store) CreateBackup(ctx context.Context, r core.BackupRecord) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO backups (id, destination, location, status, size_bytes, sha256, error, started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Destination, r.Location, r.Status, r.SizeBytes, r.SHA256, r.Error, r.StartedAt, r.FinishedAt,
	)
	return err
}

func (s *Store) ListBackups(ctx context.Context, limit int) ([]core.BackupRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, destination, location, status, size_bytes, sha256, error, started_at, finished_at
		FROM backups ORDER BY seq DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []core.BackupRecord
	for rows.Next() {
		var (
			rec   core.BackupRecord
			errS  sql.NullString
			finAt sql.NullInt64
		)
		if err := rows.Scan(
			&rec.ID, &rec.Destination, &rec.Location, &rec.Status, &rec.SizeBytes,
			&rec.SHA256, &errS, &rec.StartedAt, &finAt,
		); err != nil {
			return nil, err
		}
		if errS.Valid {
			v := errS.String
			rec.Error = &v
		}
		if finAt.Valid {
			v := finAt.Int64
			rec.FinishedAt = &v
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// --- Self-Updates ---

func (s *Store) GetUpdateState(ctx context.Context) (*core.UpdateStateRecord, error) {
	row := s.db.QueryRowContext(ctx, `SELECT checked_at, releases_json, request_json FROM update_state WHERE id = 1`)
	var (
		checkedAt sql.NullInt64
		relJSON   string
		reqJSON   sql.NullString
	)
	if err := row.Scan(&checkedAt, &relJSON, &reqJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, core.ErrNotFound
		}
		return nil, err
	}
	rec := &core.UpdateStateRecord{}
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

func (s *Store) PutUpdateState(ctx context.Context, r core.UpdateStateRecord) error {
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
