package projecttest

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// An archived hub project can be purged when the caller asks to retire its hub
// binding. The purge removes the binding and the project's enrollments, writes
// the usual purge log, and frees the issue UIDs for another project.
func checkProjectPurgeRetiresHubBinding(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "held task", Author: "operator"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "operator", Body: "note"})
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "operator")
	require.NoError(t, err)
	scoped, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA", ProjectID: &project.ID, Actor: "operator", Capabilities: "pull,push",
	})
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, other.ID, "operator")
	require.NoError(t, err)
	kept, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EB", ProjectID: &other.ID, Actor: "operator", Capabilities: "pull",
	})
	require.NoError(t, err)

	reason := "replaced by a new project"
	retire := db.PurgeProjectParams{ProjectID: project.ID, Actor: "operator", Reason: &reason, RetireHubBinding: true}
	_, err = store.PurgeProject(ctx, retire)
	require.ErrorIs(t, err, db.ErrProjectNotArchived, "an active project is never purged")

	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "operator", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: project.ID, Actor: "operator"})
	federated, ok := errors.AsType[*db.ProjectFederatedError](err)
	require.True(t, ok, "the ordinary purge still refuses a federated project: %v", err)
	require.NotNil(t, federated)
	require.Equal(t, db.FederationRoleHub, federated.Role)

	log, err := store.PurgeProject(ctx, retire)
	require.NoError(t, err)
	require.Equal(t, project.Name, log.ProjectName)
	require.NotNil(t, log.ProjectUID)
	require.Equal(t, project.UID, *log.ProjectUID)
	require.EqualValues(t, 1, log.IssueCount)
	require.EqualValues(t, 1, log.CommentCount)
	require.Equal(t, "operator", log.Actor)
	require.NotNil(t, log.Reason)
	require.Equal(t, reason, *log.Reason)

	_, err = store.ProjectByUID(ctx, project.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = store.FederationBindingByProject(ctx, project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	enrollments, err := store.ListFederationEnrollments(ctx)
	require.NoError(t, err)
	var ids []int64
	for _, enrollment := range enrollments {
		ids = append(ids, enrollment.ID)
	}
	require.NotContains(t, ids, scoped.Enrollment.ID, "the purged project's enrollments are removed")
	require.Contains(t, ids, kept.Enrollment.ID, "another project's enrollment is untouched")

	reused, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, UID: issue.UID, Title: "held task", Author: "operator"})
	require.NoError(t, err, "the purged issue UID is free for another project")
	require.Equal(t, issue.UID, reused.UID)
	return nil
}

// Retiring a hub binding never covers a spoke replica: that project must
// leave its hub first.
func checkProjectPurgeKeepsSpokeRefusal(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, err = store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID: project.ID, HubURL: "https://daemon.example", HubProjectID: 7,
		HubProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4EX", Actor: "operator",
	})
	require.NoError(t, err)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "operator", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: project.ID, Actor: "operator", RetireHubBinding: true})
	federated, ok := errors.AsType[*db.ProjectFederatedError](err)
	require.True(t, ok, "a spoke replica is refused: %v", err)
	require.NotNil(t, federated)
	require.Equal(t, db.FederationRoleSpoke, federated.Role)
	return nil
}

// Purging an archived project records each issue's event count and min/max
// event IDs in purge_log, counting both issue_id and related_issue_id events
// in that project and excluding events from other projects.
func checkProjectPurgeIssueEventBounds(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "purge-bounds-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "purge-bounds-other")
	require.NoError(t, err)

	first, firstCreated, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "first", Author: "operator"})
	require.NoError(t, err)
	second, secondCreated, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "second", Author: "operator"})
	require.NoError(t, err)
	otherIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "other", Author: "operator"})
	require.NoError(t, err)

	_, firstCommented, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: first.ID, Author: "operator", Body: "note"})
	require.NoError(t, err)
	_, linkEvent, err := store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: first.ID, ToIssueID: second.ID, Type: "blocks", Author: "operator"},
		db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: first.ID,
			FromShortID: first.ShortID, FromUID: first.UID,
			ToShortID: second.ShortID, ToUID: second.UID,
			Actor: "operator",
		},
	)
	require.NoError(t, err)
	// Cross-project link recorded in other's stream must not be counted in project's purge_log.
	_, _, err = store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: otherIssue.ID, ToIssueID: second.ID, Type: "blocks", Author: "operator"},
		db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: otherIssue.ID,
			FromShortID: otherIssue.ShortID, FromUID: otherIssue.UID,
			ToShortID: second.ShortID, ToUID: second.UID,
			Actor: "operator",
		},
	)
	require.NoError(t, err)

	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: project.ID, Actor: "operator", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: project.ID, Actor: "operator"})
	require.NoError(t, err)

	byUID := make(map[string]db.PurgeLogExport)
	for entry, err := range store.ExportPurgeLog(ctx, db.ExportFilter{}) {
		require.NoError(t, err)
		if entry.IssueUID != nil {
			byUID[*entry.IssueUID] = entry
		}
	}

	firstLog, ok := byUID[first.UID]
	require.True(t, ok, "missing purge_log entry for first issue")
	require.EqualValues(t, 3, firstLog.EventCount)
	require.NotNil(t, firstLog.EventsDeletedMinID)
	require.NotNil(t, firstLog.EventsDeletedMaxID)
	require.Equal(t, firstCreated.ID, *firstLog.EventsDeletedMinID)
	require.Equal(t, linkEvent.ID, *firstLog.EventsDeletedMaxID)
	require.Greater(t, linkEvent.ID, firstCommented.ID)

	secondLog, ok := byUID[second.UID]
	require.True(t, ok, "missing purge_log entry for second issue")
	require.EqualValues(t, 2, secondLog.EventCount)
	require.NotNil(t, secondLog.EventsDeletedMinID)
	require.NotNil(t, secondLog.EventsDeletedMaxID)
	require.Equal(t, secondCreated.ID, *secondLog.EventsDeletedMinID)
	require.Equal(t, linkEvent.ID, *secondLog.EventsDeletedMaxID)
	return nil
}
