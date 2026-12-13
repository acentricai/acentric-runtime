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

func (s *Store) CreateActor(ctx context.Context, actor engine.ActorRecord, secrets []kit.SealedSecretRecord, mcps []engine.ActorMCPRecord, env []kit.SealedSecretRecord) (engine.ActorRecord, error) {
	accountsJSON, err := marshalMap(actor.Accounts)
	if err != nil {
		return engine.ActorRecord{}, err
	}
	var configJSON *string
	if actor.Configuration != nil {
		b, err := json.Marshal(actor.Configuration)
		if err != nil {
			return engine.ActorRecord{}, err
		}
		str := string(b)
		configJSON = &str
	}
	var behindJSON *string
	if actor.Behind != nil {
		b, err := json.Marshal(actor.Behind)
		if err != nil {
			return engine.ActorRecord{}, err
		}
		str := string(b)
		behindJSON = &str
	}

	pinned := 0
	if actor.Pinned {
		pinned = 1
	}
	if actor.Epoch <= 0 {
		actor.Epoch = 1
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return engine.ActorRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO actors (
			id, name, external_id, agent_id, deployment_id, deployment_version, pinned, behind_json,
			model_provider, model_id, model_reasoning, model_reasoning_mode, accounts_json, configuration_json, cached_instructions,
			machine_id, machine_cwd, parent_id, parent_name, parent_call, status, last_turn_json, epoch, created_at, archived_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		actor.ID, actor.Name, actor.ExternalID, actor.AgentID, actor.DeploymentID, actor.DeploymentVersion, pinned, behindJSON,
		actor.Model.Provider, actor.Model.ID, string(actor.Model.Reasoning), actor.Model.ReasoningMode, accountsJSON, configJSON, actor.CachedInstructions,
		actor.MachineID, actor.MachineCwd, actor.ParentID, actor.ParentName, actor.ParentCall, string(actor.Status), nil, actor.Epoch, actor.CreatedAt, actor.ArchivedAt,
	)
	if err != nil {
		if isUniqueErr(err) {
			if strings.Contains(err.Error(), "name") {
				return engine.ActorRecord{}, fmt.Errorf("%w: actor name already taken for this agent", kit.ErrNameTaken)
			}
			return engine.ActorRecord{}, fmt.Errorf("%w: duplicate actor constraint", kit.ErrConflict)
		}
		return engine.ActorRecord{}, err
	}

	for _, sec := range secrets {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO actor_secrets (actor_id, name, sealed_value, updated_at) VALUES (?, ?, ?, ?)`,
			actor.ID, sec.Name, sec.SealedValue, sec.UpdatedAt,
		); err != nil {
			return engine.ActorRecord{}, err
		}
	}

	for _, m := range mcps {
		namesJSON, _ := json.Marshal(nonNilStrings(m.HeaderNames))
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO actor_mcps (actor_id, name, url, description, header_names_json, sealed_headers, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			actor.ID, m.Name, m.URL, m.Description, string(namesJSON), m.SealedHeaders, m.UpdatedAt,
		); err != nil {
			return engine.ActorRecord{}, err
		}
	}

	for _, e := range env {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO actor_env (actor_id, name, sealed_value, updated_at) VALUES (?, ?, ?, ?)`,
			actor.ID, e.Name, e.SealedValue, e.UpdatedAt,
		); err != nil {
			return engine.ActorRecord{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return engine.ActorRecord{}, err
	}
	return actor, nil
}

func (s *Store) GetActor(ctx context.Context, id string) (*engine.ActorRecord, error) {
	row := s.db.QueryRowContext(ctx, selectActorCols+` WHERE id = ?`, id)
	return scanActor(row)
}

func (s *Store) GetActorByExternalID(ctx context.Context, agentID, externalID string) (*engine.ActorRecord, error) {
	row := s.db.QueryRowContext(ctx, selectActorCols+` WHERE agent_id = ? AND external_id = ?`, agentID, externalID)
	return scanActor(row)
}

func (s *Store) ListActors(ctx context.Context, filter engine.ActorListFilter, limit int, cursor string) ([]engine.ActorRecord, *string, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.AgentID != "" {
		clauses = append(clauses, "agent_id = ?")
		args = append(args, filter.AgentID)
	}
	if filter.Provider != "" {
		clauses = append(clauses, "model_provider = ?")
		args = append(args, filter.Provider)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, filter.Status)
	}
	if filter.Name != "" {
		clauses = append(clauses, "name = ?")
		args = append(args, filter.Name)
	}
	if filter.ExternalID != "" {
		clauses = append(clauses, "external_id = ?")
		args = append(args, filter.ExternalID)
	}
	if filter.ParentID != "" {
		clauses = append(clauses, "parent_id = ?")
		args = append(args, filter.ParentID)
	}
	if cursor != "" {
		curTime, curID, err := decodeKeyCursor(cursor)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: invalid cursor", kit.ErrInvalidRequest)
		}
		clauses = append(clauses, "((created_at < ?) OR (created_at = ? AND id < ?))")
		args = append(args, curTime, curTime, curID)
	}

	query := selectActorCols
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var items []engine.ActorRecord
	for rows.Next() {
		rec, err := scanActor(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	var nextCursor *string
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		c := encodeKeyCursor(last.CreatedAt, last.ID)
		nextCursor = &c
	}
	return items, nextCursor, nil
}

func (s *Store) UpdateActor(ctx context.Context, actor engine.ActorRecord, expectedEpoch int64) (engine.ActorRecord, error) {
	accountsJSON, err := marshalMap(actor.Accounts)
	if err != nil {
		return engine.ActorRecord{}, err
	}
	var configJSON *string
	if actor.Configuration != nil {
		b, err := json.Marshal(actor.Configuration)
		if err != nil {
			return engine.ActorRecord{}, err
		}
		str := string(b)
		configJSON = &str
	}
	var behindJSON *string
	if actor.Behind != nil {
		b, err := json.Marshal(actor.Behind)
		if err != nil {
			return engine.ActorRecord{}, err
		}
		str := string(b)
		behindJSON = &str
	}
	var lastTurnJSON *string
	if actor.LastTurn != nil {
		b, err := json.Marshal(actor.LastTurn)
		if err != nil {
			return engine.ActorRecord{}, err
		}
		str := string(b)
		lastTurnJSON = &str
	}
	pinned := 0
	if actor.Pinned {
		pinned = 1
	}

	nextEpoch := expectedEpoch + 1
	res, err := s.db.ExecContext(ctx,
		`UPDATE actors
		 SET name = ?, deployment_id = ?, deployment_version = ?, pinned = ?, behind_json = ?,
		     model_provider = ?, model_id = ?, model_reasoning = ?, model_reasoning_mode = ?, accounts_json = ?,
		     configuration_json = ?, cached_instructions = ?, status = ?, last_turn_json = ?,
		     archived_at = ?, epoch = ?
		 WHERE id = ? AND epoch = ?`,
		actor.Name, actor.DeploymentID, actor.DeploymentVersion, pinned, behindJSON,
		actor.Model.Provider, actor.Model.ID, string(actor.Model.Reasoning), actor.Model.ReasoningMode, accountsJSON,
		configJSON, actor.CachedInstructions, string(actor.Status), lastTurnJSON,
		actor.ArchivedAt, nextEpoch,
		actor.ID, expectedEpoch,
	)
	if err != nil {
		if isUniqueErr(err) {
			return engine.ActorRecord{}, fmt.Errorf("%w: actor name already taken for this agent", kit.ErrNameTaken)
		}
		return engine.ActorRecord{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		// Distinguish not_found from stale epoch conflict
		var exists int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM actors WHERE id = ?`, actor.ID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return engine.ActorRecord{}, kit.ErrNotFound
		}
		if err != nil {
			return engine.ActorRecord{}, err
		}
		return engine.ActorRecord{}, fmt.Errorf("%w: stale actor epoch %d", kit.ErrConflict, expectedEpoch)
	}
	actor.Epoch = nextEpoch
	return actor, nil
}

func (s *Store) DeleteActor(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM actors WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) ListActorSecrets(ctx context.Context, actorID string) ([]kit.SealedSecretRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, sealed_value, updated_at FROM actor_secrets WHERE actor_id = ? ORDER BY name ASC`,
		actorID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []kit.SealedSecretRecord
	for rows.Next() {
		var r kit.SealedSecretRecord
		if err := rows.Scan(&r.Name, &r.SealedValue, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetActorSecret(ctx context.Context, actorID, name string) (*kit.SealedSecretRecord, error) {
	var r kit.SealedSecretRecord
	err := s.db.QueryRowContext(ctx,
		`SELECT name, sealed_value, updated_at FROM actor_secrets WHERE actor_id = ? AND name = ?`,
		actorID, name,
	).Scan(&r.Name, &r.SealedValue, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) SetActorSecret(ctx context.Context, actorID string, sec kit.SealedSecretRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_secrets (actor_id, name, sealed_value, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(actor_id, name) DO UPDATE SET sealed_value = excluded.sealed_value, updated_at = excluded.updated_at`,
		actorID, sec.Name, sec.SealedValue, sec.UpdatedAt,
	)
	return err
}

func (s *Store) DeleteActorSecret(ctx context.Context, actorID, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM actor_secrets WHERE actor_id = ? AND name = ?`, actorID, name)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) ListActorMCPs(ctx context.Context, actorID string) ([]engine.ActorMCPRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, url, description, header_names_json, sealed_headers, updated_at FROM actor_mcps WHERE actor_id = ? ORDER BY name ASC`,
		actorID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []engine.ActorMCPRecord
	for rows.Next() {
		var (
			r         engine.ActorMCPRecord
			desc      sql.NullString
			namesJSON string
		)
		if err := rows.Scan(&r.Name, &r.URL, &desc, &namesJSON, &r.SealedHeaders, &r.UpdatedAt); err != nil {
			return nil, err
		}
		if desc.Valid {
			v := desc.String
			r.Description = &v
		}
		_ = json.Unmarshal([]byte(namesJSON), &r.HeaderNames)
		r.HeaderNames = nonNilStrings(r.HeaderNames)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) UpsertActorMCP(ctx context.Context, actorID string, mcp engine.ActorMCPRecord) error {
	namesJSON, _ := json.Marshal(nonNilStrings(mcp.HeaderNames))
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_mcps (actor_id, name, url, description, header_names_json, sealed_headers, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(actor_id, name) DO UPDATE SET
		   url = excluded.url, description = excluded.description, header_names_json = excluded.header_names_json,
		   sealed_headers = excluded.sealed_headers, updated_at = excluded.updated_at`,
		actorID, mcp.Name, mcp.URL, mcp.Description, string(namesJSON), mcp.SealedHeaders, mcp.UpdatedAt,
	)
	return err
}

func (s *Store) DeleteActorMCP(ctx context.Context, actorID, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM actor_mcps WHERE actor_id = ? AND name = ?`, actorID, name)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) ListActorEnv(ctx context.Context, actorID string) ([]kit.SealedSecretRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, sealed_value, updated_at FROM actor_env WHERE actor_id = ? ORDER BY name ASC`,
		actorID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []kit.SealedSecretRecord
	for rows.Next() {
		var r kit.SealedSecretRecord
		if err := rows.Scan(&r.Name, &r.SealedValue, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) SetActorEnv(ctx context.Context, actorID string, env kit.SealedSecretRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_env (actor_id, name, sealed_value, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(actor_id, name) DO UPDATE SET sealed_value = excluded.sealed_value, updated_at = excluded.updated_at`,
		actorID, env.Name, env.SealedValue, env.UpdatedAt,
	)
	return err
}

func (s *Store) DeleteActorEnv(ctx context.Context, actorID, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM actor_env WHERE actor_id = ? AND name = ?`, actorID, name)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) CreateActorInput(ctx context.Context, in engine.ActorInputRecord) (engine.ActorInputRecord, bool, error) {
	if in.ExternalID != nil && *in.ExternalID != "" {
		existing, err := s.getActorInputByExternalID(ctx, in.ActorID, *in.ExternalID)
		if err == nil {
			return *existing, false, nil
		}
		if !errors.Is(err, kit.ErrNotFound) {
			return engine.ActorInputRecord{}, false, err
		}
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_inputs (id, actor_id, type, payload_json, content_json, external_id, status, created_at, delivered_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ID, in.ActorID, in.Type, string(in.Payload), nullableBytes(in.Content), in.ExternalID, in.Status, in.CreatedAt, in.DeliveredAt,
	)
	if err != nil {
		if isUniqueErr(err) && in.ExternalID != nil {
			existing, getErr := s.getActorInputByExternalID(ctx, in.ActorID, *in.ExternalID)
			if getErr == nil {
				return *existing, false, nil
			}
		}
		return engine.ActorInputRecord{}, false, err
	}
	return in, true, nil
}

// FindActorInput is the input an actor was sent with externalID: ErrNotFound when there is none.
func (s *Store) FindActorInput(ctx context.Context, actorID, externalID string) (engine.ActorInputRecord, error) {
	rec, err := s.getActorInputByExternalID(ctx, actorID, externalID)
	if err != nil {
		return engine.ActorInputRecord{}, err
	}
	return *rec, nil
}

func (s *Store) getActorInputByExternalID(ctx context.Context, actorID, externalID string) (*engine.ActorInputRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, actor_id, type, payload_json, content_json, external_id, status, created_at, delivered_at
		 FROM actor_inputs WHERE actor_id = ? AND external_id = ?`,
		actorID, externalID,
	)
	return scanActorInput(row)
}

func (s *Store) ListActorInputs(ctx context.Context, actorID string, pendingOnly bool, limit int, cursor string) ([]engine.ActorInputRecord, *string, error) {
	clauses := []string{"actor_id = ?"}
	args := []any{actorID}
	if pendingOnly {
		clauses = append(clauses, "status = 'pending'")
	}
	if cursor != "" {
		curTime, curID, err := decodeKeyCursor(cursor)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: invalid cursor", kit.ErrInvalidRequest)
		}
		clauses = append(clauses, "((created_at < ?) OR (created_at = ? AND id < ?))")
		args = append(args, curTime, curTime, curID)
	}

	query := `SELECT id, actor_id, type, payload_json, content_json, external_id, status, created_at, delivered_at
		FROM actor_inputs WHERE ` + strings.Join(clauses, " AND ") + ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var items []engine.ActorInputRecord
	for rows.Next() {
		rec, err := scanActorInput(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	var nextCursor *string
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		c := encodeKeyCursor(last.CreatedAt, last.ID)
		nextCursor = &c
	}
	return items, nextCursor, nil
}

func (s *Store) CountPendingInputs(ctx context.Context, actorID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM actor_inputs WHERE actor_id = ? AND status = 'pending'`, actorID).Scan(&count)
	return count, err
}

func (s *Store) AppendMessage(ctx context.Context, actorID, role string, data []byte, createdAt int64) (protocol.ConversationEntry, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return protocol.ConversationEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == DialectPostgres {
		// Serialize concurrent per-actor appends under Postgres READ COMMITTED.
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
		actorID, seq, role, string(data), createdAt,
	); err != nil {
		return protocol.ConversationEntry{}, err
	}
	if err := tx.Commit(); err != nil {
		return protocol.ConversationEntry{}, err
	}
	return protocol.ConversationEntry{
		Seq:       seq,
		Role:      role,
		Data:      json.RawMessage(append([]byte(nil), data...)),
		CreatedAt: createdAt,
	}, nil
}

func (s *Store) ListMessages(ctx context.Context, actorID string, afterSeq, beforeSeq int64, asc bool, limit int) ([]protocol.ConversationEntry, *string, error) {
	clauses := []string{"actor_id = ?"}
	args := []any{actorID}
	if afterSeq > 0 {
		clauses = append(clauses, "seq > ?")
		args = append(args, afterSeq)
	}
	if beforeSeq > 0 {
		clauses = append(clauses, "seq < ?")
		args = append(args, beforeSeq)
	}

	order := "DESC"
	if asc {
		order = "ASC"
	}
	query := `SELECT seq, role, data_json, created_at, left_out FROM actor_messages WHERE ` +
		strings.Join(clauses, " AND ") + ` ORDER BY seq ` + order + ` LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var items []protocol.ConversationEntry
	for rows.Next() {
		var (
			e       protocol.ConversationEntry
			data    string
			leftOut int
		)
		if err := rows.Scan(&e.Seq, &e.Role, &data, &e.CreatedAt, &leftOut); err != nil {
			return nil, nil, err
		}
		e.LeftOut = leftOut == 1
		e.Data = json.RawMessage(data)
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	var nextCursor *string
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		c := fmt.Sprintf("%d", last.Seq)
		nextCursor = &c
	}
	return items, nextCursor, nil
}

func (s *Store) SetActorStoreKV(ctx context.Context, actorID, key string, value []byte, updatedAt int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_store (actor_id, key, value_json, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(actor_id, key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		actorID, key, string(value), updatedAt,
	)
	return err
}

func (s *Store) ListActorStoreKV(ctx context.Context, actorID, keyFilter string) ([]protocol.StoreEntry, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if keyFilter != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT key, value_json, updated_at FROM actor_store WHERE actor_id = ? AND key = ? ORDER BY key ASC`,
			actorID, keyFilter,
		)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT key, value_json, updated_at FROM actor_store WHERE actor_id = ? ORDER BY key ASC`,
			actorID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []protocol.StoreEntry{}
	for rows.Next() {
		var (
			e   protocol.StoreEntry
			val string
		)
		if err := rows.Scan(&e.Key, &val, &e.UpdatedAt); err != nil {
			return nil, err
		}
		e.Value = json.RawMessage(val)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) LinkActorBlob(ctx context.Context, actorID, digest, mediaType string, size int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO actor_blobs (actor_id, digest, media_type, size) VALUES (?, ?, ?, ?) ON CONFLICT (actor_id, digest) DO NOTHING`,
		actorID, digest, mediaType, size,
	)
	return err
}

func (s *Store) HasActorBlob(ctx context.Context, actorID, digest string) (string, bool, error) {
	var mediaType string
	err := s.db.QueryRowContext(ctx,
		`SELECT media_type FROM actor_blobs WHERE actor_id = ? AND digest = ?`,
		actorID, digest,
	).Scan(&mediaType)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return mediaType, true, nil
}

const selectActorCols = `SELECT
	id, name, external_id, agent_id, deployment_id, deployment_version, pinned, behind_json,
	model_provider, model_id, model_reasoning, model_reasoning_mode, accounts_json, configuration_json, cached_instructions,
	machine_id, machine_cwd, parent_id, parent_name, parent_call, status, last_turn_json, epoch, created_at, archived_at
FROM actors`

func scanActor(row rowScanner) (*engine.ActorRecord, error) {
	var (
		rec          engine.ActorRecord
		name         sql.NullString
		extID        sql.NullString
		pinned       int
		behindJSON   sql.NullString
		reasoning    string
		accountsJSON string
		configJSON   sql.NullString
		machineID    sql.NullString
		machineCwd   sql.NullString
		parentID     sql.NullString
		parentName   sql.NullString
		parentCall   sql.NullString
		status       string
		lastTurnJSON sql.NullString
		archivedAt   sql.NullInt64
	)
	err := row.Scan(
		&rec.ID, &name, &extID, &rec.AgentID, &rec.DeploymentID, &rec.DeploymentVersion, &pinned, &behindJSON,
		&rec.Model.Provider, &rec.Model.ID, &reasoning, &rec.Model.ReasoningMode, &accountsJSON, &configJSON, &rec.CachedInstructions,
		&machineID, &machineCwd, &parentID, &parentName, &parentCall, &status, &lastTurnJSON, &rec.Epoch, &rec.CreatedAt, &archivedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if name.Valid {
		v := name.String
		rec.Name = &v
	}
	if extID.Valid {
		v := extID.String
		rec.ExternalID = &v
	}
	rec.Pinned = pinned == 1
	if behindJSON.Valid {
		var b protocol.ActorBehind
		if err := json.Unmarshal([]byte(behindJSON.String), &b); err == nil {
			rec.Behind = &b
		}
	}
	rec.Model.Reasoning = protocol.Reasoning(reasoning)
	rec.Accounts = map[string]string{}
	if accountsJSON != "" {
		_ = json.Unmarshal([]byte(accountsJSON), &rec.Accounts)
	}
	if configJSON.Valid {
		var cfg map[string]any
		if err := json.Unmarshal([]byte(configJSON.String), &cfg); err == nil {
			rec.Configuration = cfg
		}
	}
	if machineID.Valid {
		v := machineID.String
		rec.MachineID = &v
	}
	if machineCwd.Valid {
		v := machineCwd.String
		rec.MachineCwd = &v
	}
	if parentID.Valid {
		v := parentID.String
		rec.ParentID = &v
	}
	if parentName.Valid {
		v := parentName.String
		rec.ParentName = &v
	}
	if parentCall.Valid {
		v := parentCall.String
		rec.ParentCall = &v
	}
	rec.Status = protocol.ActorStatus(status)
	if lastTurnJSON.Valid {
		var lt protocol.TurnEnd
		if err := json.Unmarshal([]byte(lastTurnJSON.String), &lt); err == nil {
			rec.LastTurn = &lt
		}
	}
	if archivedAt.Valid {
		v := archivedAt.Int64
		rec.ArchivedAt = &v
	}
	return &rec, nil
}

func scanActorInput(row rowScanner) (*engine.ActorInputRecord, error) {
	var (
		rec         engine.ActorInputRecord
		payload     string
		content     sql.NullString
		extID       sql.NullString
		deliveredAt sql.NullInt64
	)
	err := row.Scan(
		&rec.ID, &rec.ActorID, &rec.Type, &payload, &content, &extID, &rec.Status, &rec.CreatedAt, &deliveredAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.Payload = []byte(payload)
	if content.Valid {
		rec.Content = []byte(content.String)
	}
	if extID.Valid {
		v := extID.String
		rec.ExternalID = &v
	}
	if deliveredAt.Valid {
		v := deliveredAt.Int64
		rec.DeliveredAt = &v
	}
	return &rec, nil
}

func marshalMap(m map[string]string) (string, error) {
	if m == nil {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// nullableBytes is b as a column's text, or NULL for none.
func nullableBytes(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}
