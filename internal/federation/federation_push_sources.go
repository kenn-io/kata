package federation

import (
	"context"
	"errors"
	"slices"

	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/httpurl"
)

// directPush pushes one direct spoke's pending events. When the hub refuses a
// move because its source creation, predecessor move, or referenced source
// edit has not arrived, it first delivers the moved issues' pending events from
// each source project, as the runner does for a whole pass, and then pushes the
// destination again. It repeats for each later refusal while any source's push
// cursor durably advances, and never enters a project whose push is already in
// progress, so a chain or cycle of moves ends.
type directPush struct {
	store       db.Storage
	onPulled    func(int64, []db.Event)
	credentials config.FederationCredentialStore
	active      map[int64]bool
	progress    int
}

func (p *directPush) push(ctx context.Context, binding *db.FederationBinding, credential config.FederationCredential) error {
	if credential.ProviderAuthorizationPending() {
		return ErrProviderAuthorizationPending
	}
	p.active[binding.ProjectID] = true
	defer delete(p.active, binding.ProjectID)
	baseThrough := db.FederationPushThrough(ctx)
	pushThrough := func(through int64) error {
		before := binding.PushCursorEventID
		pushCtx := ctx
		if through > 0 {
			pushCtx = db.WithFederationPushThrough(ctx, through)
		}
		client, err := NewClient(pushCtx, credential.HubURL, credential.Token, clientpkg.Opts{AllowInsecure: credential.AllowInsecure, FederationSigning: credential.Signing, FederationCertificate: credential.Certificate})
		if err != nil {
			return err
		}
		err = pushDirectSpoke(pushCtx, p.store, binding, credential.HubProjectID, client, p.onPulled, nil, p.credentials, clientpkg.Opts{})
		if binding.PushCursorEventID > before {
			p.progress++
		}
		return err
	}
	for {
		err := pushThrough(baseThrough)
		if !slices.ContainsFunc(hubStatusErrors(err), isMovePushRefusal) || hubAskedToWait(err) {
			return err
		}
		beforeProgress := p.progress
		sourceErr := p.deliverMoveSources(ctx, *binding)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(err, sourceErr, ctxErr)
		}
		if p.progress > beforeProgress && !hubAskedToWait(sourceErr) {
			continue
		}
		if sourceErr != nil && !isOnlyMovePushRefusal(sourceErr) {
			return errors.Join(err, sourceErr)
		}
		committed, prefixErr := p.commitMovePrefix(ctx, binding, pushThrough)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(err, sourceErr, prefixErr, ctxErr)
		}
		if prefixErr != nil {
			return errors.Join(err, sourceErr, prefixErr)
		}
		if committed {
			continue
		}
		if sourceErr != nil {
			return errors.Join(err, sourceErr)
		}
		return err
	}
}

// commitMovePrefix commits a valid prefix of the rejected page before a later
// issue.moved event, so a source project waiting on that earlier move can push
// its own dependent move or edit before the destination retries.
func (p *directPush) commitMovePrefix(
	ctx context.Context,
	binding *db.FederationBinding,
	pushThrough func(through int64) error,
) (bool, error) {
	through := db.FederationPushThrough(ctx)
	pending, err := p.store.PendingFederationPushEvents(ctx, binding.ProjectID, p.store.InstanceUID(), binding.PushCursorEventID, federationPushPageLimit)
	if err != nil {
		return false, err
	}
	var cuts []int64
	for i, event := range pending {
		if through > 0 && event.ID > through {
			break
		}
		if event.Type == "issue.moved" && i > 0 {
			cuts = append(cuts, pending[i-1].ID)
		}
	}
	if len(cuts) == 0 {
		return false, nil
	}
	// Try the largest prefix before the final move first, then halve on
	// move-push refusals until a valid prefix commits or none remains.
	hi := len(cuts)
	for hi > 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		mid := hi - 1
		if hi < len(cuts) {
			mid = hi / 2
		}
		before := binding.PushCursorEventID
		err := pushThrough(cuts[mid])
		if err != nil && !isOnlyMovePushRefusal(err) {
			return false, err
		}
		if binding.PushCursorEventID > before {
			return true, nil
		}
		if err == nil {
			return false, nil
		}
		hi = mid
	}
	return false, nil
}

