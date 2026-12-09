package pgstore_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCaseVariantCommentAttribution(t *testing.T) {
	ctx := t.Context()
	store, _ := openConformanceStore(t)
	defer func() { _ = store.Close() }()
	project, err := store.CreateProject(ctx, "attribution-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "discussion", Author: "actor"})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleHub, HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true})
	require.NoError(t, err)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pin := db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: store.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}
	require.NoError(t, store.PinRootAuthority(ctx, pin))
	signer := db.RootAttributionSigner{AuthorityUID: pin.AuthorityUID, PrivateKey: private}
	first, _, err := store.CreateComment(db.WithRootAttribution(ctx, signer, "first"), db.CreateCommentParams{IssueID: issue.ID, Author: "a", Body: "first"})
	require.NoError(t, err)
	second, _, err := store.CreateComment(db.WithRootAttribution(ctx, signer, "second"), db.CreateCommentParams{IssueID: issue.ID, Author: "b", Body: "second"})
	require.NoError(t, err)
	lower := strings.ToLower(first.UID)
	_, err = store.ExecContext(ctx, `UPDATE comments SET uid=$1 WHERE id=$2`, lower, second.ID)
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE federation_entity_provenance SET entity_uid=$1 WHERE project_uid=$2 AND kind='comment' AND entity_uid=$3`, lower, project.UID, second.UID)
	require.NoError(t, err)
	for _, tc := range []struct{ uid, actor string }{{first.UID, "first"}, {lower, "second"}} {
		receipt, e := store.EntityAttribution(ctx, project.UID, "comment", tc.uid)
		require.NoError(t, e)
		require.Equal(t, tc.actor, receipt.AccountableActor)
	}
	mixed := strings.ToLower(first.UID[:1]) + first.UID[1:]
	// ULIDs start with a digit; change an alphabetic position instead.
	for i, c := range first.UID {
		if c >= 'A' && c <= 'Z' {
			mixed = first.UID[:i] + strings.ToLower(first.UID[i:i+1]) + first.UID[i+1:]
			break
		}
	}
	_, err = store.EntityAttribution(ctx, project.UID, "comment", mixed)
	require.ErrorIs(t, err, db.ErrNotFound)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	for _, c := range comments {
		if c.UID == first.UID {
			require.Equal(t, "first", c.AccountableActor)
		} else {
			require.Equal(t, "second", c.AccountableActor)
		}
	}
}
