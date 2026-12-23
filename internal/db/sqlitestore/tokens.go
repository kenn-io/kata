package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// EnsureSystemProject creates the hidden project used to anchor daemon-global
// token lifecycle events. It is idempotent so every Open can call it after the
// normal schema bootstrap path.
func (d *Store) EnsureSystemProject(ctx context.Context) error {
	return d.RetryTransient(ctx, func() error {
		_, err := d.ExecContext(ctx, `
			INSERT INTO projects(uid, name)
			VALUES(?, ?)
			ON CONFLICT(name) DO NOTHING
		`, db.SystemProjectUID, db.SystemProjectName)
		if err != nil {
			return fmt.Errorf("ensure system project: %w", err)
		}
		sys, err := d.SystemProject(ctx)
		if err != nil {
			return fmt.Errorf("ensure system project: %w", err)
		}
		if sys.UID != db.SystemProjectUID {
			return fmt.Errorf("ensure system project: %s has uid %q, want %q",
				db.SystemProjectName, sys.UID, db.SystemProjectUID)
		}
		return nil
	})
}

// SystemProject returns the hidden project row for internal token-event code.
func (d *Store) SystemProject(ctx context.Context) (db.Project, error) {
	return d.projectByIDOrNameIncludingSystem(ctx, 0, db.SystemProjectName)
}

func (d *Store) projectByIDOrNameIncludingSystem(ctx context.Context, id int64, name string) (db.Project, error) {
	var row *sql.Row
	if id != 0 {
		row = d.QueryRowContext(ctx, projectSelect+` WHERE id = ?`, id)
	} else {
		row = d.QueryRowContext(ctx, projectSelect+` WHERE name = ?`, name)
	}
	return scanProject(row)
}

func isSystemProject(p db.Project) bool {
	return p.UID == db.SystemProjectUID || p.Name == db.SystemProjectName
}

func hideSystemProject(p db.Project, err error) (db.Project, error) {
	if err != nil {
		return p, err
	}
	if isSystemProject(p) {
		return db.Project{}, db.ErrNotFound
	}
	return p, nil
}

// CreateAPIToken stores a hashed API token and appends its token.created event.
func (d *Store) CreateAPIToken(ctx context.Context, p db.CreateAPITokenParams) (db.APIToken, db.Event, error) {
	return retryWrite2(ctx, d, func() (db.APIToken, db.Event, error) {
		return d.createAPIToken(ctx, p)
	})
}

func (d *Store) createAPIToken(ctx context.Context, p db.CreateAPITokenParams) (db.APIToken, db.Event, error) {
	if strings.TrimSpace(p.PlaintextToken) == "" {
		return db.APIToken{}, db.Event{}, fmt.Errorf("token must be non-empty")
	}
	if err := db.ValidateTokenActor(p.Actor); err != nil {
		return db.APIToken{}, db.Event{}, err
	}
	p.Actor = strings.TrimSpace(p.Actor)
	if strings.TrimSpace(p.AdminActor) == "" {
		return db.APIToken{}, db.Event{}, fmt.Errorf("admin actor must be non-empty")
	}
	if p.Name != nil {
		name := strings.TrimSpace(*p.Name)
		if name == "" {
			return db.APIToken{}, db.Event{}, fmt.Errorf("token name must be non-empty")
		}
		p.Name = &name
	}
	if err := db.ValidateAPITokenGrant(p.Scope, p.ExpiresAt); err != nil {
		return db.APIToken{}, db.Event{}, err
	}
	access, err := db.NormalizeAPITokenAccess(p.Access)
	if err != nil {
		return db.APIToken{}, db.Event{}, err
	}
	p.Access = access
	initialTeams, err := db.NormalizeInitialTeams(p.TeamUIDs)
	if err != nil {
		return db.APIToken{}, db.Event{}, err
	}
	p.TeamUIDs = initialTeams
	if p.ExpiresAt != nil {
		expiresAt := p.ExpiresAt.UTC()
		p.ExpiresAt = &expiresAt
	}
	sys, err := d.SystemProject(ctx)
	if err != nil {
		return db.APIToken{}, db.Event{}, err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("begin create api token: %w", err)
	}
	defer rollbackUnlessCommitted(tx)

	if len(initialTeams) > 0 {
		if err := lockProjectAccess(ctx, tx); err != nil {
			return db.APIToken{}, db.Event{}, err
		}
	}

	hash := db.APITokenDigest(p.PlaintextToken, p.Access)
	var scopeKind, scopeProjectUID, scopeRootIssueUID any
	if p.Scope != nil {
		scopeKind = string(p.Scope.Kind)
		scopeProjectUID = p.Scope.ProjectUID
		scopeRootIssueUID = p.Scope.RootIssueUID
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO api_tokens(
			token_hash, actor, name, scope_kind, scope_project_uid, scope_root_issue_uid, expires_at, access
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		hash, strings.TrimSpace(p.Actor), nullableString(p.Name), scopeKind,
		scopeProjectUID, scopeRootIssueUID, formatOptionalSQLiteTime(p.ExpiresAt), string(p.Access))
	if err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("insert api token: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("api token last id: %w", err)
	}
	tok, err := scanAPIToken(tx.QueryRowContext(ctx, apiTokenSelect+` WHERE id = ?`, id))
	if err != nil {
		return db.APIToken{}, db.Event{}, err
	}

	for _, teamUID := range initialTeams {
		result, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(team_uid,actor) VALUES(?,?) ON CONFLICT DO NOTHING`, teamUID, p.Actor)
		if err != nil {
			return db.APIToken{}, db.Event{}, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return db.APIToken{}, db.Event{}, err
		}
		if changed > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE teams SET revision=revision+1 WHERE uid=?`, teamUID); err != nil {
				return db.APIToken{}, db.Event{}, err
			}
			if err := bumpProjectAccess(ctx, tx); err != nil {
				return db.APIToken{}, db.Event{}, err
			}
		}
	}
	payload, err := json.Marshal(db.ReplayTokenCreated{
		TeamUIDs:    initialTeams,
		TokenID:     tok.ID,
		TokenHash:   tok.TokenHash,
		TargetActor: tok.Actor,
		Name:        tok.Name,
		Scope:       tok.Scope,
		ExpiresAt:   tok.ExpiresAt,
		Access:      tok.Access,
	})
	if err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("marshal token.created payload: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   sys.ID,
		ProjectName: sys.Name,
		Type:        "token.created",
		Actor:       strings.TrimSpace(p.AdminActor),
		Payload:     string(payload),
	})
	if err != nil {
		return db.APIToken{}, db.Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("commit create api token: %w", err)
	}
	return tok, evt, nil
}