func isOnlyMovePushRefusal(err error) bool {
	if err == nil {
		return false
	}
	switch wrapped := err.(type) { //nolint:errorlint // Walk wrapped and joined errors explicitly.
	case *HubStatusError:
		return isMovePushRefusal(wrapped)
	case interface{ Unwrap() []error }:
		parts := wrapped.Unwrap()
		if len(parts) == 0 {
			return false
		}
		for _, part := range parts {
			if !isOnlyMovePushRefusal(part) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return isOnlyMovePushRefusal(wrapped.Unwrap())
	default:
		return false
	}
}

// deliverMoveSources covers the moves the push would send, which end at the
// context's target when it has one. Moves from one source share a single push
// through the latest pending event any of them needs.
func (p *directPush) deliverMoveSources(ctx context.Context, destination db.FederationBinding) error {
	through := db.FederationPushThrough(ctx)
	pending, err := p.store.PendingFederationPushEvents(ctx, destination.ProjectID, p.store.InstanceUID(), destination.PushCursorEventID, federationPushPageLimit)
	if err != nil {
		return err
	}
	var sources []string
	issues := map[string][]string{}
	for _, event := range pending {
		if through > 0 && event.ID > through {
			break
		}
		if event.Type != "issue.moved" || event.IssueUID == nil {
			continue
		}
		fromUID, _ := db.StringValue(db.PayloadMap([]byte(event.Payload))["from_project_uid"])
		if _, seen := issues[fromUID]; !seen {
			sources = append(sources, fromUID)
		}
		issues[fromUID] = append(issues[fromUID], *event.IssueUID)
	}
	var sourceErr error
	for _, sourceUID := range sources {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(sourceErr, ctxErr)
		}
		if err := p.deliverSource(ctx, destination, sourceUID, issues[sourceUID]); err != nil {
			// Another source can still be reachable.
			sourceErr = errors.Join(sourceErr, err)
			if hubAskedToWait(err) {
				return sourceErr
			}
		}
	}
	return sourceErr
}

// deliverSource pushes the source project through the latest pending pushable
// event of the given issues, with the source's own credential. Source events
// before it go too, because a push keeps event order, but nothing after it does.
func (p *directPush) deliverSource(ctx context.Context, destination db.FederationBinding, sourceUID string, issueUIDs []string) error {
	project, err := p.store.ProjectByUID(ctx, sourceUID)
	if errors.Is(err, db.ErrNotFound) || (err == nil && p.active[project.ID]) {
		return nil
	}
	if err != nil {
		return err
	}
	// A claim already holds the destination's coordination. Waiting for a second
	// project could deadlock behind a rebind, so a busy source fails the delivery.
	finish, err := federationcoord.TryBeginSync(ctx, federationcoord.Key(p.store.InstanceUID(), project.ID), p.store, project.ID)
	if err != nil {
		return err
	}
	defer finish()
	// A rebind can finish before the lock is held, so the route, the credential
	// and the target are read only now.
	source, err := p.store.FederationBindingByProject(ctx, project.ID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	credential, found, err := p.credentials.FederationCredential(ctx, sourceUID)
	if err != nil || !found || !sameOriginSourceCredential(destination, source, credential) {
		return err
	}
	needed := func() (target int64, err error) {
		for _, issueUID := range issueUIDs {
			id, err := db.PendingFederationMoveSourceEventID(ctx, p.store, source.ProjectID, source.PushCursorEventID, issueUID)
			if err != nil {
				return 0, err
			}
			target = max(target, id)
		}
		return target, nil
	}
	target, err := needed()
	if err != nil || target == 0 {
		return err
	}
	pushErr := p.push(db.WithFederationPushThrough(ctx, target), &source, config.FederationTransportCredential(source.HubURL, source.HubProjectID, source.AllowInsecure, credential))
	if errors.Is(pushErr, ErrFederationPushQuarantined) {
		// The quarantine can hold another task while this one arrived.
		if left, err := needed(); err == nil && left == 0 {
			p.progress++
			return nil
		}
	}
	return pushErr
}

// sameOriginSourceCredential admits a source whose binding and stored credential
// name the destination's hub, so a source credential never reaches another origin.
func sameOriginSourceCredential(destination, source db.FederationBinding, credential config.FederationCredential) bool {
	if source.Role != db.FederationRoleSpoke || !source.Enabled || !source.PushEnabled || source.RelayConfig != nil ||
		credential.Token == "" || credential.LeavePending || credential.RelayEnrollmentPending ||
		(credential.HubProjectID != 0 && credential.HubProjectID != source.HubProjectID) ||
		(credential.Actor != "" && credential.Actor != source.Actor) {
		return false
	}
	destinationBase, destinationErr := httpurl.CanonicalHTTPBaseURL(destination.HubURL)
	sourceBase, sourceErr := httpurl.CanonicalHTTPBaseURL(source.HubURL)
	credentialBase, credentialErr := httpurl.CanonicalHTTPBaseURL(credential.HubURL)
	return destinationErr == nil && sourceErr == nil && credentialErr == nil &&
		destinationBase == sourceBase && sourceBase == credentialBase
}
