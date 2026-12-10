package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/acentricai/acentric-runtime/internal/kit"
	"github.com/acentricai/acentric-runtime/internal/machines"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

func (s *Store) CreateMachine(ctx context.Context, m machines.MachineRecord) error {
	var sandboxAccountID *string
	var sandboxJSON *string
	if m.Sandbox != nil {
		acc := m.Sandbox.Account
		sandboxAccountID = &acc
		b, err := json.Marshal(m.Sandbox)
		if err != nil {
			return err
		}
		str := string(b)
		sandboxJSON = &str
	}
	enrolled := boolInt(m.Enrolled)
	online := boolInt(m.Online)
	agents, err := json.Marshal(m.Agents)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO machines (
			id, name, kind, enrolled, public_key, enrol_token_hash, enrol_expires_at,
			online, os, arch, home, hostname, version, sandbox_account_id, sandbox_json,
			created_at, enrolled_at, last_seen_at, last_activity_at, agents_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Name, string(m.Kind), enrolled, m.PublicKey, m.EnrolTokenHash, m.EnrolExpiresAt,
		online, m.OS, m.Arch, m.Home, m.Hostname, m.Version, sandboxAccountID, sandboxJSON,
		m.CreatedAt, m.EnrolledAt, m.LastSeenAt, m.LastActivityAt, string(agents),
	)
	if err != nil {
		if isUniqueErr(err) {
			return fmt.Errorf("%w: machine name %q already exists", kit.ErrNameTaken, m.Name)
		}
		return err
	}
	return nil
}

func (s *Store) GetMachine(ctx context.Context, idOrName string) (*machines.MachineRecord, error) {
	row := s.db.QueryRowContext(ctx, selectMachineCols+` WHERE id = ? OR name = ? LIMIT 1`, idOrName, idOrName)
	return scanMachine(row)
}

