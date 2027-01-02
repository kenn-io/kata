package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkReadyAssignmentExpiry(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	// Deliberately differs from wall time: all ownership decisions use At.
	at := time.Date(2035, 1, 2, 12, 0, 0, 0, time.UTC)
	fixture, err := CreateIssueFixture(ctx, store, "ready-assignment-project", "unassigned", "author", nil)
	require.NoError(t, err)
	owner := "worker"
	permanent, err := CreateFixtureIssue(ctx, store, fixture.Project.ID, "permanent", "author", &owner)
	require.NoError(t, err)
	timed := func(title string, expires time.Time) db.Issue {
		issue, err := CreateFixtureIssue(ctx, store, fixture.Project.ID, title, "author", nil)
		require.NoError(t, err)
		result, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: owner, TTL: time.Hour, Now: expires.Add(-time.Hour)})
		require.NoError(t, err)
		return result.Issue
	}
	expired := timed("expired", at.Add(-time.Second))
	boundary := timed("exact boundary", at)
	active := timed("active", at.Add(time.Second))
	scheduled := timed("scheduled", at.Add(-time.Second))
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: scheduled.ID, Actor: "author", Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2035-01-03T12:00:00Z"`)}})
	require.NoError(t, err)
	_, err = store.AddLabel(ctx, expired.ID, "selected", "author")
	require.NoError(t, err)
	blocked := timed("blocked", at.Add(-time.Second))
	_, err = store.CreateLink(ctx, db.CreateLinkParams{FromIssueID: permanent.ID, ToIssueID: blocked.ID, Type: "blocks", Author: "author"})
	require.NoError(t, err)
	other, err := CreateIssueFixture(ctx, store, "other-ready-assignment-project", "other expired", "author", nil)
	require.NoError(t, err)
	_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: other.Issue.ID, Actor: owner, TTL: time.Hour, Now: at.Add(-2 * time.Hour)})
	require.NoError(t, err)
	before, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	stored, err := store.IssueByID(ctx, expired.ID)
	require.NoError(t, err)
	for _, global := range []bool{false, true} {
		name := "project"
		if global {
			name = "global"
		}
		t.Run(name, func(t *testing.T) {
			read := func(filter db.ReadyIssuesFilter, limit int) []db.Issue {
				filter.At = at
				if global {
					rows, err := store.ReadyIssuesGlobal(ctx, limit, filter)
					require.NoError(t, err)
					issues := make([]db.Issue, len(rows))
					for i, row := range rows {
						issues[i] = row.Issue
					}
					return issues
				}
				rows, err := store.ReadyIssues(ctx, fixture.Project.ID, limit, filter)
				require.NoError(t, err)
				return rows
			}
			rows := read(db.ReadyIssuesFilter{Unowned: true}, 0)
			expected := []int64{fixture.Issue.ID, expired.ID, boundary.ID}
			if global {
				expected = append(expected, other.Issue.ID)
			}
			require.ElementsMatch(t, expected, issueIDs(rows))
			for _, row := range rows {
				require.Nil(t, row.Owner)
				require.Nil(t, row.AssignmentExpiresOn)
			}
			rows = read(db.ReadyIssuesFilter{Owner: owner}, 0)
			require.ElementsMatch(t, []int64{permanent.ID, active.ID}, issueIDs(rows))
			rows = read(db.ReadyIssuesFilter{}, 0)
			require.Len(t, rows, len(expected)+2)
			for _, row := range rows {
				if row.ID == expired.ID || row.ID == boundary.ID {
					require.Nil(t, row.Owner)
					require.Nil(t, row.AssignmentExpiresOn)
				}
				if row.ID == active.ID {
					require.Equal(t, owner, *row.Owner)
					require.Equal(t, active.AssignmentExpiresOn, row.AssignmentExpiresOn)
				}
			}
			rows = read(db.ReadyIssuesFilter{Unowned: true, Labels: []string{"selected"}}, 1)
			require.Equal(t, []int64{expired.ID}, issueIDs(rows))
			rows = read(db.ReadyIssuesFilter{Unowned: true, ExcludeLabels: []string{"selected"}, AllowedIssueIDs: []int64{expired.ID, boundary.ID}}, 1)
			require.Equal(t, []int64{boundary.ID}, issueIDs(rows))
		})
	}
	after, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after, "ready reads must not emit events")
	unchanged, err := store.IssueByID(ctx, expired.ID)
	require.NoError(t, err)
	require.Equal(t, stored, unchanged, "effective ownership must not mutate stored state")
	return nil
}

