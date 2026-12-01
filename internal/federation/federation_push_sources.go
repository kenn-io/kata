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
// move because its source creation has not arrived, it first delivers that
// issue's creation, or an earlier move, from the source project, as the runner
// does for a whole pass, and then pushes the destination again. It repeats for
// each later refusal while a source's push cursor advances, and never enters a
// project whose push is already in progress, so a chain or cycle of moves ends.
type directPush struct {
	store       db.Storage
	onPulled    func(int64, []db.Event)
	credentials config.FederationCredentialStore
	active      map[int64]bool
}

func (p *directPush) push(ctx context.Context, binding *db.FederationBinding, credential config.FederationCredential) error {
	p.active[binding.ProjectID] = true
	defer delete(p.active, binding.ProjectID)
	pushOnce := func() error {
		client, err := NewClient(ctx, credential.HubURL, credential.Token, clientpkg.Opts{AllowInsecure: credential.AllowInsecure, FederationSigning: credential.Signing})
		if err != nil {
			return err
		}
		return pushDirectSpoke(ctx, p.store, binding, credential.HubProjectID, client, p.onPulled, nil, p.credentials, clientpkg.Opts{})
	}
	for {
		err := pushOnce()
		if !slices.ContainsFunc(hubStatusErrors(err), isMovePushRefusal) {
			return err
		}
		delivered, sourceErr := p.deliverMoveSources(ctx, *binding)
		if sourceErr != nil {
			return errors.Join(err, sourceErr)
		}
		if !delivered {
			return err
		}
	}
}

// deliverMoveSources covers the moves the push would send, which end at the
// context's target when it has one. Moves from one source share a single push
// through the latest creation any of them needs.
func (p *directPush) deliverMoveSources(ctx context.Context, destination db.FederationBinding) (bool, error) {
	through := db.FederationPushThrough(ctx)
	pending, err := p.store.PendingFederationPushEvents(ctx, destination.ProjectID, p.store.InstanceUID(), destination.PushCursorEventID, federationPollLimit)
	if err != nil {
		return false, err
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
	delivered := false
	for _, sourceUID := range sources {
		ok, err := p.deliverSource(ctx, destination, sourceUID, issues[sourceUID])
		if err != nil {
			return delivered, err
		}
		delivered = delivered || ok
	}
	return delivered, nil
}

// deliverSource pushes the source project through the latest pending creation
// of the given issues, with the source's own credential. Source events before
// it go too, because a push keeps event order, but nothing after it does.
func (p *directPush) deliverSource(ctx context.Context, destination db.FederationBinding, sourceUID string, issueUIDs []string) (bool, error) {
	project, err := p.store.ProjectByUID(ctx, sourceUID)
	if errors.Is(err, db.ErrNotFound) || (err == nil && p.active[project.ID]) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A claim already holds the destination's coordination. Waiting for a second
	// project could deadlock behind a rebind, so a busy source fails the delivery.
	finish, err := federationcoord.TryBeginSync(ctx, federationcoord.Key(p.store.InstanceUID(), project.ID), p.store, project.ID)
	if err != nil {
		return false, err
	}
	defer finish()
	// A rebind can finish before the lock is held, so the route, the credential
	// and the target are read only now.
	source, err := p.store.FederationBindingByProject(ctx, project.ID)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	credential, found, err := p.credentials.FederationCredential(ctx, sourceUID)
	if err != nil || !found || !sameOriginSourceCredential(destination, source, credential) {
		return false, err
	}
	var target int64
	for _, issueUID := range issueUIDs {
		id, err := db.PendingFederationMaterializingEventID(ctx, p.store, source.ProjectID, source.PushCursorEventID, issueUID)
		if err != nil {
			return false, err
		}
		target = max(target, id)
	}
	if target == 0 {
		return false, nil
	}
	cursor := source.PushCursorEventID
	err = p.push(db.WithFederationPushThrough(ctx, target), &source, config.FederationTransportCredential(source.HubURL, source.HubProjectID, source.AllowInsecure, credential))
	return source.PushCursorEventID > cursor, err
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
