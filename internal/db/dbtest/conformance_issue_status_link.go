package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkIssueStatusLink(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, c := publicationClaimFixture(t, store, `{"status_sync":"two-way","link_only":true}`)
	require.NoError(t, p.ReleaseIssuePublication(ctx, c.Guard))
	now := time.Now().UTC().Truncate(time.Millisecond)
	req := db.IssuePublicationClaimParams{ProjectID: c.Issue.ProjectID, IssueID: c.Issue.ID, Provider: "notion", Link: true, Now: now, StaleBefore: now.Add(-time.Hour)}
	claim, err := p.ClaimIssuePublication(ctx, req)
	require.NoError(t, err)
	remote := db.IssuePublicationRemote{ExternalID: "page:example", Status: "closed", Version: now, SourceUpdatedAt: &now, SourceSnapshot: &db.SourceSnapshot{Title: new("Remote")}, Locator: "example"}
	attach := db.IssuePublicationAttach{Guard: claim.Guard, Remote: remote, Link: true, Actor: "worker"}
	_, _, err = p.AttachIssuePublication(ctx, attach)
	require.ErrorContains(t, err, "open in Kata but closed in Notion")
	_, err = store.ImportMappingBySource(ctx, req.ProjectID, c.Binding.SourceKey, "issue", remote.ExternalID)
	require.ErrorIs(t, err, db.ErrNotFound)
	attach.Remote.Status = "open"
	m, events, err := p.AttachIssuePublication(ctx, attach)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "issue.status_linked", events[0].Type)
	require.Nil(t, m.SourceUpdatedAt)
	require.Nil(t, m.SourceSnapshot)
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	repeat, err := p.ClaimIssuePublication(ctx, req)
	require.NoError(t, err)
	require.Equal(t, m.ID, repeat.Mapping.ID)
	other, err := createFixtureIssue(ctx, store, req.ProjectID, "Other task", "worker", nil)
	require.NoError(t, err)
	conflict := req
	conflict.IssueID = other.ID
	claim, err = p.ClaimIssuePublication(ctx, conflict)
	require.NoError(t, err)
	attach.Guard = claim.Guard
	_, _, err = p.AttachIssuePublication(ctx, attach)
	require.ErrorContains(t, err, "already maps")
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	conflict = req
	conflict.Provider = "github"
	_, err = p.ClaimIssuePublication(ctx, conflict)
	require.ErrorContains(t, err, "GitHub sync on this project imports tasks")
	_, err = store.DisableIssueSyncBindingByID(ctx, c.Binding.ID)
	require.NoError(t, err)
	_, err = p.ClaimIssuePublication(ctx, req)
	require.ErrorIs(t, err, db.ErrIssueSyncNotEnabled)
	_, events, err = p.UnlinkIssueStatus(ctx, req, "worker")
	require.NoError(t, err)
	require.Equal(t, "issue.status_unlinked", events[0].Type)
	_, _, err = p.UnlinkIssueStatus(ctx, req, "worker")
	require.ErrorContains(t, err, "no status link")
	return nil
}
