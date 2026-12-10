package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/agents"
	"github.com/acentricai/acentric-runtime/internal/kit"
)

func (s *Store) CreateAgentWithDeployment(ctx context.Context, agent agents.AgentRecord, dep agents.DeploymentRecord) error {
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
		if isUniqueErr(err) {
			return fmt.Errorf("%w: agent %q already exists", kit.ErrNameTaken, agent.Name)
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

func (s *Store) AddDeployment(ctx context.Context, dep agents.DeploymentRecord, activate bool) (agents.AgentRecord, agents.DeploymentRecord, bool, error) {
	manifestJSON, err := json.Marshal(dep.Manifest)
	if err != nil {
		return agents.AgentRecord{}, agents.DeploymentRecord{}, false, err
	}
	defJSON, err := json.Marshal(dep.Definition)
	if err != nil {
		return agents.AgentRecord{}, agents.DeploymentRecord{}, false, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return agents.AgentRecord{}, agents.DeploymentRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	selectAgent := `SELECT id, name, active_version, active_deployment_id, latest_version, latest_deployment_id, created_at FROM agents WHERE id = ?`
	if s.dialect == DialectPostgres {
		selectAgent += ` FOR UPDATE`
	}
	agent, err := scanAgent(tx.QueryRowContext(ctx, selectAgent, dep.AgentID))
	if err != nil {
		return agents.AgentRecord{}, agents.DeploymentRecord{}, false, err
	}

	if agent.LatestDeployID != "" && dep.Hash != "" {
		latest, err := scanDeployment(tx.QueryRowContext(ctx,
			`SELECT id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at
			 FROM deployments WHERE agent_id = ? AND id = ?`,
			dep.AgentID, agent.LatestDeployID,
		))
		if err != nil && !errors.Is(err, kit.ErrNotFound) {
			return agents.AgentRecord{}, agents.DeploymentRecord{}, false, err
		}
		if latest != nil && latest.Hash == dep.Hash {
			return *agent, *latest, false, nil
		}
	}

	dep.Version = agent.LatestVersion + 1
	_, err = tx.ExecContext(ctx,
		`INSERT INTO deployments (id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		dep.ID, dep.AgentID, dep.Version, dep.Hash, dep.BlobDigest, string(manifestJSON), string(defJSON), dep.CreatedAt,
	)
	if err != nil {
		return agents.AgentRecord{}, agents.DeploymentRecord{}, false, err
	}

	agent.LatestVersion = dep.Version
	agent.LatestDeployID = dep.ID
	if activate {
		agent.ActiveVersion = dep.Version
		agent.ActiveDeployID = dep.ID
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
		return agents.AgentRecord{}, agents.DeploymentRecord{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return agents.AgentRecord{}, agents.DeploymentRecord{}, false, err
	}
	return *agent, dep, true, nil
}

func (s *Store) GetAgent(ctx context.Context, idOrName string) (*agents.AgentRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, active_version, active_deployment_id, latest_version, latest_deployment_id, created_at
		 FROM agents WHERE id = ? OR name = ? LIMIT 1`,
		idOrName, idOrName,
	)
	return scanAgent(row)
}

func (s *Store) ListAgents(ctx context.Context, nameFilter string, limit int, cursor string) ([]agents.AgentRecord, *string, error) {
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
			return nil, nil, fmt.Errorf("%w: invalid cursor", kit.ErrInvalidRequest)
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

	var items []agents.AgentRecord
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

func (s *Store) SetAgentActiveVersion(ctx context.Context, agentID string, version int) (agents.AgentRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return agents.AgentRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var depID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM deployments WHERE agent_id = ? AND version = ?`, agentID, version).Scan(&depID)
	if errors.Is(err, sql.ErrNoRows) {
		return agents.AgentRecord{}, fmt.Errorf("%w: deployment version %d not found", kit.ErrNotFound, version)
	}
	if err != nil {
		return agents.AgentRecord{}, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE agents SET active_version = ?, active_deployment_id = ? WHERE id = ?`,
		version, depID, agentID,
	); err != nil {
		return agents.AgentRecord{}, err
	}

	agent, err := scanAgent(tx.QueryRowContext(ctx,
		`SELECT id, name, active_version, active_deployment_id, latest_version, latest_deployment_id, created_at FROM agents WHERE id = ?`,
		agentID,
	))
	if err != nil {
		return agents.AgentRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return agents.AgentRecord{}, err
	}
	return *agent, nil
}

func (s *Store) DeleteAgent(ctx context.Context, agentID string, force bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	selectAgent := `SELECT 1 FROM agents WHERE id = ?`
	if s.dialect == DialectPostgres {
		selectAgent += ` FOR UPDATE`
	}
	var exists int
	if err := tx.QueryRowContext(ctx, selectAgent, agentID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return kit.ErrNotFound
	} else if err != nil {
		return err
	}

	if !force {
		var actorCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM actors WHERE agent_id = ?`, agentID).Scan(&actorCount); err != nil {
			return err
		}
		if actorCount > 0 {
			return fmt.Errorf("%w: agent still has %d actor(s); pass ?force=true to delete", kit.ErrConflict, actorCount)
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM agents WHERE id = ?`, agentID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetDeployment(ctx context.Context, agentID, deployID string) (*agents.DeploymentRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at
		 FROM deployments WHERE agent_id = ? AND id = ?`,
		agentID, deployID,
	)
	return scanDeployment(row)
}

func (s *Store) GetDeploymentByVersion(ctx context.Context, agentID string, version int) (*agents.DeploymentRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, agent_id, version, hash, blob_digest, manifest_json, definition_json, created_at
		 FROM deployments WHERE agent_id = ? AND version = ?`,
		agentID, version,
	)
	return scanDeployment(row)
}

func (s *Store) ListDeployments(ctx context.Context, agentID string, limit int, cursor string) ([]agents.DeploymentRecord, *string, error) {
	var (
		clauses = []string{"agent_id = ?"}
		args    = []any{agentID}
	)
	if cursor != "" {
		curTime, curID, err := decodeKeyCursor(cursor)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: invalid cursor", kit.ErrInvalidRequest)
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

	var items []agents.DeploymentRecord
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

func (s *Store) ListAgentSecrets(ctx context.Context, agentID string) ([]kit.SealedSecretRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name, sealed_value, updated_at FROM agent_secrets WHERE agent_id = ? ORDER BY name ASC`,
		agentID,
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

func (s *Store) GetAgentSecret(ctx context.Context, agentID, name string) (*kit.SealedSecretRecord, error) {
	var r kit.SealedSecretRecord
	err := s.db.QueryRowContext(ctx,
		`SELECT name, sealed_value, updated_at FROM agent_secrets WHERE agent_id = ? AND name = ?`,
		agentID, name,
	).Scan(&r.Name, &r.SealedValue, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) SetAgentSecret(ctx context.Context, agentID string, sec kit.SealedSecretRecord) error {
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
		return kit.ErrNotFound
	}
	return nil
}

func scanAgent(row rowScanner) (*agents.AgentRecord, error) {
	var rec agents.AgentRecord
	err := row.Scan(
		&rec.ID, &rec.Name, &rec.ActiveVersion, &rec.ActiveDeployID,
		&rec.LatestVersion, &rec.LatestDeployID, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func scanDeployment(row rowScanner) (*agents.DeploymentRecord, error) {
	var (
		rec          agents.DeploymentRecord
		manifestJSON string
		defJSON      string
	)
	err := row.Scan(
		&rec.ID, &rec.AgentID, &rec.Version, &rec.Hash, &rec.BlobDigest,
		&manifestJSON, &defJSON, &rec.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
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