func (s *Store) ListMachines(ctx context.Context, name, kind, accountID string) ([]machines.MachineRecord, error) {
	var (
		clauses []string
		args    []any
	)
	if name != "" {
		clauses = append(clauses, "name = ?")
		args = append(args, name)
	}
	if kind != "" {
		clauses = append(clauses, "kind = ?")
		args = append(args, kind)
	}
	if accountID != "" {
		clauses = append(clauses, "sandbox_account_id = ?")
		args = append(args, accountID)
	}
	q := selectMachineCols
	if len(clauses) > 0 {
		q += " WHERE " + strings.Join(clauses, " AND ")
	}
	q += " ORDER BY created_at DESC, id DESC"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []machines.MachineRecord
	for rows.Next() {
		rec, err := scanMachine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (s *Store) UpdateMachine(ctx context.Context, m machines.MachineRecord) error {
	var sandboxAccountID *string
	var sandboxJSON *string
	if m.Sandbox != nil {
		acc := m.Sandbox.Account
		sandboxAccountID = &acc
		b, err := json.Marshal(m.Sandbox)
		if err != nil {
			return err
		}
		str := string(b)
		sandboxJSON = &str
	}
	agents, err := json.Marshal(m.Agents)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE machines
		 SET name = ?, enrolled = ?, public_key = ?, enrol_token_hash = ?, enrol_expires_at = ?,
		     online = ?, os = ?, arch = ?, home = ?, hostname = ?, version = ?,
		     sandbox_account_id = ?, sandbox_json = ?, enrolled_at = ?, last_seen_at = ?, last_activity_at = ?,
		     agents_json = ?
		 WHERE id = ?`,
		m.Name, boolInt(m.Enrolled), m.PublicKey, m.EnrolTokenHash, m.EnrolExpiresAt,
		boolInt(m.Online), m.OS, m.Arch, m.Home, m.Hostname, m.Version,
		sandboxAccountID, sandboxJSON, m.EnrolledAt, m.LastSeenAt, m.LastActivityAt,
		string(agents), m.ID,
	)
	if err != nil {
		if isUniqueErr(err) {
			return fmt.Errorf("%w: machine name %q already exists", kit.ErrNameTaken, m.Name)
		}
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

// MachinesOfActors are the machines the actors of the agents that are not archived, or the
// actors, work on.
func (s *Store) MachinesOfActors(ctx context.Context, agentIDs, actorIDs []string) ([]string, error) {
	if len(agentIDs) == 0 && len(actorIDs) == 0 {
		return nil, nil
	}
	marks := func(n int) string {
		if n == 0 {
			return "NULL"
		}
		return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
	}
	args := make([]any, 0, len(agentIDs)+len(actorIDs))
	for _, id := range agentIDs {
		args = append(args, id)
	}
	for _, id := range actorIDs {
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT machine_id FROM actors
		 WHERE machine_id IS NOT NULL
		   AND ((agent_id IN (`+marks(len(agentIDs))+`) AND status != 'archived')
		     OR id IN (`+marks(len(actorIDs))+`))`, args...)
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

func (s *Store) DeleteMachine(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM machines WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) NextMachineCommandID(ctx context.Context, machineID string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO machine_command_counters (machine_id, seq) VALUES (?, 1)
		 ON CONFLICT(machine_id) DO UPDATE SET seq = machine_command_counters.seq + 1`,
		machineID,
	); err != nil {
		return "", err
	}
	var seq int
	if err := tx.QueryRowContext(ctx, `SELECT seq FROM machine_command_counters WHERE machine_id = ?`, machineID).Scan(&seq); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return fmt.Sprintf("c%d", seq), nil
}

func (s *Store) CreateMachineCommand(ctx context.Context, c machines.MachineCommandRecord) error {
	var imgJSON *string
	if len(c.Images) > 0 {
		b, _ := json.Marshal(c.Images)
		str := string(b)
		imgJSON = &str
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO machine_commands (
			id, machine_id, command, cwd, timeout, status, exit_code, stopped_by,
			ran_ms, bytes, lines, tail, log, error, images_json, started_at, ended_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.MachineID, c.Command, c.Cwd, c.Timeout, c.Status, c.Exit, c.StoppedBy,
		c.RanMs, c.Bytes, c.Lines, c.Tail, c.Log, c.Error, imgJSON, c.StartedAt, c.EndedAt,
	)
	return err
}

func (s *Store) GetMachineCommand(ctx context.Context, machineID, cmdID string) (*machines.MachineCommandRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, machine_id, command, cwd, timeout, status, exit_code, stopped_by,
		        ran_ms, bytes, lines, tail, log, error, images_json, started_at, ended_at
		 FROM machine_commands WHERE machine_id = ? AND id = ?`,
		machineID, cmdID,
	)
	return scanMachineCommand(row)
}

func (s *Store) ListMachineCommands(ctx context.Context, machineID string, limit int) ([]machines.MachineCommandRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, machine_id, command, cwd, timeout, status, exit_code, stopped_by,
		        ran_ms, bytes, lines, tail, log, error, images_json, started_at, ended_at
		 FROM machine_commands WHERE machine_id = ? ORDER BY started_at DESC, id DESC LIMIT ?`,
		machineID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []machines.MachineCommandRecord
	for rows.Next() {
		rec, err := scanMachineCommand(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (s *Store) UpdateMachineCommand(ctx context.Context, c machines.MachineCommandRecord) error {
	var imgJSON *string
	if len(c.Images) > 0 {
		b, _ := json.Marshal(c.Images)
		str := string(b)
		imgJSON = &str
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE machine_commands
		 SET status = ?, exit_code = ?, stopped_by = ?, ran_ms = ?, bytes = ?, lines = ?,
		     tail = ?, log = ?, error = ?, images_json = ?, ended_at = ?
		 WHERE machine_id = ? AND id = ?`,
		c.Status, c.Exit, c.StoppedBy, c.RanMs, c.Bytes, c.Lines,
		c.Tail, c.Log, c.Error, imgJSON, c.EndedAt,
		c.MachineID, c.ID,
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

// --- Sandbox Accounts & Templates ---

func (s *Store) CreateSandboxAccount(ctx context.Context, acc machines.SandboxAccountRecord) error {
	cfgJSON, err := marshalMap(acc.Config)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sandbox_accounts (id, provider, name, account_label, config_json, sealed_api_key, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		acc.ID, acc.Provider, acc.Name, acc.AccountLabel, cfgJSON, acc.SealedAPIKey, acc.CreatedAt,
	)
	if err != nil {
		if isUniqueErr(err) {
			return fmt.Errorf("%w: sandbox account name %q already exists", kit.ErrNameTaken, acc.Name)
		}
		return err
	}
	return nil
}

func (s *Store) GetSandboxAccount(ctx context.Context, idOrName string) (*machines.SandboxAccountRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, provider, name, account_label, config_json, sealed_api_key, created_at
		 FROM sandbox_accounts WHERE id = ? OR name = ? LIMIT 1`,
		idOrName, idOrName,
	)
	return scanSandboxAccount(row)
}

func (s *Store) ListSandboxAccounts(ctx context.Context, provider string) ([]machines.SandboxAccountRecord, error) {
	q := `SELECT id, provider, name, account_label, config_json, sealed_api_key, created_at FROM sandbox_accounts`
	var args []any
	if provider != "" {
		q += ` WHERE provider = ?`
		args = append(args, provider)
	}
	q += ` ORDER BY created_at DESC, id DESC`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []machines.SandboxAccountRecord
	for rows.Next() {
		rec, err := scanSandboxAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSandboxAccount(ctx context.Context, acc machines.SandboxAccountRecord) error {
	cfgJSON, err := marshalMap(acc.Config)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE sandbox_accounts SET name = ?, account_label = ?, config_json = ?, sealed_api_key = ? WHERE id = ?`,
		acc.Name, acc.AccountLabel, cfgJSON, acc.SealedAPIKey, acc.ID,
	)
	if err != nil {
		if isUniqueErr(err) {
			return fmt.Errorf("%w: sandbox account name %q already exists", kit.ErrNameTaken, acc.Name)
		}
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) DeleteSandboxAccount(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sandbox_accounts WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

func (s *Store) CountAccountSandboxes(ctx context.Context, accountID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM machines WHERE kind = 'sandbox' AND sandbox_account_id = ?`, accountID).Scan(&count)
	return count, err
}

func (s *Store) CreateSandboxTemplate(ctx context.Context, tpl machines.SandboxTemplateRecord) error {
	srcJSON, err := json.Marshal(templateSource{Script: tpl.Script})
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sandbox_templates (id, account_id, name, is_base, provider_template_id, source_json, status, output, error, created_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		tpl.ID, tpl.AccountID, tpl.Name, boolInt(tpl.Base), tpl.ProviderTemplateID, string(srcJSON),
		tpl.Status, tpl.Output, tpl.Error, tpl.CreatedAt, tpl.FinishedAt,
	)
	if err != nil {
		if isUniqueErr(err) {
			return fmt.Errorf("%w: template name %q already exists", kit.ErrNameTaken, tpl.Name)
		}
		return err
	}
	return nil
}

func (s *Store) GetSandboxTemplate(ctx context.Context, accountID, idOrName string) (*machines.SandboxTemplateRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, account_id, name, is_base, provider_template_id, source_json, status, output, error, created_at, finished_at
		 FROM sandbox_templates WHERE account_id = ? AND (id = ? OR name = ?) LIMIT 1`,
		accountID, idOrName, idOrName,
	)
	return scanSandboxTemplate(row)
}

func (s *Store) ListSandboxTemplates(ctx context.Context, accountID string) ([]machines.SandboxTemplateRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, account_id, name, is_base, provider_template_id, source_json, status, output, error, created_at, finished_at
		 FROM sandbox_templates WHERE account_id = ? ORDER BY is_base DESC, created_at DESC`,
		accountID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []machines.SandboxTemplateRecord
	for rows.Next() {
		rec, err := scanSandboxTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSandboxTemplate(ctx context.Context, tpl machines.SandboxTemplateRecord) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE sandbox_templates SET provider_template_id = ?, status = ?, output = ?, error = ?, finished_at = ? WHERE id = ?`,
		tpl.ProviderTemplateID, tpl.Status, tpl.Output, tpl.Error, tpl.FinishedAt, tpl.ID,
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

func (s *Store) DeleteSandboxTemplate(ctx context.Context, accountID, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sandbox_templates WHERE account_id = ? AND id = ?`, accountID, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return kit.ErrNotFound
	}
	return nil
}

const selectMachineCols = `SELECT
	id, name, kind, enrolled, public_key, enrol_token_hash, enrol_expires_at,
	online, os, arch, home, hostname, version, sandbox_json,
	created_at, enrolled_at, last_seen_at, last_activity_at, agents_json
FROM machines`

func scanMachine(row rowScanner) (*machines.MachineRecord, error) {
	var (
		rec         machines.MachineRecord
		kind        string
		enrolled    int
		online      int
		enrolExp    sql.NullInt64
		osStr       sql.NullString
		archStr     sql.NullString
		homeStr     sql.NullString
		hostStr     sql.NullString
		verStr      sql.NullString
		sandboxJSON sql.NullString
		enrolledAt  sql.NullInt64
		lastSeenAt  sql.NullInt64
		agentsJSON  string
	)
	err := row.Scan(
		&rec.ID, &rec.Name, &kind, &enrolled, &rec.PublicKey, &rec.EnrolTokenHash, &enrolExp,
		&online, &osStr, &archStr, &homeStr, &hostStr, &verStr, &sandboxJSON,
		&rec.CreatedAt, &enrolledAt, &lastSeenAt, &rec.LastActivityAt, &agentsJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(agentsJSON), &rec.Agents); err != nil {
		return nil, fmt.Errorf("the agents of machine %s: %w", rec.ID, err)
	}
	rec.Kind = protocol.MachineKind(kind)
	rec.Enrolled = enrolled == 1
	rec.Online = online == 1
	rec.EnrolExpiresAt = nullInt64Ptr(enrolExp)
	rec.OS = nullStrPtr(osStr)
	rec.Arch = nullStrPtr(archStr)
	rec.Home = nullStrPtr(homeStr)
	rec.Hostname = nullStrPtr(hostStr)
	rec.Version = nullStrPtr(verStr)
	rec.EnrolledAt = nullInt64Ptr(enrolledAt)
	rec.LastSeenAt = nullInt64Ptr(lastSeenAt)
	if sandboxJSON.Valid {
		var sd protocol.SandboxDetails
		if err := json.Unmarshal([]byte(sandboxJSON.String), &sd); err == nil {
			rec.Sandbox = &sd
		}
	}
	return &rec, nil
}

func scanMachineCommand(row rowScanner) (*machines.MachineCommandRecord, error) {
	var (
		rec     machines.MachineCommandRecord
		exit    sql.NullInt64
		imgJSON sql.NullString
		endedAt sql.NullInt64
	)
	err := row.Scan(
		&rec.ID, &rec.MachineID, &rec.Command, &rec.Cwd, &rec.Timeout, &rec.Status, &exit, &rec.StoppedBy,
		&rec.RanMs, &rec.Bytes, &rec.Lines, &rec.Tail, &rec.Log, &rec.Error, &imgJSON, &rec.StartedAt, &endedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if exit.Valid {
		v := int(exit.Int64)
		rec.Exit = &v
	}
	if imgJSON.Valid {
		_ = json.Unmarshal([]byte(imgJSON.String), &rec.Images)
	}
	rec.EndedAt = nullInt64Ptr(endedAt)
	return &rec, nil
}

func scanSandboxAccount(row rowScanner) (*machines.SandboxAccountRecord, error) {
	var (
		rec     machines.SandboxAccountRecord
		label   sql.NullString
		cfgJSON string
	)
	err := row.Scan(&rec.ID, &rec.Provider, &rec.Name, &label, &cfgJSON, &rec.SealedAPIKey, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.AccountLabel = nullStrPtr(label)
	rec.Config = map[string]string{}
	_ = json.Unmarshal([]byte(cfgJSON), &rec.Config)
	return &rec, nil
}

func scanSandboxTemplate(row rowScanner) (*machines.SandboxTemplateRecord, error) {
	var (
		rec        machines.SandboxTemplateRecord
		isBase     int
		provTplID  sql.NullString
		srcJSON    string
		errStr     sql.NullString
		finishedAt sql.NullInt64
	)
	err := row.Scan(
		&rec.ID, &rec.AccountID, &rec.Name, &isBase, &provTplID, &srcJSON,
		&rec.Status, &rec.Output, &errStr, &rec.CreatedAt, &finishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kit.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rec.Base = isBase == 1
	rec.ProviderTemplateID = nullStrPtr(provTplID)
	var src templateSource
	_ = json.Unmarshal([]byte(srcJSON), &src)
	rec.Script = src.Script
	rec.Error = nullStrPtr(errStr)
	rec.FinishedAt = nullInt64Ptr(finishedAt)
	return &rec, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullInt64Ptr(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

// templateSource is what a template is built from, as its row keeps it.
type templateSource struct {
	Script string `json:"script,omitempty"`
}

// ResolveAgentID implements machines.AgentResolver by looking up an agent by ID or name.
func (s *Store) ResolveAgentID(ctx context.Context, idOrName string) (string, error) {
	a, err := s.GetAgent(ctx, idOrName)
	if err != nil {
		return "", err
	}
	return a.ID, nil
}
