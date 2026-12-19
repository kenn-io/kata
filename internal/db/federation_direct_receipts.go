package db

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/uid"
)

// DirectReceiptBackend supplies the existing root, receipt and metadata
// operations inside the page's transaction.
type DirectReceiptBackend interface {
	RelayBinding(context.Context, int64) (FederationBinding, error)
	RootPin(context.Context, string, string) (RootKeyPin, error)
	Meta(context.Context, string) (string, bool, error)
	PutMeta(context.Context, string, string) error
	ReserveAttributionUIReset(context.Context, string) error
	ReceiptsAfter(context.Context, string, FederationReadParams, []string) ([]AttributionReceipt, error)
	RotateRoot(context.Context, RootKeyTransition) error
	AttributionSource(context.Context, int64, AttributionReceipt) (RemoteEvent, error)
	PersistReceipt(context.Context, AttributionReceipt, []EntityProvenance) error
}

// ReadDirectReceiptState reads the project and its local cursor in one snapshot.
func ReadDirectReceiptState(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, projectID int64) (DirectReceiptState, error) {
	var projectUID string
	var raw sql.NullString
	err := q.QueryRowContext(ctx, `SELECT p.uid,m.value FROM projects p
		LEFT JOIN meta m ON m.key=$1 || p.uid WHERE p.id=$2 AND p.deleted_at IS NULL`,
		DirectReceiptMetadataPrefix, projectID).Scan(&projectUID, &raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !ProjectAttributionVisible(ctx, projectUID)) {
		return DirectReceiptState{}, ErrNotFound
	}
	if err != nil || !raw.Valid {
		return DirectReceiptState{}, err
	}
	return DecodeDirectReceiptState(raw.String)
}

// Follow the replacement-key index backwards. A detached key from an
// unsigned repin cannot authorize any part of the active chain.
func directRootChain(ctx context.Context, b DirectReceiptBackend, active RootKeyPin) (RootKeyPin, []RootKeyTransition, error) {
	current := active
	var chain []RootKeyTransition
	seen := make(map[string]bool)
	for {
		if seen[current.KeyID] {
			return RootKeyPin{}, nil, errors.New("cyclic root key transition chain")
		}
		seen[current.KeyID] = true
		raw, ok, err := b.Meta(ctx, RootKeyTransitionMetadataKey(RootKeyTransition{Next: current}))
		if err != nil || !ok {
			return current, chain, err
		}
		var transition RootKeyTransition
		if err := json.Unmarshal([]byte(raw), &transition, json.RejectUnknownMembers(true)); err != nil {
			return RootKeyPin{}, nil, err
		}
		if transition.Next.KeyID != current.KeyID || transition.Next.Retired || transition.Next.AuthorityUID != current.AuthorityUID {
			return RootKeyPin{}, nil, errors.New("root transition differs from retained key")
		}
		previous, err := b.RootPin(ctx, active.ProjectUID, transition.PreviousKeyID)
		if err != nil {
			return RootKeyPin{}, nil, err
		}
		if err := VerifyRootKeyTransition(previous, transition); err != nil {
			return RootKeyPin{}, nil, err
		}
		chain = append(chain, transition)
		current = previous
	}
}

func validDirectReceiptPoll(in FederationReadParams) bool {
	return in.ReceiptOptIn && in.ReceiptEpoch > 0 && in.ReceiptAfter >= 0 && in.Limit > 0 && in.Limit <= 1000
}