func checkReadyExcludeOtherLeases(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	at := time.Date(2035, 1, 2, 12, 0, 0, 0, time.UTC)
	project, err := store.CreateProject(ctx, "ready-lease-project")
	require.NoError(t, err)

	mk := func(title string, owner *string) db.Issue {
		issue, err := CreateFixtureIssue(ctx, store, project.ID, title, "author", owner)
		require.NoError(t, err)
		return issue
	}
	free := mk("free", nil)
	otherHard := mk("other hard lease", nil)
	otherTimed := mk("other timed lease", nil)
	otherExpired := mk("other expired lease", nil)
	otherReleased := mk("other released lease", nil)
	sameInstOtherActor := mk("same instance other actor", nil)
	sameCaller := mk("same caller", nil)
	ownerWorker := "worker"
	ownedOtherLease := mk("owned with foreign lease", &ownerWorker)

	localInst := "01J0000000000000000000000A"
	otherInst := "01J0000000000000000000000B"
	otherPrincipal := db.ClaimPrincipal{HolderInstanceUID: otherInst, Holder: "peer-b", ClientKind: "agent"}
	sameInstPeer := db.ClaimPrincipal{HolderInstanceUID: localInst, Holder: "bob", ClientKind: "agent"}
	callerPrincipal := db.ClaimPrincipal{HolderInstanceUID: localInst, Holder: "alice", ClientKind: "agent"}

	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: otherHard.UID, Principal: otherPrincipal, ClaimKind: "hard", Now: at.Add(-time.Minute),
	})
	require.NoError(t, err)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: otherTimed.UID, Principal: otherPrincipal, ClaimKind: "timed", TTL: time.Hour, Now: at.Add(-time.Minute),
	})
	require.NoError(t, err)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: otherExpired.UID, Principal: otherPrincipal, ClaimKind: "timed", TTL: time.Minute, Now: at.Add(-2 * time.Minute),
	})
	require.NoError(t, err)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: otherReleased.UID, Principal: otherPrincipal, ClaimKind: "hard", Now: at.Add(-2 * time.Minute),
	})
	require.NoError(t, err)
	_, err = store.ReleaseClaim(ctx, db.ReleaseClaimParams{
		ProjectID: project.ID, IssueRef: otherReleased.UID, Principal: otherPrincipal, Reason: "done", Now: at.Add(-time.Minute),
	})
	require.NoError(t, err)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: sameInstOtherActor.UID, Principal: sameInstPeer, ClaimKind: "hard", Now: at.Add(-time.Minute),
	})
	require.NoError(t, err)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: sameCaller.UID, Principal: callerPrincipal, ClaimKind: "hard", Now: at.Add(-time.Minute),
	})
	require.NoError(t, err)
	_, err = store.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: ownedOtherLease.UID, Principal: otherPrincipal, ClaimKind: "hard", Now: at.Add(-time.Minute),
	})
	require.NoError(t, err)

	for _, global := range []bool{false, true} {
		name := "project"
		if global {
			name = "global"
		}
		t.Run(name, func(t *testing.T) {
			read := func(filter db.ReadyIssuesFilter) []int64 {
				filter.At = at
				if global {
					rows, err := store.ReadyIssuesGlobal(ctx, 0, filter)
					require.NoError(t, err)
					issues := make([]db.Issue, len(rows))
					for i, row := range rows {
						issues[i] = row.Issue
					}
					return issueIDs(issues)
				}
				rows, err := store.ReadyIssues(ctx, project.ID, 0, filter)
				require.NoError(t, err)
				return issueIDs(rows)
			}

			// Local socket caller (empty Holder): excludes leases from other instances, keeps own instance.
			instOnly := read(db.ReadyIssuesFilter{
				Unowned:            true,
				ExcludeOtherLeases: &db.ClaimPrincipal{HolderInstanceUID: localInst},
			})
			require.ElementsMatch(t, []int64{free.ID, otherExpired.ID, otherReleased.ID, sameInstOtherActor.ID, sameCaller.ID}, instOnly)

			// Identified caller (alice on localInst): also excludes bob's lease on localInst.
			namedCaller := read(db.ReadyIssuesFilter{
				Unowned:            true,
				ExcludeOtherLeases: &callerPrincipal,
			})
			require.ElementsMatch(t, []int64{free.ID, otherExpired.ID, otherReleased.ID, sameCaller.ID}, namedCaller)

			// Explicit Owner filter still returns that owner's work regardless of foreign lease.
			byOwner := read(db.ReadyIssuesFilter{
				Owner:              ownerWorker,
				ExcludeOtherLeases: &callerPrincipal,
			})
			require.ElementsMatch(t, []int64{ownedOtherLease.ID}, byOwner)
		})
	}
	return nil
}
