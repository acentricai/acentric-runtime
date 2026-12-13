package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/engine"
	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func (s *Store) DrainPendingInputs(ctx context.Context, actorID string, deliveredAt int64) ([]engine.ActorInputRecord, error) {
	// Fast-path read without opening a write transaction when the mailbox is empty.
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, actor_id, type, payload_json, content_json, external_id, status, created_at, delivered_at
		 FROM actor_inputs
		 WHERE actor_id = ? AND (status = 'pending' OR (status = 'quiet' AND type = 'notice'))
		 ORDER BY created_at ASC, id ASC`,
		actorID,
	)
	if err != nil {
		return nil, err
	}
	var items []engine.ActorInputRecord
	for rows.Next() {
		rec, err := scanActorInput(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, *rec)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(items)), ", ")
	args := make([]any, 0, 1+len(items))
	args = append(args, deliveredAt)
	for i := range items {
		args = append(args, items[i].ID)
		items[i].Status = "delivered"
		d := deliveredAt
		items[i].DeliveredAt = &d
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE actor_inputs SET status = 'delivered', delivered_at = ? WHERE id IN (`+placeholders+`)`,
		args...,
	); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Store) MarkPendingInputsQuiet(ctx context.Context, actorID string) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE actor_inputs SET status = 'quiet' WHERE actor_id = ? AND status = 'pending'`,
		actorID,
	)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) DeleteActorStoreKV(ctx context.Context, actorID, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM actor_store WHERE actor_id = ? AND key = ?`, actorID, key)
	return err
}

func (s *Store) ActorStoreTotalBytes(ctx context.Context, actorID string) (int64, error) {
	var total sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(LENGTH(key) + LENGTH(value_json)), 0) FROM actor_store WHERE actor_id = ?`,
		actorID,
	).Scan(&total)
	return total.Int64, err
}

// --- Pending Tool Calls (Crash Recovery) ---

func (s *Store) SavePendingToolCalls(ctx context.Context, actorID string, calls []engine.PendingToolCallRecord) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, c := range calls {
		rs := 0
		if c.RetrySafe {
			rs = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO actor_pending_calls (actor_id, call_id, tool_name, args_json, retry_safe, ordinal)
			 VALUES (?, ?, ?, ?, ?, ?)
			 ON CONFLICT (actor_id, call_id) DO UPDATE SET
			   tool_name = excluded.tool_name,
			   args_json = excluded.args_json,
			   retry_safe = excluded.retry_safe,
			   ordinal = excluded.ordinal`,
			actorID, c.CallID, c.ToolName, string(c.ArgsJSON), rs, c.Ordinal,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ListPendingToolCalls(ctx context.Context, actorID string) ([]engine.PendingToolCallRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT actor_id, call_id, tool_name, args_json, retry_safe, ordinal, result_json
		 FROM actor_pending_calls WHERE actor_id = ? ORDER BY ordinal ASC`,
		actorID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []engine.PendingToolCallRecord
	for rows.Next() {
		var (
			r        engine.PendingToolCallRecord
			argsStr  string
			retryInt int
			result   sql.NullString
		)
		if err := rows.Scan(&r.ActorID, &r.CallID, &r.ToolName, &argsStr, &retryInt, &r.Ordinal, &result); err != nil {
			return nil, err
		}
		r.ArgsJSON = []byte(argsStr)
		if result.Valid {
			r.ResultJSON = []byte(result.String)
		}
		r.RetrySafe = retryInt == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) DeletePendingToolCall(ctx context.Context, actorID, callID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM actor_pending_calls WHERE actor_id = ? AND call_id = ?`, actorID, callID)
	return err
}

func (s *Store) SetPendingToolCallResult(ctx context.Context, actorID, callID string, result []byte) error {
	_, err := s.db.ExecContext(ctx, `UPDATE actor_pending_calls SET result_json = ? WHERE actor_id = ? AND call_id = ?`, string(result), actorID, callID)
	return err
}