// RevokeAPIToken revokes an active API token and appends its token.revoked event.
func (d *Store) RevokeAPIToken(ctx context.Context, id int64, adminActor string) (db.APIToken, db.Event, error) {
	return retryWrite2(ctx, d, func() (db.APIToken, db.Event, error) {
		return d.revokeAPIToken(ctx, id, adminActor)
	})
}

func (d *Store) revokeAPIToken(ctx context.Context, id int64, adminActor string) (db.APIToken, db.Event, error) {
	if strings.TrimSpace(adminActor) == "" {
		return db.APIToken{}, db.Event{}, fmt.Errorf("admin actor must be non-empty")
	}
	sys, err := d.SystemProject(ctx)
	if err != nil {
		return db.APIToken{}, db.Event{}, err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("begin revoke api token: %w", err)
	}
	defer rollbackUnlessCommitted(tx)

	res, err := tx.ExecContext(ctx,
		`UPDATE api_tokens
		    SET revoked_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		  WHERE id = ? AND revoked_at IS NULL`, id)
	if err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("revoke api token: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("revoke api token rows affected: %w", err)
	}
	if n == 0 {
		return db.APIToken{}, db.Event{}, db.ErrNotFound
	}
	tok, err := scanAPIToken(tx.QueryRowContext(ctx, apiTokenSelect+` WHERE id = ?`, id))
	if err != nil {
		return db.APIToken{}, db.Event{}, err
	}
	payload, err := json.Marshal(tokenRevokedPayload{
		TokenID:     tok.ID,
		TargetActor: tok.Actor,
		Name:        tok.Name,
	})
	if err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("marshal token.revoked payload: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   sys.ID,
		ProjectName: sys.Name,
		Type:        "token.revoked",
		Actor:       strings.TrimSpace(adminActor),
		Payload:     string(payload),
	})
	if err != nil {
		return db.APIToken{}, db.Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.APIToken{}, db.Event{}, fmt.Errorf("commit revoke api token: %w", err)
	}
	return tok, evt, nil
}

// ResolveAPIToken resolves a plaintext bearer token to its active token row.
func (d *Store) ResolveAPIToken(ctx context.Context, plaintext string) (db.APIToken, error) {
	writeHash, restrictedHash := db.APITokenLookupDigests(plaintext)
	// A plaintext stored as both a write and a read token resolves to the read
	// one: 'read' sorts first, so the lower privilege wins.
	tok, err := scanAPIToken(d.QueryRowContext(ctx,
		apiTokenSelect+` WHERE ((token_hash = ? AND access = 'write') OR (token_hash = ? AND access = 'read'))
		AND revoked_at IS NULL
		AND (expires_at IS NULL OR expires_at > strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		ORDER BY access ASC LIMIT 1`,
		writeHash, restrictedHash))
	if err != nil {
		return db.APIToken{}, err
	}
	if tok.LastUsedAt != nil && time.Since(*tok.LastUsedAt) < time.Hour {
		return tok, nil
	}

	// Queued writers already hold connections. Skip a full pool and bound
	// checkout in case another writer takes the last connection after Stats.
	stats := d.Stats()
	if stats.MaxOpenConnections > 0 && stats.InUse >= stats.MaxOpenConnections {
		return tok, nil
	}
	checkout, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	conn, err := d.Conn(checkout)
	cancel()
	if err != nil {
		return tok, nil
	}
	res, err := conn.ExecContext(context.WithValue(ctx, skipBusyWriterKey{}, true), `
		 UPDATE api_tokens
		   SET last_used_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		 WHERE id = ?
		   AND revoked_at IS NULL
		   AND (expires_at IS NULL OR expires_at > strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		   AND (
		     last_used_at IS NULL OR
		     last_used_at < strftime('%Y-%m-%dT%H:%M:%fZ','now','-1 hour')
		   )`, tok.ID)
	_ = conn.Close()
	if err != nil {
		return tok, nil
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return tok, nil
	}
	if rowsAffected > 0 {
		tok, err = scanAPIToken(d.QueryRowContext(ctx, apiTokenSelect+` WHERE id = ?`, tok.ID))
		if err != nil {
			return tok, nil
		}
	}
	return tok, nil
}

