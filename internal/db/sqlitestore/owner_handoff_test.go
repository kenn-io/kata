package sqlitestore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestClaimOwner_HandedOffOwner(t *testing.T) {
	t.Parallel()
	d, ctx, project := setupTestProject(t)
	edit := func(issueID int64, title, owner *string) error {
		_, _, _, err := d.EditIssue(ctx, db.EditIssueParams{
			IssueID: issueID, Title: title, Owner: owner, Actor: "editor",
		})
		return err
	}
	rename := func(from, to string) error {
		_, err := d.RewriteAuthorIdentity(ctx, db.RewriteAuthorIdentityParams{
			ProjectID: project.ID, Actor: "editor", From: from, To: to,
		})
		return err
	}
	for _, tc := range []struct {
		name     string
		page     string
		claimant string
		after    func(issueID int64) error
		taken    bool
	}{
		{name: "title edit", page: "claude", claimant: "second", taken: true, after: func(id int64) error {
			return edit(id, new("renamed"), nil)
		}},
		{name: "permanent claim under the typed name", page: "claude", claimant: "claude", taken: true},
		{name: "claimed", page: "claude", claimant: "second", after: func(id int64) error {
			_, err := d.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: id, Actor: "first", HandoffActor: "page"})
			return err
		}},
		{name: "owner edited back", page: "claude", claimant: "second", after: func(id int64) error {
			if err := edit(id, nil, new("someone")); err != nil {
				return err
			}
			return edit(id, nil, new("claude"))
		}},
		{name: "owner renamed", page: "old-name", claimant: "second", taken: true, after: func(int64) error {
			return rename("old-name", "new-name")
		}},
		{name: "page renamed", page: "page", claimant: "second", after: func(int64) error {
			return rename("page", "renamed-page")
		}},
	} {
		issue, _ := createTesterIssue(ctx, t, d, project.ID, tc.name)
		_, _, _, err := d.UpdateOwner(ctx, issue.ID, &tc.page, "page")
		require.NoError(t, err, tc.name)
		if tc.after != nil {
			require.NoError(t, tc.after(issue.ID), tc.name)
		}

		claim, err := d.ClaimOwner(ctx, db.ClaimOwnerParams{
			IssueID: issue.ID, Actor: tc.claimant, IfUnowned: true, HandoffActor: "page",
		})

		if !tc.taken {
			assert.ErrorIs(t, err, db.ErrAlreadyAssigned, tc.name)
			continue
		}
		if assert.NoError(t, err, tc.name) {
			assert.True(t, claim.Changed, tc.name)
		}
	}
}
