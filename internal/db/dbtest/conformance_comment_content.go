package dbtest

import (
	"crypto/ed25519"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkCommentEmbeddingContent(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	create := func(name string) (issueFixture, db.Comment) {
		f, err := createIssueFixture(ctx, store, name, "question", "tester", nil)
		require.NoError(t, err)
		c, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: f.Issue.ID, Author: "tester", Body: name + " decision"})
		require.NoError(t, err)
		return f, c
	}
	first, a := create("first")
	removed, b := create("removed")
	archived, c := create("archived")
	spoke, d := create("spoke")
	last, e := create("last")
	_, _, _, err := store.SoftDeleteIssue(ctx, removed.Issue.ID, "tester", "")
	require.NoError(t, err)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: archived.Project.ID, Actor: "tester", Force: true})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: spoke.Project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: spoke.Project.UID, Actor: "tester", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	current, err := store.IssueByID(ctx, first.Issue.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: current.ID, FromProjectID: first.Project.ID, ToProjectID: last.Project.ID, IfMatchRev: current.Revision, Actor: "tester"})
	require.NoError(t, err)
	want := []db.CommentContent{
		{ID: a.ID, UID: a.UID, IssueUID: first.Issue.UID, ProjectUID: last.Project.UID, Body: a.Body},
		{ID: e.ID, UID: e.UID, IssueUID: last.Issue.UID, ProjectUID: last.Project.UID, Body: e.Body},
	}
	page, err := store.ListCommentContent(ctx, nil, 1)
	require.NoError(t, err)
	require.Equal(t, want[:1], page)
	page, err = store.ListCommentContent(ctx, &a.ID, 0)
	require.NoError(t, err)
	require.Equal(t, want[1:], page)
	batch, err := store.CommentContentByUIDs(ctx, []string{a.UID, b.UID, c.UID, d.UID, e.UID})
	require.NoError(t, err)
	require.ElementsMatch(t, want, batch)

	const root = "00000000000000000000000002"
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, store.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: spoke.Project.UID, AuthorityUID: root, KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	_, err = store.SetRelayBindingConfig(ctx, spoke.Project.ID, db.RelayBindingConfig{ProtocolVersion: db.RelayProtocolVersion, BindingUID: "00000000000000000000000003", AuthorityUID: root, UpstreamInstanceUID: root, HubPath: []string{root, store.InstanceUID()}, LocalActor: "tester", ResetEpoch: 1})
	require.NoError(t, err)
	page, err = store.ListCommentContent(ctx, nil, 0)
	require.NoError(t, err)
	require.Equal(t, want, page)
	batch, err = store.CommentContentByUIDs(ctx, []string{d.UID})
	require.NoError(t, err)
	require.Empty(t, batch)
	comments, err := store.CommentsByIssue(ctx, spoke.Issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, d.UID, comments[0].UID)
	return nil
}