// APITokenByID reads one credential without scanning unrelated tokens.
func (d *Store) APITokenByID(ctx context.Context, id int64) (db.APIToken, error) {
	token, err := scanAPIToken(d.QueryRowContext(ctx, apiTokenSelect+` WHERE id = ?`, id))
	token.TokenHash = ""
	return token, err
}

// ListAPITokens returns redacted token metadata for token-admin listing.
func (d *Store) ListAPITokens(ctx context.Context) ([]db.APIToken, error) {
	rows, err := d.QueryContext(ctx, apiTokenSelect+` ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list api tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.APIToken
	for rows.Next() {
		tok, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		tok.TokenHash = ""
		out = append(out, tok)
	}
	return out, rows.Err()
}

// IssueScopedTokenTransactionFence rechecks a scoped credential and its
// immutable root after a write transaction begins and before its first write.
func (d *Store) IssueScopedTokenTransactionFence(admitted db.APIToken) db.TransactionFence {
	return func(ctx context.Context, transaction db.Transaction) error {
		if admitted.Scope == nil || admitted.ExpiresAt == nil {
			return db.ErrNotFound
		}
		current, err := scanAPIToken(transaction.QueryRowContext(ctx,
			apiTokenSelect+` WHERE id = ?`, admitted.ID))
		if err != nil {
			return err
		}
		if !db.ActiveAPITokenGrantMatches(current, admitted, time.Now()) {
			return db.ErrNotFound
		}
		var active int
		err = transaction.QueryRowContext(ctx, `
			SELECT 1
			FROM projects AS project
			JOIN issues AS root
			  ON root.uid = ? AND root.project_id = project.id
			WHERE project.uid = ?
			  AND project.deleted_at IS NULL
			  AND root.deleted_at IS NULL
			  AND NOT EXISTS (
			    SELECT 1 FROM federation_bindings AS binding
			    WHERE binding.project_id = project.id AND binding.role = 'spoke'
			  )`, admitted.Scope.RootIssueUID, admitted.Scope.ProjectUID).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) {
			return db.ErrNotFound
		}
		if err != nil {
			return err
		}
		if active != 1 {
			return db.ErrNotFound
		}
		if err := checkIssueScopeTargets(ctx, transaction, *admitted.Scope, db.IssueScopeTargets(ctx)); err != nil {
			return err
		}
		if !time.Now().UTC().Before(*admitted.ExpiresAt) {
			return db.ErrNotFound
		}
		return nil
	}
}

const apiTokenSelect = `SELECT id, token_hash, actor, name, scope_kind, scope_project_uid, scope_root_issue_uid, expires_at, created_at, last_used_at, revoked_at, access FROM api_tokens` //nolint:gosec // SQL projection includes a token_hash column name, not a hardcoded secret.

func scanAPIToken(r rowScanner) (db.APIToken, error) {
	var tok db.APIToken
	var scopeKind, scopeProjectUID, scopeRootIssueUID sql.NullString
	err := r.Scan(&tok.ID, &tok.TokenHash, &tok.Actor, &tok.Name,
		&scopeKind, &scopeProjectUID, &scopeRootIssueUID, &tok.ExpiresAt,
		&tok.CreatedAt, &tok.LastUsedAt, &tok.RevokedAt, &tok.Access)
	if errors.Is(err, sql.ErrNoRows) {
		return db.APIToken{}, db.ErrNotFound
	}
	if err != nil {
		return db.APIToken{}, fmt.Errorf("scan api token: %w", err)
	}
	if scopeKind.Valid || scopeProjectUID.Valid || scopeRootIssueUID.Valid {
		tok.Scope = &db.APITokenScope{
			Kind:         db.APITokenScopeKind(scopeKind.String),
			ProjectUID:   scopeProjectUID.String,
			RootIssueUID: scopeRootIssueUID.String,
		}
	}
	if err := db.ValidateAPITokenGrant(tok.Scope, tok.ExpiresAt); err != nil {
		return db.APIToken{}, fmt.Errorf("scan api token grant: %w", err)
	}
	if tok.Access, err = db.NormalizeAPITokenAccess(tok.Access); err != nil {
		return db.APIToken{}, fmt.Errorf("scan api token access: %w", err)
	}
	return tok, nil
}

type tokenRevokedPayload struct {
	TokenID     int64   `json:"token_id"`
	TargetActor string  `json:"target_actor"`
	Name        *string `json:"name,omitempty"`
}

func nullableString(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func rollbackUnlessCommitted(tx *sql.Tx) {
	_ = tx.Rollback()
}