func (s *Store) GetActorTurn(ctx context.Context, actorID string) (engine.ActorTurnRecord, error) {
	rec := engine.ActorTurnRecord{ActorID: actorID}
	err := s.db.QueryRowContext(ctx, `SELECT start_seq, cut_offs, deadline_ms FROM actor_turns WHERE actor_id = ?`, actorID).Scan(&rec.StartSeq, &rec.CutOffs, &rec.DeadlineMs)
	if errors.Is(err, sql.ErrNoRows) {
		return engine.ActorTurnRecord{}, kit.ErrNotFound
	}
	return rec, err
}

func (s *Store) PutActorTurn(ctx context.Context, turn engine.ActorTurnRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_turns (actor_id, start_seq, cut_offs, deadline_ms) VALUES (?, ?, ?, ?)
		 ON CONFLICT (actor_id) DO UPDATE SET start_seq = excluded.start_seq, cut_offs = excluded.cut_offs, deadline_ms = excluded.deadline_ms`,
		turn.ActorID, turn.StartSeq, turn.CutOffs, turn.DeadlineMs,
	)
	return err
}

func (s *Store) LeaveOutMessages(ctx context.Context, actorID string, fromSeq int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `UPDATE actor_messages SET left_out = 1 WHERE actor_id = ? AND seq >= ?`, actorID, fromSeq); err != nil {
		return err
	}
	// An overlay written during the excluded turn can contain the same unfinished work.
	if _, err = tx.ExecContext(ctx, `DELETE FROM actor_compactions WHERE actor_id = ? AND at_seq >= ?`, actorID, fromSeq); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ClearPendingToolCalls(ctx context.Context, actorID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM actor_pending_calls WHERE actor_id = ?`, actorID)
	return err
}

// --- Tasks & Schedules ---

func (s *Store) NextTaskID(ctx context.Context, actorID, prefix string) (string, error) {
	var seq int
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO actor_task_counters (actor_id, prefix, seq) VALUES (?, ?, 1)
		 ON CONFLICT(actor_id, prefix) DO UPDATE SET seq = actor_task_counters.seq + 1
		 RETURNING seq`,
		actorID, prefix,
	).Scan(&seq)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%d", prefix, seq), nil
}

func (s *Store) CreateTask(ctx context.Context, t engine.TaskRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_tasks (id, actor_id, kind, label, status, spec_json, result_json, logs, error, runs, max_runs, next_run_at, consecutive_errors, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.ActorID, string(t.Kind), t.Label, string(t.Status), nullableStr(t.SpecJSON), nullableStr(t.ResultJSON),
		t.Logs, t.Error, t.Runs, t.MaxRuns, t.NextRunAt, t.ConsecutiveErrors, t.CreatedAt, t.UpdatedAt,
	)
	return err
}

func (s *Store) GetTask(ctx context.Context, actorID, taskID string) (*engine.TaskRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, actor_id, kind, label, status, spec_json, result_json, logs, error, runs, max_runs, next_run_at, consecutive_errors, created_at, updated_at
		 FROM actor_tasks WHERE actor_id = ? AND id = ?`,
		actorID, taskID,
	)
	return scanTask(row)
}