// QuietDirectReceiptPage returns nil to request a full transactional read.
// A caught-up spoke asks one position before its last receipt. Seek to that
// position's successor and rule out any later proof in the same snapshot.
func QuietDirectReceiptPage(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, in FederationReadParams) (*DirectReceiptPage, error) {
	if !validDirectReceiptPoll(in) || in.ReceiptKeyID == "" || in.ReceiptAfter == math.MaxInt64 {
		return nil, nil
	}
	var projectUID, authority string
	var raw sql.NullString
	next := in.ReceiptAfter + 1
	err := q.QueryRowContext(ctx, `SELECT p.uid,k.authority_uid,r.receipt FROM projects p
		JOIN federation_bindings b ON b.project_id=p.id AND b.role='hub' AND b.enabled=1
		JOIN federation_root_keys k ON k.project_uid=p.uid AND k.active=1
		LEFT JOIN federation_event_provenance r ON r.project_uid=p.uid AND r.reset_epoch=$3 AND r.sequence=$4
		WHERE p.id=$1 AND p.deleted_at IS NULL AND k.key_id=$2 AND (r.key_id IS NULL OR r.key_id=k.key_id)
		AND NOT EXISTS (SELECT 1 FROM federation_event_provenance later
			WHERE later.project_uid=p.uid AND (later.reset_epoch,later.sequence)>($3,$4))`,
		in.ProjectID, in.ReceiptKeyID, in.ReceiptEpoch, next).Scan(&projectUID, &authority, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	page := &DirectReceiptPage{
		ProjectUID: projectUID, KeyID: in.ReceiptKeyID, Receipts: []AttributionReceipt{},
		SignsDirect: in.ReceiptAuthorityUID != "" && authority == in.ReceiptAuthorityUID,
	}
	if raw.Valid {
		var receipt AttributionReceipt
		if err := json.Unmarshal([]byte(raw.String), &receipt); err != nil {
			return nil, err
		}
		if receipt.KeyID != page.KeyID || receipt.ProjectUID != projectUID || receipt.AuthorityUID != authority ||
			receipt.ResetEpoch != in.ReceiptEpoch || receipt.Sequence != next {
			return nil, nil
		}
		page.Receipts = append(page.Receipts, receipt)
		page.More = in.Limit == 1
	}
	return page, nil
}

// ReadDirectReceiptPage returns one bounded page from the hub's read snapshot.
func ReadDirectReceiptPage(ctx context.Context, b DirectReceiptBackend, projectUID string, in FederationReadParams) (*DirectReceiptPage, error) {
	if !validDirectReceiptPoll(in) {
		return nil, errors.New("invalid direct receipt poll cursor or limit")
	}
	page := &DirectReceiptPage{ProjectUID: projectUID, Receipts: []AttributionReceipt{}}
	active, err := b.RootPin(ctx, projectUID, "")
	if errors.Is(err, ErrNotFound) {
		page.SignsDirect = in.ReceiptAuthorityUID != ""
		return page, nil
	}
	if err != nil {
		return nil, err
	}
	page.KeyID = active.KeyID
	page.SignsDirect = in.ReceiptAuthorityUID != "" && active.AuthorityUID == in.ReceiptAuthorityUID
	// A caught-up spoke asks for its last receipt as a continuity probe.
	// An active-key-only page needs no rotation history, even with overlap.
	if in.ReceiptKeyID == active.KeyID {
		page.Receipts, err = b.ReceiptsAfter(ctx, projectUID, in, nil)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(page.Receipts, func(r AttributionReceipt) bool { return r.KeyID != active.KeyID }) {
			page.More = len(page.Receipts) == in.Limit
			return page, nil
		}
	}
	enrollment, chain, err := directRootChain(ctx, b, active)
	if err != nil {
		return nil, err
	}
	page.Root, page.EnrollmentRoot, page.RootKeyTransitions = &active, &enrollment, chain
	var keys []string
	if in.ReceiptAuthorityUID != "" {
		keys = append(keys, active.KeyID)
		for _, transition := range chain {
			keys = append(keys, transition.PreviousKeyID)
		}
	}
	// Restrict the seek before applying the limit if an unsigned repin
	// left receipts outside the active chain.
	if in.ReceiptKeyID != active.KeyID || (len(keys) > 0 && slices.ContainsFunc(page.Receipts, func(r AttributionReceipt) bool {
		return !slices.Contains(keys, r.KeyID)
	})) {
		page.Receipts, err = b.ReceiptsAfter(ctx, projectUID, in, keys)
	}
	page.More = len(page.Receipts) == in.Limit
	return page, err
}

// The caller supplies the same signed rotation path validator used for relay
// enrollment. The coordinator imports db, so the stores pass it in.
type directTransitionPath func(RootKeyPin, RootKeyPin, []RootKeyTransition) ([]RootKeyTransition, error)

func directPageRoot(ctx context.Context, tx *sql.Tx, b DirectReceiptBackend, page *DirectReceiptPage, transitionPath directTransitionPath) (RootKeyPin, error) {
	current, err := b.RootPin(ctx, page.ProjectUID, "")
	fresh := errors.Is(err, ErrNotFound)
	if err != nil && !fresh {
		return RootKeyPin{}, err
	}
	if page.Root == nil {
		if fresh && (len(page.Receipts) > 0 || page.KeyID != "" || len(page.RootKeyTransitions) != 0) {
			return RootKeyPin{}, errors.New("direct receipt page has proof without a retained root")
		}
		if !fresh && page.SignsDirect && page.KeyID == "" {
			return RootKeyPin{}, errors.New("direct receipt page omitted its signing key")
		}
		if page.KeyID != "" && page.KeyID != current.KeyID {
			return RootKeyPin{}, errors.New("direct receipt page key does not match the active root")
		}
		return current, nil
	}
	if page.Root.ProjectUID != page.ProjectUID || page.Root.KeyID != page.KeyID {
		return RootKeyPin{}, errors.New("direct receipt page root does not match its advertised key")
	}
	if fresh {
		current = *page.Root
		if page.EnrollmentRoot != nil {
			current = *page.EnrollmentRoot
		}
		current.Retired = false
		if err := ValidateRootKeyPin(current); err != nil {
			return RootKeyPin{}, err
		}
	}
	path, err := transitionPath(current, *page.Root, page.RootKeyTransitions)
	if err != nil {
		return RootKeyPin{}, err
	}
	if fresh {
		_, err = tx.ExecContext(ctx, `INSERT INTO federation_root_keys(project_uid,authority_uid,key_id,public_key,active) VALUES($1,$2,$3,$4,1)`,
			current.ProjectUID, current.AuthorityUID, current.KeyID, base64.StdEncoding.EncodeToString(current.PublicKey))
		if err != nil {
			return RootKeyPin{}, err
		}
	}
	for _, transition := range path {
		if err := b.RotateRoot(ctx, transition); err != nil {
			return RootKeyPin{}, err
		}
		current = transition.Next
	}
	return current, nil
}

func verifyDirectPage(ctx context.Context, b DirectReceiptBackend, page *DirectReceiptPage, active RootKeyPin, state DirectReceiptState) error {
	epoch, sequence := state.Epoch, state.Sequence
	if page.Overlap {
		if sequence <= 0 {
			return errors.New("invalid direct receipt overlap cursor")
		}
		sequence--
	}
	seen := make(map[string]bool, len(page.Receipts))
	keys := map[string]RootKeyPin{active.KeyID: active}
	for _, receipt := range page.Receipts {
		if receipt.ProjectUID != page.ProjectUID || receipt.ResetEpoch < epoch || (receipt.ResetEpoch == epoch && receipt.Sequence <= sequence) || seen[receipt.EventUID] {
			return errors.New("direct receipt page is not after the enrolled cursor")
		}
		seen[receipt.EventUID] = true
		epoch, sequence = receipt.ResetEpoch, receipt.Sequence
		pin, ok := keys[receipt.KeyID]
		if !ok && page.SignsDirect {
			// Trust only predecessors on the locally retained signed path.
			oldest, chain, err := directRootChain(ctx, b, active)
			if err != nil {
				return err
			}
			keys[oldest.KeyID] = oldest
			for _, transition := range chain {
				keys[transition.Next.KeyID] = transition.Next
			}
			pin, ok = keys[receipt.KeyID]
			if !ok {
				return errors.New("direct receipt uses a key outside the advertised root chain")
			}
		} else if !ok {
			var err error
			pin, err = b.RootPin(ctx, page.ProjectUID, receipt.KeyID)
			if err != nil {
				return err
			}
			keys[receipt.KeyID] = pin
		}
		if err := VerifyRootReceipt(pin, receipt); err != nil {
			return err
		}
	}
	return nil
}

// Pending rows are local creation commitments. An acknowledged event can be
// compacted before its receipt arrives. Read this project's rows at most once
// per page, and only when the immutable source is missing.
type directPendingCreation struct {
	EventUID    string           `json:"event_uid"`
	ContentHash string           `json:"content_hash"`
	Ref         EntityProvenance `json:"-"`
}

func directPendingCreations(ctx context.Context, tx *sql.Tx, projectUID string) (map[string]directPendingCreation, error) {
	prefix := PendingCreationMetadataPrefix + projectUID + "."
	rows, err := tx.QueryContext(ctx, `SELECT key,value FROM meta WHERE substr(key,1,length($1))=$1`, prefix)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	pending := make(map[string]directPendingCreation)
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		kind, entity, ok := strings.Cut(strings.TrimPrefix(key, prefix), ".")
		if !ok || (kind != "issue" && kind != "comment") || !uid.Valid(entity) {
			continue
		}
		var creation directPendingCreation
		if err := json.Unmarshal([]byte(raw), &creation); err != nil {
			return nil, err
		}
		if creation.EventUID == "" || creation.ContentHash == "" {
			continue
		}
		creation.Ref = EntityProvenance{ProjectUID: projectUID, Kind: kind, EntityUID: entity, EventUID: creation.EventUID}
		pending[creation.EventUID] = creation
	}
	return pending, rows.Err()
}

