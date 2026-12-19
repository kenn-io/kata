package pgstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationcoord"
)

func readDirectReceiptStateTx(ctx context.Context, tx *sql.Tx, projectID int64) (db.DirectReceiptState, error) {
	var state db.DirectReceiptState
	var raw string
	var projectUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1 AND deleted_at IS NULL`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return state, db.ErrNotFound
		}
		return state, err
	}
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.DirectReceiptMetadataKey(projectUID)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	return db.DecodeDirectReceiptState(raw)
}

// DirectReceiptState reads the local negotiated direct-receipt cursor.
func (s *Store) DirectReceiptState(ctx context.Context, projectID int64) (db.DirectReceiptState, error) {
	var state db.DirectReceiptState
	var projectUID string
	if err := s.QueryRowContext(ctx, `SELECT uid FROM projects WHERE id=$1 AND deleted_at IS NULL`, projectID).Scan(&projectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return state, db.ErrNotFound
		}
		return state, err
	}
	if !db.ProjectAttributionVisible(ctx, projectUID) {
		return state, db.ErrNotFound
	}
	var raw string
	err := s.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.DirectReceiptMetadataKey(projectUID)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	return db.DecodeDirectReceiptState(raw)
}

func readDirectRootTransitionsTx(ctx context.Context, tx *sql.Tx, projectUID string) ([]db.RootKeyTransition, error) {
	rows, err := tx.QueryContext(ctx, `SELECT value FROM meta WHERE key >= $1 AND key < $2 ORDER BY key`, db.RootKeyTransitionMetadataPrefix+projectUID+".", db.RootKeyTransitionMetadataPrefix+projectUID+"/")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var transitions []db.RootKeyTransition
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var transition db.RootKeyTransition
		if err := json.Unmarshal([]byte(raw), &transition, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		transitions = append(transitions, transition)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, transition := range transitions {
		previous, err := rootPinTx(ctx, tx, projectUID, transition.PreviousKeyID)
		if err != nil {
			return nil, err
		}
		if err := db.VerifyRootKeyTransition(previous, transition); err != nil {
			return nil, err
		}
		if _, err := rootPinTx(ctx, tx, projectUID, transition.Next.KeyID); err != nil {
			return nil, err
		}
	}
	return transitions, nil
}

func directRootTransitionChainTx(ctx context.Context, tx *sql.Tx, active db.RootKeyPin, transitions []db.RootKeyTransition) (db.RootKeyPin, []db.RootKeyTransition, error) {
	root := active
	var chain []db.RootKeyTransition
	seen := make(map[string]bool)
	for {
		if seen[root.KeyID] {
			return db.RootKeyPin{}, nil, errors.New("cyclic root key transition chain")
		}
		seen[root.KeyID] = true
		var found *db.RootKeyTransition
		for i := range transitions {
			if transitions[i].Next.KeyID == root.KeyID {
				found = &transitions[i]
				break
			}
		}
		if found == nil {
			return root, chain, nil
		}
		previous, err := rootPinTx(ctx, tx, root.ProjectUID, found.PreviousKeyID)
		if err != nil {
			return db.RootKeyPin{}, nil, err
		}
		chain = append(chain, *found)
		root = previous
	}
}

func attributionReceiptsAfterQuery(ctx context.Context, tx interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string, epoch, after int64, limit int, keyIDs []string) ([]db.AttributionReceipt, error) {
	if epoch <= 0 || after < 0 || limit <= 0 || limit > 1000 {
		return nil, errors.New("invalid receipt cursor or limit")
	}
	args := []any{projectUID, epoch, after}
	query := `SELECT receipt FROM federation_event_provenance WHERE project_uid=$1 AND (reset_epoch,sequence)>($2,$3)`
	if len(keyIDs) > 0 {
		places := make([]string, len(keyIDs))
		for i, keyID := range keyIDs {
			places[i] = fmt.Sprintf("$%d", len(args)+1)
			args = append(args, keyID)
		}
		query += ` AND key_id IN (` + strings.Join(places, ",") + `)` //nolint:gosec // G202: only generated placeholders are concatenated; values stay bound.
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY reset_epoch,sequence LIMIT $%d", len(args)) //nolint:gosec // G202: only the generated placeholder number is interpolated.
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	receipts := make([]db.AttributionReceipt, 0, limit)
	for rows.Next() {
		receipt, err := readReceipt(rows)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, rows.Err()
}

func (s *Store) readDirectReceiptPageTx(ctx context.Context, tx *sql.Tx, project db.Project, in db.FederationReadParams) (*db.DirectReceiptPage, error) {
	if !in.ReceiptOptIn || in.ReceiptEpoch <= 0 || in.ReceiptAfter < 0 || in.Limit <= 0 || in.Limit > 1000 {
		return nil, errors.New("invalid direct receipt poll cursor or limit")
	}
	page := &db.DirectReceiptPage{ProjectUID: project.UID, Receipts: make([]db.AttributionReceipt, 0)}
	active, err := rootPinTx(ctx, tx, project.UID, "")
	if errors.Is(err, db.ErrNotFound) {
		page.SignsDirect = in.ReceiptAuthorityUID != ""
		return page, nil
	}
	if err != nil {
		return nil, err
	}
	page.KeyID = active.KeyID
	page.SignsDirect = in.ReceiptAuthorityUID != "" && active.AuthorityUID == in.ReceiptAuthorityUID
	transitions, err := readDirectRootTransitionsTx(ctx, tx, project.UID)
	if err != nil {
		return nil, err
	}
	keyIDs := []string{active.KeyID}
	{
		page.Root = &active
		enrollment, chain, err := directRootTransitionChainTx(ctx, tx, active, transitions)
		if err != nil {
			return nil, err
		}
		page.EnrollmentRoot = &enrollment
		page.RootKeyTransitions = chain
		for _, transition := range chain {
			keyIDs = append(keyIDs, transition.PreviousKeyID, transition.Next.KeyID)
		}
	}
	if in.ReceiptAuthorityUID == "" {
		keyIDs = nil
	}
	page.Receipts, err = attributionReceiptsAfterQuery(ctx, tx, project.UID, in.ReceiptEpoch, in.ReceiptAfter, in.Limit, keyIDs)
	page.More = len(page.Receipts) == in.Limit
	if err == nil && in.ReceiptKeyID == active.KeyID {
		activeOnly := true
		for _, receipt := range page.Receipts {
			if receipt.KeyID != active.KeyID {
				activeOnly = false
				break
			}
		}
		if activeOnly {
			page.Root = nil
			page.EnrollmentRoot = nil
			page.RootKeyTransitions = nil
		}
	}
	return page, err
}

func sameDirectReceiptBinding(a, b db.FederationBinding) bool {
	return a.ProjectID == b.ProjectID && a.Role == db.FederationRoleSpoke && a.Enabled && a.RelayConfig == nil &&
		b.Role == db.FederationRoleSpoke && b.Enabled && b.RelayConfig == nil && a.HubProjectID == b.HubProjectID &&
		a.HubProjectUID == b.HubProjectUID && a.HubURL == b.HubURL && a.Actor == b.Actor
}

func directReceiptStateJSON(state db.DirectReceiptState) (string, error) {
	state.Present = false
	state.Version = 1
	raw, err := json.Marshal(state)
	return string(raw), err
}

// ApplyDirectReceiptPage verifies and commits one direct-receipt page atomically.
func (s *Store) ApplyDirectReceiptPage(ctx context.Context, binding db.FederationBinding, state db.DirectReceiptState, page *db.DirectReceiptPage) error {
	if page == nil {
		return nil
	}
	if page.ProjectUID == "" || page.ProjectUID != binding.HubProjectUID {
		return errors.New("direct receipt page project does not match binding")
	}
	return s.withProjectAccessTx(ctx, func(tx *sql.Tx) error {
		actual, err := scanFederationBinding(tx.QueryRowContext(ctx, federationBindingSelect+` WHERE project_id=$1`, binding.ProjectID))
		if err != nil {
			return err
		}
		if !sameDirectReceiptBinding(actual, binding) {
			return errors.New("direct receipt binding changed while applying page")
		}
		stored, err := readDirectReceiptStateTx(ctx, tx, binding.ProjectID)
		if err != nil {
			return err
		}
		if stored.Present != state.Present || (stored.Present && (stored.Epoch != state.Epoch || stored.Sequence != state.Sequence || stored.SignsDirect != state.SignsDirect || stored.More != state.More || stored.EventUID != state.EventUID || stored.Signature != state.Signature || stored.Replay != state.Replay)) {
			return errors.New("direct receipt cursor changed while applying page")
		}
		if len(page.Receipts) > 1000 {
			return errors.New("direct receipt page exceeds limit")
		}
		next := state
		if next.Epoch <= 0 {
			next.Epoch = 1
		}
		if next.Sequence < 0 {
			return errors.New("invalid direct receipt cursor")
		}

		if page.Overlap {
			// The overlap is only a continuity probe; never use a divergent page as proof.
			previousEpoch, previousSequence := state.Epoch, state.Sequence-1
			for _, receipt := range page.Receipts {
				if receipt.ProjectUID != page.ProjectUID || receipt.ResetEpoch < previousEpoch || (receipt.ResetEpoch == previousEpoch && receipt.Sequence <= previousSequence) {
					return errors.New("malformed direct receipt overlap page")
				}
				previousEpoch, previousSequence = receipt.ResetEpoch, receipt.Sequence
			}
			if len(page.Receipts) == 0 || page.Receipts[0].ResetEpoch != state.Epoch || page.Receipts[0].Sequence != state.Sequence || state.EventUID == "" || page.Receipts[0].EventUID != state.EventUID || base64.StdEncoding.EncodeToString(page.Receipts[0].Signature) != state.Signature {
				next.Epoch, next.Sequence = 1, 0
				next.EventUID, next.Signature = "", ""
				next.Replay, next.More, next.Present = true, true, true
				raw, err := directReceiptStateJSON(next)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, db.DirectReceiptMetadataKey(page.ProjectUID), raw)
				return err
			}
			pageCopy := *page
			pageCopy.Receipts = page.Receipts[1:]
			page = &pageCopy
		}

		if page.Root != nil {
			if page.Root.ProjectUID != page.ProjectUID || page.Root.KeyID != page.KeyID {
				return errors.New("direct receipt page root does not match its advertised key")
			}
			current, err := rootPinTx(ctx, tx, page.ProjectUID, "")
			fresh := errors.Is(err, db.ErrNotFound)
			if err != nil && !fresh {
				return err
			}
			if fresh {
				current = *page.Root
				if page.EnrollmentRoot != nil {
					current = *page.EnrollmentRoot
				}
				current.Retired = false
				if err := db.ValidateRootKeyPin(current); err != nil {
					return err
				}
			}
			path, err := federationcoord.RelayRootTransitionPath(current, *page.Root, page.RootKeyTransitions)
			if err != nil {
				return err
			}
			if fresh {
				_, err = tx.ExecContext(ctx, `INSERT INTO federation_root_keys(project_uid,authority_uid,key_id,public_key,active) VALUES($1,$2,$3,$4,1)`, current.ProjectUID, current.AuthorityUID, current.KeyID, base64.StdEncoding.EncodeToString(current.PublicKey))
				if err != nil {
					return err
				}
			}
			for _, transition := range path {
				if err := s.rotateRootAuthorityTx(ctx, tx, transition); err != nil {
					return err
				}
			}
		}
		active, err := rootPinTx(ctx, tx, page.ProjectUID, "")
		hasRoot := err == nil
		if errors.Is(err, db.ErrNotFound) {
			if len(page.Receipts) > 0 || page.KeyID != "" || page.Root != nil || len(page.RootKeyTransitions) > 0 {
				return errors.New("direct receipt page has proof without a retained root")
			}
		} else if err != nil {
			return err
		} else if page.KeyID != "" && page.KeyID != active.KeyID {
			return errors.New("direct receipt page key does not match the active root")
		}
		if page.SignsDirect && page.KeyID == "" && hasRoot {
			return errors.New("direct receipt page omitted its signing key")
		}
		allowedKeys := map[string]bool{}
		if active.KeyID != "" {
			allowedKeys[active.KeyID] = true
		}
		for _, transition := range page.RootKeyTransitions {
			allowedKeys[transition.PreviousKeyID] = true
			allowedKeys[transition.Next.KeyID] = true
		}
		for _, receipt := range page.Receipts {
			if receipt.ProjectUID != page.ProjectUID || receipt.ResetEpoch < next.Epoch || (receipt.ResetEpoch == next.Epoch && receipt.Sequence <= next.Sequence) {
				return errors.New("direct receipt page is not after the enrolled cursor")
			}
			if page.SignsDirect && !allowedKeys[receipt.KeyID] {
				return errors.New("direct receipt uses a key outside the advertised root chain")
			}
			pin, err := rootPinTx(ctx, tx, receipt.ProjectUID, receipt.KeyID)
			if err != nil {
				return err
			}
			if err := db.VerifyRootReceipt(pin, receipt); err != nil {
				return err
			}
			event, err := attributionSourceTx(ctx, tx, binding.ProjectID, receipt)
			var refs []db.EntityProvenance
			if err == nil {
				if event.ContentHash != receipt.ContentHash || event.Actor != receipt.SourceActor {
					return db.ErrRemoteEventHashMismatch
				}
				handle, creation, err := db.EventCreationProvenance(event)
				if err != nil {
					return err
				}
				if handle != receipt.Teammate {
					return errors.New("receipt teammate disagrees with source")
				}
				refs = creation
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if next.Replay {
				if err := replaceRelayReceiptsTx(ctx, tx, receipt); err != nil {
					return err
				}
			}
			if err := persistReceiptTx(ctx, tx, receipt, refs, true); err != nil {
				return err
			}
			next.Epoch, next.Sequence = receipt.ResetEpoch, receipt.Sequence
			next.EventUID, next.Signature = receipt.EventUID, base64.StdEncoding.EncodeToString(receipt.Signature)
		}
		next.SignsDirect = page.SignsDirect
		next.More = page.More
		if !page.More {
			next.Replay = false
		}
		next.Present = true
		if state.Present && next.Epoch == state.Epoch && next.Sequence == state.Sequence && next.SignsDirect == state.SignsDirect && next.More == state.More && next.Replay == state.Replay && next.EventUID == state.EventUID && next.Signature == state.Signature {
			return nil
		}
		if !page.SignsDirect {
			result, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key >= $1 AND key < $2`, db.PendingCreationMetadataPrefix+page.ProjectUID+".", db.PendingCreationMetadataPrefix+page.ProjectUID+"/")
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if count > 0 {
				if err := reserveAttributionUIResetTx(ctx, tx, page.ProjectUID); err != nil {
					return err
				}
			}
		}
		raw, err := directReceiptStateJSON(next)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, db.DirectReceiptMetadataKey(page.ProjectUID), raw)
		return err
	})
}
