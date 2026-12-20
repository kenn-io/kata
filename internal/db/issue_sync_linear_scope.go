package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/lazyre"
)

var linearUUIDPattern = lazyre.New(`^(?:[0-9a-fA-F]{32}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)

// CanonicalLinearID normalizes compact or hyphenated UUIDs to lowercase with hyphens.
func CanonicalLinearID(value string) (string, error) {
	if !linearUUIDPattern.MatchString(value) {
		return "", fmt.Errorf("linear identity must be a UUID")
	}
	s := strings.ToLower(strings.ReplaceAll(value, "-", ""))
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:], nil
}

type linearTeam struct {
	projectID       int64
	workspace, team string
}

// A team may have one whole-team binding or several project bindings.
// Disabled rows still reserve their scope because they can be re-enabled.
type linearScopes map[linearTeam]bool

func (scopes linearScopes) add(projectID int64, remote string) error {
	parts := strings.Split(remote, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return fmt.Errorf("%w: expected Linear workspace/team[/project]", ErrImportValidation)
	}
	for _, part := range parts {
		if canonical, err := CanonicalLinearID(part); err != nil || canonical != part {
			return fmt.Errorf("%w: expected canonical Linear UUIDs", ErrImportValidation)
		}
	}
	team := linearTeam{projectID, parts[0], parts[1]}
	wholeTeam := len(parts) == 2
	if previous, ok := scopes[team]; ok && previous != wholeTeam {
		return fmt.Errorf("%w: Linear team and project scopes overlap; choose one scope for this team", ErrImportValidation)
	}
	scopes[team] = wholeTeam
	return nil
}

// RejectOverlappingLinearScopes prevents team and project imports from
// creating independent mappings for the same remote issue. The caller must
// hold the project binding lock for the duration of its transaction.
func RejectOverlappingLinearScopes(ctx context.Context, tx *sql.Tx, p UpsertIssueSyncBindingParams) error {
	if p.Provider != "linear" {
		return nil
	}
	scopes := make(linearScopes)
	if err := scopes.add(p.ProjectID, p.RemoteID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT remote_id FROM issue_sync_bindings WHERE project_id=$1 AND provider=$2`, p.ProjectID, p.Provider)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var remote string
		if err := rows.Scan(&remote); err != nil {
			return err
		}
		if err := scopes.add(p.ProjectID, remote); err != nil {
			return err
		}
	}
	return rows.Err()
}