func directReceiptRefs(ctx context.Context, tx *sql.Tx, b DirectReceiptBackend, projectID int64, receipt AttributionReceipt, pending *map[string]directPendingCreation) ([]EntityProvenance, error) {
	event, err := b.AttributionSource(ctx, projectID, receipt)
	if err == nil {
		if event.ContentHash != receipt.ContentHash || event.Actor != receipt.SourceActor {
			return nil, ErrRemoteEventHashMismatch
		}
		handle, refs, err := EventCreationProvenance(event)
		if err != nil {
			return nil, err
		}
		if handle != receipt.Teammate {
			return nil, errors.New("receipt teammate disagrees with source")
		}
		return refs, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// Replacing a receipt cascades to its entity references. Recover those
	// links (including displaced ones) before deleting anything.
	refs, err := RelayReceiptCreationRefs(ctx, tx, receipt)
	if err != nil || len(refs) > 0 {
		return refs, err
	}
	if *pending == nil {
		*pending, err = directPendingCreations(ctx, tx, receipt.ProjectUID)
		if err != nil {
			return nil, err
		}
	}
	if creation, ok := (*pending)[receipt.EventUID]; ok {
		if creation.ContentHash != receipt.ContentHash {
			return nil, ErrRemoteEventHashMismatch
		}
		return []EntityProvenance{creation.Ref}, nil
	}
	// Receipt-first delivery has no creation link until the source arrives.
	return nil, nil
}

func (s DirectReceiptState) matches(r AttributionReceipt) bool {
	return r.ResetEpoch == s.Epoch && r.Sequence == s.Sequence && r.EventUID == s.EventUID &&
		base64.StdEncoding.EncodeToString(r.Signature) == s.Signature
}

func saveDirectReceiptState(ctx context.Context, b DirectReceiptBackend, projectUID string, state DirectReceiptState) error {
	state.Version = 1
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return b.PutMeta(ctx, DirectReceiptMetadataKey(projectUID), string(raw))
}

// ApplyDirectReceiptPageTx rechecks the direct binding and cursor, then
// commits proof, entity links and progress together inside the caller's fence.
func ApplyDirectReceiptPageTx(ctx context.Context, tx *sql.Tx, b DirectReceiptBackend, binding FederationBinding, expected DirectReceiptState, page *DirectReceiptPage, transitionPath directTransitionPath) error {
	if page.ProjectUID == "" || page.ProjectUID != binding.HubProjectUID {
		return errors.New("direct receipt page project does not match binding")
	}
	if len(page.Receipts) > 1000 {
		return errors.New("direct receipt page exceeds limit")
	}
	actual, err := b.RelayBinding(ctx, binding.ProjectID)
	if err != nil {
		return err
	}
	if !actual.IsDirectSpoke() || !actual.Enabled || !binding.Enabled || DirectReceiptBindingChanged(&actual, binding) {
		return errors.New("direct receipt binding changed while applying page")
	}
	state, err := ReadDirectReceiptState(ctx, tx, binding.ProjectID)
	if err != nil {
		return err
	}
	if state.Present != expected.Present || (state.Present && state != expected) {
		return errors.New("direct receipt cursor changed while applying page")
	}
	if !state.Present {
		state.Epoch = 1
	}
	active, err := directPageRoot(ctx, tx, b, page, transitionPath)
	if err != nil {
		return err
	}
	if err := verifyDirectPage(ctx, b, page, active, state); err != nil {
		return err
	}
	receipts := page.Receipts
	if page.Overlap {
		if len(receipts) == 0 || !state.matches(receipts[0]) {
			// Rewind progress only. Retained proof remains valid until a
			// verified replacement actually reaches its position.
			return saveDirectReceiptState(ctx, b, page.ProjectUID, DirectReceiptState{
				Epoch: 1, Replay: true, More: true, SignsDirect: state.SignsDirect,
				PushCursorEventID: binding.PushCursorEventID,
			})
		}
		receipts = receipts[1:]
	}
	next := state
	next.Present, next.SignsDirect, next.More = true, page.SignsDirect, page.More
	next.Replay = state.Replay && page.More
	next.PushCursorEventID = binding.PushCursorEventID
	var pending map[string]directPendingCreation
	var reset bool
	for _, receipt := range receipts {
		refs, err := directReceiptRefs(ctx, tx, b, binding.ProjectID, receipt, &pending)
		if err != nil {
			return err
		}
		// A restored root may stop short of the old tail and reuse its
		// positions long after replay ends. Reconcile every verified conflict.
		removed, err := reconcileDirectReceipt(ctx, tx, receipt)
		if err != nil {
			return err
		}
		reset = reset || removed
		if err := b.PersistReceipt(ctx, receipt, refs); err != nil {
			return err
		}
		next.Epoch, next.Sequence = receipt.ResetEpoch, receipt.Sequence
		next.EventUID, next.Signature = receipt.EventUID, base64.StdEncoding.EncodeToString(receipt.Signature)
	}
	if next == state {
		return nil
	}
	if !page.SignsDirect {
		result, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,length($1))=$1`,
			PendingCreationMetadataPrefix+page.ProjectUID+".")
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		reset = reset || count > 0
	}
	if reset {
		if err := b.ReserveAttributionUIReset(ctx, page.ProjectUID); err != nil {
			return err
		}
	}
	return saveDirectReceiptState(ctx, b, page.ProjectUID, next)
}

// Probe the two unique indexes separately so ordinary appends never scan the
// project's retained history. Reissuing an event must preserve its hash.
func reconcileDirectReceipt(ctx context.Context, tx *sql.Tx, receipt AttributionReceipt) (bool, error) {
	var hash sql.NullString
	var occupied bool
	err := tx.QueryRowContext(ctx, `SELECT
		(SELECT content_hash FROM federation_event_provenance WHERE project_uid=$1 AND event_uid=$2),
		EXISTS(SELECT 1 FROM federation_event_provenance WHERE project_uid=$1 AND reset_epoch=$3 AND sequence=$4)`,
		receipt.ProjectUID, receipt.EventUID, receipt.ResetEpoch, receipt.Sequence).Scan(&hash, &occupied)
	if err != nil {
		return false, err
	}
	if hash.Valid && hash.String != receipt.ContentHash {
		return false, ErrRemoteEventHashMismatch
	}
	if !hash.Valid && !occupied {
		return false, nil
	}
	return ReplaceRelayReceipts(ctx, tx, receipt)
}
