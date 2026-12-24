package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

// checkImportSourceOwnsOwner pins owner imports for providers that own the
// assignee. A source version newer than the mapping's last observation sets the
// owner even when a later local write (a comment, a claim) made the row newer.
// Other providers replace a local owner only when the source assignee changes.
func checkImportSourceOwnsOwner(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "source-owner-import")
	if err != nil {
		return err
	}
	base := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Millisecond)
	assignee := "tracker:person-one"
	source := "tracker"

	importAt := func(externalID, title string, owner *string, updatedAt time.Time, ownsOwner bool) (db.ImportBatchResult, db.Issue) {
		result, _, importErr := store.ImportBatch(ctx, db.ImportBatchParams{
			ProjectID: project.ID, Source: source, Actor: "tracker-sync", SourceOwnsContent: true, SourceOwnsOwner: ownsOwner,
			Items: []db.ImportItem{{
				ExternalID: externalID, Title: title, Body: "body", Author: "alice",
				Owner: owner, Status: "open", CreatedAt: base, UpdatedAt: updatedAt,
			}},
		})
		require.NoError(t, importErr)
		mapping, mappingErr := store.ImportMappingBySource(ctx, project.ID, source, "issue", externalID)
		require.NoError(t, mappingErr)
		require.NotNil(t, mapping.IssueID)
		issue, issueErr := store.IssueByID(ctx, *mapping.IssueID)
		require.NoError(t, issueErr)
		return result, issue
	}
	comment := func(issue db.Issue) {
		_, _, commentErr := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "local note", Author: "agent"})
		require.NoError(t, commentErr)
	}

	// A comment after the source assignment makes the row newer than the source
	// version that carries the assignee.
	_, issue := importAt("assigned", "Source title", nil, base, true)
	comment(issue)
	result, issue := importAt("assigned", "Renamed upstream", &assignee, base.Add(time.Hour), true)
	assert.Equal(t, 1, result.Updated, "an owner change from a newer source version is an update")
	require.NotNil(t, issue.Owner)
	assert.Equal(t, assignee, *issue.Owner)
	assert.Equal(t, "Renamed upstream", issue.Title)
	folded, err := foldProjectIssues(ctx, store, project.ID)
	require.NoError(t, err)
	require.NotNil(t, folded.Issues[issue.UID].Owner)
	assert.Equal(t, assignee, *folded.Issues[issue.UID].Owner, "folded owner must match the persisted row")

	// The same source version again changes nothing.
	result, issue = importAt("assigned", "Renamed upstream", &assignee, base.Add(time.Hour), true)
	assert.Equal(t, 1, result.Unchanged)
	assert.Equal(t, assignee, *issue.Owner)

	// A newer source version without an assignee unassigns.
	comment(issue)
	_, issue = importAt("assigned", "Renamed upstream", nil, base.Add(2*time.Hour), true)
	assert.Nil(t, issue.Owner, "a newer unassigned source version clears the owner")

	// A newer source version replaces a later local claim: the source owns the owner.
	_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "agent", TTL: time.Hour, Now: time.Now().UTC()})
	require.NoError(t, err)
	_, issue = importAt("assigned", "Renamed upstream", &assignee, base.Add(150*time.Minute), true)
	require.NotNil(t, issue.Owner)
	assert.Equal(t, assignee, *issue.Owner)
	assert.Nil(t, issue.AssignmentExpiresOn, "the replaced claim's deadline is cleared")

	// A source version older than the last observation never sets the owner.
	comment(issue)
	_, issue = importAt("assigned", "Renamed upstream", nil, base.Add(30*time.Minute), true)
	require.NotNil(t, issue.Owner)
	assert.Equal(t, assignee, *issue.Owner)

	// Without the opt-in, only a changed upstream assignee replaces the owner.
	_, kept := importAt("not-owned", "Source title", nil, base, false)
	comment(kept)
	result, kept = importAt("not-owned", "Source title", &assignee, base.Add(time.Hour), false)
	assert.Equal(t, 1, result.Updated)
	require.Equal(t, &assignee, kept.Owner)
	_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: kept.ID, Actor: "agent", Force: true, TTL: time.Hour, Now: time.Now().UTC()})
	require.NoError(t, err)
	_, kept = importAt("not-owned", "Renamed upstream", &assignee, base.Add(2*time.Hour), false)
	assert.Equal(t, new("agent"), kept.Owner)
	assert.NotNil(t, kept.AssignmentExpiresOn)

	// The same Beads export now reports the assignee instead of the creator.
	source = "beads"
	for _, id := range []string{"untouched", "assigned", "claimed", "removed"} {
		_, original := importAt(id, id, new("creator"), base, false)
		want := new("alice")
		var expiry *time.Time
		switch id {
		case "assigned":
			want = new("local")
			_, _, _, err = store.UpdateOwner(ctx, original.ID, want, "agent")
		case "claimed":
			want = new("agent")
			now := time.Now().UTC().Truncate(time.Millisecond)
			expiry = new(now.Add(time.Hour))
			_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: original.ID, Actor: "agent", Force: true, TTL: time.Hour, Now: now})
		case "removed":
			want = nil
			_, _, _, err = store.UnassignOwner(ctx, original.ID, "agent", original.Owner)
		}
		require.NoError(t, err)
		_, same := importAt(id, id, new("alice"), base, false)
		assert.Equal(t, want, same.Owner, id)
		assert.Equal(t, expiry, same.AssignmentExpiresOn, id)
		_, newer := importAt(id, id, new("bob"), base.Add(time.Hour), false)
		assert.Equal(t, new("bob"), newer.Owner, id)
		assert.Nil(t, newer.AssignmentExpiresOn, id)
	}
	return nil
}
