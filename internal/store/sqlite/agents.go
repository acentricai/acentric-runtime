package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/core"
)

func (s *Store) CreateAgentWithDeployment(ctx context.Context, agent core.AgentRecord, dep core.DeploymentRecord) error {
	manifestJSON, err := json.Marshal(dep.Manifest)
	if err != nil {
		return err
	}
	defJSON, err := json.Marshal(dep.Definition)
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO agents (id, name, active_version, active_deployment_id, latest_version, latest_deployment_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		agent.ID, agent.Name, agent.ActiveVersion, agent.ActiveDeployID, agent.LatestVersion, agent.LatestDeployID, agent.CreatedAt,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("%w: agent %q already exists", core.ErrNameTaken, agent.Name)
		}
		return err
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO deployments (id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		dep.ID, dep.AgentID, dep.Version, dep.Hash, dep.BlobDigest, string(manifestJSON), string(defJSON), dep.CreatedAt,
	)
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (s *Store) AddDeployment(ctx context.Context, dep core.DeploymentRecord, activate bool) (core.AgentRecord, error) {
	manifestJSON, err := json.Marshal(dep.Manifest)
	if err != nil {
		return core.AgentRecord{}, err
	}
	defJSON, err := json.Marshal(dep.Definition)
	if err != nil {
		return core.AgentRecord{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.AgentRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO deployments (id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		dep.ID, dep.AgentID, dep.Version, dep.Hash, dep.BlobDigest, string(manifestJSON), string(defJSON), dep.CreatedAt,
	)
	if err != nil {
		return core.AgentRecord{}, err
	}

	if activate {
		_, err = tx.ExecContext(ctx,
			`UPDATE agents SET active_version = ?, active_deployment_id = ?, latest_version = ?, latest_deployment_id = ? WHERE id = ?`,
			dep.Version, dep.ID, dep.Version, dep.ID, dep.AgentID,
		)
	} else {
		_, err = tx.ExecContext(ctx,
			`UPDATE agents SET latest_version = ?, latest_deployment_id = ? WHERE id = ?`,
			dep.Version, dep.ID, dep.AgentID,
		)
	}
	if err != nil {
		return core.AgentRecord{}, err
	}

	row := tx.QueryRowContext(ctx,
		`SELECT id, name, active_version, active_deployment_id, latest_version, latest_deployment_id, created_at FROM agents WHERE id = ?`,
		dep.AgentID,
	)
	agent, err := scanAgent(row)
	if err != nil {
		return core.AgentRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return core.AgentRecord{}, err
	}
	return *agent, nil
}

func (s *Store) GetAgent(ctx context.Context, idOrName string) (*core.AgentRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, active_version, active_deployment_id, latest_version, latest_deployment_id, created_at
		 FROM agents WHERE id = ? OR name = ? LIMIT 1`,
		idOrName, idOrName,
	)
	return scanAgent(row)
}

func (s *Store) ListAgents(ctx context.Context, nameFilter string, limit int, cursor string) ([]core.AgentRecord, *string, error) {
	var (
		clauses []string
		args    []any
	)
	if nameFilter != "" {
		clauses = append(clauses, "name = ?")
		args = append(args, nameFilter)
	}
	if cursor != "" {
		curTime, curID, err := decodeKeyCursor(cursor)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: invalid cursor", core.ErrInvalidRequest)
		}
		clauses = append(clauses, "((created_at < ?) OR (created_at = ? AND id < ?))")
		args = append(args, curTime, curTime, curID)
	}

	query := `SELECT id, name, active_version, active_deployment_id, latest_version, latest_deployment_id, created_at FROM agents`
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

	var items []core.AgentRecord
	for rows.Next() {
		rec, err := scanAgent(rows)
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

func (s *Store) SetAgentActiveVersion(ctx context.Context, agentID string, version int) (core.AgentRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.AgentRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var depID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM deployments WHERE agent_id = ? AND version = ?`, agentID, version).Scan(&depID)
	if errors.Is(err, sql.ErrNoRows) {
		return core.AgentRecord{}, fmt.Errorf("%w: deployment version %d not found", core.ErrNotFound, version)
	}
	if err != nil {
		return core.AgentRecord{}, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE agents SET active_version = ?, active_deployment_id = ? WHERE id = ?`,
		version, depID, agentID,
	); err != nil {
		return core.AgentRecord{}, err
	}

	agent, err := scanAgent(tx.QueryRowContext(ctx,
		`SELECT id, name, active_version, active_deployment_id, latest_version, latest_deployment_id, created_at FROM agents WHERE id = ?`,
		agentID,
	))
	if err != nil {
		return core.AgentRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return core.AgentRecord{}, err
	}
	return *agent, nil
}

func (s *Store) DeleteAgent(ctx context.Context, agentID string, force bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM agents WHERE id = ?`, agentID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return core.ErrNotFound
	} else if err != nil {
		return err
	}

	if !force {
		var actorCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM actors WHERE agent_id = ?`, agentID).Scan(&actorCount); err != nil {
			return err
		}
		if actorCount > 0 {
			return fmt.Errorf("%w: agent still has %d actor(s); pass ?force=true to delete", core.ErrConflict, actorCount)
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM agents WHERE id = ?`, agentID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetDeployment(ctx context.Context, agentID, deployID string) (*core.DeploymentRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at
		 FROM deployments WHERE agent_id = ? AND id = ?`,
		agentID, deployID,
	)
	return scanDeployment(row)
}

func (s *Store) GetDeploymentByVersion(ctx context.Context, agentID string, version int) (*core.DeploymentRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at
		 FROM deployments WHERE agent_id = ? AND version = ?`,
		agentID, version,
	)
	return scanDeployment(row)
}

func (s *Store) ListDeployments(ctx context.Context, agentID string, limit int, cursor string) ([]core.DeploymentRecord, *string, error) {
	var (
		clauses = []string{"agent_id = ?"}
		args    = []any{agentID}
	)
	if cursor != "" {
		curTime, curID, err := decodeKeyCursor(cursor)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: invalid cursor", core.ErrInvalidRequest)
		}
		clauses = append(clauses, "((version < ?) OR (version = ? AND id < ?))")
		args = append(args, curTime, curTime, curID)
	}

	query := `SELECT id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at
		FROM deployments WHERE ` + strings.Join(clauses, " AND ") + ` ORDER BY version DESC, id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var items []core.DeploymentRecord
	for rows.Next() {
		rec, err := scanDeployment(rows)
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
		c := encodeKeyCursor(int64(last.Version), last.ID)
		nextCursor = &c
	}
	return items, nextCursor, nil
}

func (s *Store) ListAgentSecrets(ctx context.Context, agentID string) ([]core.SealedSecretRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, sealed_value, updated_at FROM agent_secrets WHERE agent_id = ? ORDER BY name ASC`,
		agentID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []core.SealedSecretRecord
	for rows.Next() {
		var r core.SealedSecretRecord
		if err := rows.Scan(&r.Name, &r.SealedValue, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetAgentSecret(ctx context.Context, agentID, name string) (*core.SealedSecretRecord, error) {
	var r core.SealedSecretRecord
	err := s.db.QueryRowContext(ctx,
		`SELECT name, sealed_value, updated_at FROM agent_secrets WHERE agent_id = ? AND name = ?`,
		agentID, name,
	).Scan(&r.Name, &r.SealedValue, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) SetAgentSecret(ctx context.Context, agentID string, sec core.SealedSecretRecord) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO agent_secrets (agent_id, name, sealed_value, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(agent_id, name) DO UPDATE SET sealed_value = excluded.sealed_value, updated_at = excluded.updated_at`,
		agentID, sec.Name, sec.SealedValue, sec.UpdatedAt,
	)
	return err
}

func (s *Store) DeleteAgentSecret(ctx context.Context, agentID, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM agent_secrets WHERE agent_id = ? AND name = ?`, agentID, name)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

func scanAgent(row rowScanner) (*core.AgentRecord, error) {
	var rec core.AgentRecord
	err := row.Scan(
		&rec.ID, &rec.Name, &rec.ActiveVersion, &rec.ActiveDeployID,
		&rec.LatestVersion, &rec.LatestDeployID, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func scanDeployment(row rowScanner) (*core.DeploymentRecord, error) {
	var (
		rec          core.DeploymentRecord
		manifestJSON string
		defJSON      string
	)
	err := row.Scan(
		&rec.ID, &rec.AgentID, &rec.Version, &rec.Hash, &rec.BlobDigest,
		&manifestJSON, &defJSON, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(manifestJSON), &rec.Manifest); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(defJSON), &rec.Definition); err != nil {
		return nil, err
	}
	return &rec, nil
}
