package db

import (
	"context"
	"slices"
)

// RootAttributionContextKey is the context key of WithRootAttribution.
type RootAttributionContextKey struct{}

// RootAttributionContext is the value that WithRootAttribution stores.
type RootAttributionContext struct {
	signer RootAttributionSigner
	actor  string
	Owner  bool
}

// WithRootAttribution carries an already authenticated write account and local
// signing material. It is an internal request context, never a transport field.
// Source author/agent labels cannot resolve or replace this account.
func WithRootAttribution(ctx context.Context, signer RootAttributionSigner, authenticatedActor string) context.Context {
	signer.PrivateKey = slices.Clone(signer.PrivateKey)
	return context.WithValue(ctx, RootAttributionContextKey{}, RootAttributionContext{signer: signer, actor: authenticatedActor})
}

// WithOwnerRootAttribution retains the existing request-actor convention only
// after a real daemon-owner transport or owner-local session has been admitted.
// Network principals with a bound actor must use WithRootAttribution instead.
func WithOwnerRootAttribution(ctx context.Context, signer RootAttributionSigner) context.Context {
	signer.PrivateKey = slices.Clone(signer.PrivateKey)
	return context.WithValue(ctx, RootAttributionContextKey{}, RootAttributionContext{signer: signer, Owner: true})
}

// RootAttributionFromContext returns the authenticated account and local signing material.
func RootAttributionFromContext(ctx context.Context) (RootAttributionSigner, string, bool) {
	value, ok := ctx.Value(RootAttributionContextKey{}).(RootAttributionContext)
	return value.signer, value.actor, ok
}

// RemoteEventFromStored preserves source identity when adding separate receipts
// or forwarding an event. It omits only backend-local IDs and display short IDs.
func RemoteEventFromStored(event Event) RemoteEvent {
	return RemoteEvent{
		EventUID: event.UID, OriginInstanceUID: event.OriginInstanceUID,
		ProjectUID: event.ProjectUID, ProjectName: event.ProjectName,
		IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID,
		Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS,
		HLCCounter: event.HLCCounter, ContentHash: event.ContentHash,
		Payload: []byte(event.Payload), CreatedAt: event.CreatedAt,
	}
}