func (s *Store) ListTasks(ctx context.Context, actorID string, runningOnly bool) ([]engine.TaskRecord, error) {
	query := `SELECT id, actor_id, kind, label, status, spec_json, result_json, logs, error, runs, max_runs, next_run_at, consecutive_errors, created_at, updated_at
		FROM actor_tasks WHERE actor_id = ?`
	if runningOnly {
		query += ` AND status = 'running'`
	}
	query += ` ORDER BY created_at DESC, id DESC`

	rows, err := s.db.QueryContext(ctx, query, actorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []engine.TaskRecord
	for rows.Next() {
		rec, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (s *Store) UpdateTask(ctx context.Context, t engine.TaskRecord) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE actor_tasks
		 SET label = ?, status = ?, spec_json = ?, result_json = ?, logs = ?, error = ?,
		     runs = ?, max_runs = ?, next_run_at = ?, consecutive_errors = ?, updated_at = ?
		 WHERE actor_id = ? AND id = ?`,
		t.Label, string(t.Status), nullableStr(t.SpecJSON), nullableStr(t.ResultJSON), t.Logs, t.Error,
		t.Runs, t.MaxRuns, t.NextRunAt, t.ConsecutiveErrors, t.UpdatedAt,
		t.ActorID, t.ID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) ListDueSchedules(ctx context.Context, nowMs int64) ([]engine.TaskRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, actor_id, kind, label, status, spec_json, result_json, logs, error, runs, max_runs, next_run_at, consecutive_errors, created_at, updated_at
		 FROM actor_tasks
		 WHERE kind = 'schedule' AND status = 'running' AND next_run_at IS NOT NULL AND next_run_at <= ?
		 ORDER BY next_run_at ASC`,
		nowMs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []engine.TaskRecord
	for rows.Next() {
		rec, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (s *Store) ListRunningDetachedTasks(ctx context.Context) ([]engine.TaskRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, actor_id, kind, label, status, spec_json, result_json, logs, error, runs, max_runs, next_run_at, consecutive_errors, created_at, updated_at
		 FROM actor_tasks
		 WHERE kind IN ('bash', 'code') AND status = 'running'
		 ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []engine.TaskRecord
	for rows.Next() {
		rec, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (s *Store) ListUnfinishedActorIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM actors
		WHERE status != 'archived' AND (
			status = 'working'
			OR EXISTS (SELECT 1 FROM actor_inputs i WHERE i.actor_id = actors.id AND i.status = 'pending')
			OR EXISTS (SELECT 1 FROM actor_pending_calls p WHERE p.actor_id = actors.id)
		)
		ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Store) MarkActorStopping(ctx context.Context, actorID string, createdAt int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_stopping (actor_id, created_at) VALUES (?, ?)
		 ON CONFLICT(actor_id) DO UPDATE SET created_at = excluded.created_at`,
		actorID, createdAt,
	)
	return err
}

func (s *Store) ClearActorStopping(ctx context.Context, actorID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM actor_stopping WHERE actor_id = ?`, actorID)
	return err
}

func (s *Store) ListStoppingActorIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT actor_id FROM actor_stopping ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// --- Compactions ---

func (s *Store) CreateCompaction(ctx context.Context, c engine.CompactionRecord) error {
	replJSON, err := json.Marshal(c.Replacement)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO actor_compactions (id, actor_id, at_seq, kind, replacement_json, keep_from_seq, created_at, provider, account)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.ActorID, c.AtSeq, string(c.Kind), string(replJSON), c.KeepFromSeq, c.CreatedAt, c.Provider, c.Account,
	)
	return err
}

func (s *Store) LatestCompaction(ctx context.Context, actorID string) (*engine.CompactionRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, actor_id, at_seq, kind, replacement_json, keep_from_seq, created_at, provider, account
		 FROM actor_compactions WHERE actor_id = ? ORDER BY at_seq DESC, created_at DESC LIMIT 1`,
		actorID,
	)
	return scanCompaction(row)
}

func (s *Store) ListCompactions(ctx context.Context, actorID string) ([]engine.CompactionRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, actor_id, at_seq, kind, replacement_json, keep_from_seq, created_at, provider, account
		 FROM actor_compactions WHERE actor_id = ? ORDER BY at_seq DESC, created_at DESC`,
		actorID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []engine.CompactionRecord
	for rows.Next() {
		rec, err := scanCompaction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

// --- Reasoning watermark ---

func (s *Store) GetActorReasoning(ctx context.Context, actorID string) (*engine.ReasoningRecord, error) {
	rec := engine.ReasoningRecord{ActorID: actorID}
	err := s.db.QueryRowContext(ctx,
		`SELECT provider, account, fingerprint, reasoning_from, reasoning_sent, reasoning_tools FROM actor_reasoning WHERE actor_id = ?`,
		actorID,
	).Scan(&rec.Provider, &rec.Account, &rec.Fingerprint, &rec.ReasoningFrom, &rec.Sent, &rec.Tools)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// PutActorReasoning stores rec. Its watermark never moves back: the stored one is kept when
// it is the larger.
func (s *Store) PutActorReasoning(ctx context.Context, rec engine.ReasoningRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_reasoning (actor_id, provider, account, fingerprint, reasoning_from, reasoning_sent, reasoning_tools) VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(actor_id) DO UPDATE SET provider = excluded.provider, account = excluded.account,
		   fingerprint = excluded.fingerprint, reasoning_sent = excluded.reasoning_sent, reasoning_tools = excluded.reasoning_tools,
		   reasoning_from = CASE WHEN excluded.reasoning_from > actor_reasoning.reasoning_from
		     THEN excluded.reasoning_from ELSE actor_reasoning.reasoning_from END`,
		rec.ActorID, rec.Provider, rec.Account, rec.Fingerprint, rec.ReasoningFrom, rec.Sent, rec.Tools,
	)
	return err
}

// CommitAssistantStep atomically persists an assistant message, optional updated reasoning state,
// optional owed pending tool calls, and optional reset turn cut-offs in a single DB transaction.
func (s *Store) CommitAssistantStep(
	ctx context.Context,
	actorID string,
	msgData []byte,
	createdAt int64,
	reasoning *engine.ReasoningRecord,
	owed []engine.PendingToolCallRecord,
	resetTurn *engine.ActorTurnRecord,
) (protocol.ConversationEntry, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return protocol.ConversationEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == DialectPostgres {
		var locked int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM actors WHERE id = ? FOR UPDATE`, actorID).Scan(&locked); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return protocol.ConversationEntry{}, kit.ErrNotFound
			}
			return protocol.ConversationEntry{}, err
		}
	}

	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM actor_messages WHERE actor_id = ?`, actorID).Scan(&maxSeq); err != nil {
		return protocol.ConversationEntry{}, err
	}
	seq := maxSeq + 1
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO actor_messages (actor_id, seq, role, data_json, created_at) VALUES (?, ?, ?, ?, ?)`,
		actorID, seq, "assistant", string(msgData), createdAt,
	); err != nil {
		return protocol.ConversationEntry{}, err
	}

	if reasoning != nil {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO actor_reasoning (actor_id, provider, account, fingerprint, reasoning_from, reasoning_sent, reasoning_tools) VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(actor_id) DO UPDATE SET provider = excluded.provider, account = excluded.account,
			   fingerprint = excluded.fingerprint, reasoning_sent = excluded.reasoning_sent, reasoning_tools = excluded.reasoning_tools,
			   reasoning_from = CASE WHEN excluded.reasoning_from > actor_reasoning.reasoning_from
			     THEN excluded.reasoning_from ELSE actor_reasoning.reasoning_from END`,
			reasoning.ActorID, reasoning.Provider, reasoning.Account, reasoning.Fingerprint, reasoning.ReasoningFrom, reasoning.Sent, reasoning.Tools,
		); err != nil {
			return protocol.ConversationEntry{}, err
		}
	}

	for _, c := range owed {
		rs := 0
		if c.RetrySafe {
			rs = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO actor_pending_calls (actor_id, call_id, tool_name, args_json, retry_safe, ordinal)
			 VALUES (?, ?, ?, ?, ?, ?)
			 ON CONFLICT (actor_id, call_id) DO UPDATE SET
			   tool_name = excluded.tool_name,
			   args_json = excluded.args_json,
			   retry_safe = excluded.retry_safe,
			   ordinal = excluded.ordinal`,
			actorID, c.CallID, c.ToolName, string(c.ArgsJSON), rs, c.Ordinal,
		); err != nil {
			return protocol.ConversationEntry{}, err
		}
	}

	if resetTurn != nil {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO actor_turns (actor_id, start_seq, cut_offs, deadline_ms) VALUES (?, ?, ?, ?)
			 ON CONFLICT(actor_id) DO UPDATE SET start_seq = excluded.start_seq, cut_offs = excluded.cut_offs, deadline_ms = excluded.deadline_ms`,
			resetTurn.ActorID, resetTurn.StartSeq, resetTurn.CutOffs, resetTurn.DeadlineMs,
		); err != nil {
			return protocol.ConversationEntry{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return protocol.ConversationEntry{}, err
	}
	return protocol.ConversationEntry{
		Seq:       seq,
		Role:      "assistant",
		Data:      json.RawMessage(append([]byte(nil), msgData...)),
		CreatedAt: createdAt,
	}, nil
}

// CommitToolResults atomically appends all tool_result messages in order and clears
// actor_pending_calls for actorID in a single DB transaction.
func (s *Store) CommitToolResults(ctx context.Context, actorID string, payloads [][]byte, createdAt int64) ([]protocol.ConversationEntry, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == DialectPostgres {
		var locked int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM actors WHERE id = ? FOR UPDATE`, actorID).Scan(&locked); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, kit.ErrNotFound
			}
			return nil, err
		}
	}

	var maxSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM actor_messages WHERE actor_id = ?`, actorID).Scan(&maxSeq); err != nil {
		return nil, err
	}
	entries := make([]protocol.ConversationEntry, 0, len(payloads))
	for i, data := range payloads {
		seq := maxSeq + int64(i) + 1
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO actor_messages (actor_id, seq, role, data_json, created_at) VALUES (?, ?, ?, ?, ?)`,
			actorID, seq, "tool", string(data), createdAt,
		); err != nil {
			return nil, err
		}
		entries = append(entries, protocol.ConversationEntry{
			Seq:       seq,
			Role:      "tool",
			Data:      json.RawMessage(append([]byte(nil), data...)),
			CreatedAt: createdAt,
		})
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM actor_pending_calls WHERE actor_id = ?`, actorID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return entries, nil
}

func scanTask(row rowScanner) (*engine.TaskRecord, error) {
	var (
		rec        engine.TaskRecord
		kind       string
		status     string
		specJSON   sql.NullString
		resultJSON sql.NullString
		nextRun    sql.NullInt64
	)
	err := row.Scan(
		&rec.ID, &rec.ActorID, &kind, &rec.Label, &status, &specJSON, &resultJSON,
		&rec.Logs, &rec.Error, &rec.Runs, &rec.MaxRuns, &nextRun, &rec.ConsecutiveErrors,
		&rec.CreatedAt, &rec.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.Kind = protocol.TaskKind(kind)
	rec.Status = protocol.TaskStatus(status)
	if specJSON.Valid {
		rec.SpecJSON = []byte(specJSON.String)
	}
	if resultJSON.Valid {
		rec.ResultJSON = []byte(resultJSON.String)
	}
	if nextRun.Valid {
		v := nextRun.Int64
		rec.NextRunAt = &v
	}
	return &rec, nil
}

func scanCompaction(row rowScanner) (*engine.CompactionRecord, error) {
	var (
		rec      engine.CompactionRecord
		kind     string
		replJSON string
	)
	err := row.Scan(&rec.ID, &rec.ActorID, &rec.AtSeq, &kind, &replJSON, &rec.KeepFromSeq, &rec.CreatedAt, &rec.Provider, &rec.Account)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.Kind = protocol.CompactionMode(kind)
	_ = json.Unmarshal([]byte(replJSON), &rec.Replacement)
	return &rec, nil
}

func nullableStr(b []byte) *string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	return &s
}
