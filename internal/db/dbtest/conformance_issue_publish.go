package dbtest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/syncfixture"
	"go.kenn.io/kata/internal/uid"
)

func checkIssuePublishCrossProviderPending(t *testing.T, store db.Storage) error {
	p, claim, pending := publicationFixture(t, store, `{}`)
	ctx := t.Context()
	now := time.Now().UTC()
	_, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: claim.Issue.ProjectID, IssueID: claim.Issue.ID, Provider: "github", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.ErrorContains(t, err, pending.AttemptUID)
	_, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: claim.Issue.ProjectID, Provider: "github", SourceKey: "github:other", RemoteID: "other", DisplayName: "Other", Config: []byte(`{}`), IntervalSeconds: 60})
	require.ErrorIs(t, err, db.ErrIssueSyncProjectAlreadyBound)
	return nil
}

// A recorded attempt is durable past claim expiry, and neither a second begin
// nor a recovery claim can ever authorize another create.
func checkIssuePublishTransitions(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	p, claim, pending := publicationFixture(t, store, `{}`)
	require.Equal(t, db.IssuePublicationDispatching, pending.Phase)
	require.Equal(t, claim.Issue.ProjectUID, pending.ProjectUID)
	require.Equal(t, claim.Issue.UID, pending.IssueUID)
	_, err := p.BeginIssuePublication(ctx, claim.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAX")
	require.Error(t, err, "one attempt is pending per project")
	other := backend.OpenSame(t, store).(db.IssuePublicationStore)
	saved, err := other.PendingIssuePublication(ctx, claim.Issue.ProjectID)
	require.NoError(t, err)
	require.Equal(t, pending, *saved)
	later := claim.Guard.StartedAt.Add(2 * time.Hour)
	resumed, err := other.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: claim.Issue.ProjectID, IssueID: claim.Issue.ID, Provider: "notion", Now: later, StaleBefore: later.Add(-time.Hour)})
	require.NoError(t, err, "a pending attempt claims as recovery")
	require.Equal(t, pending.AttemptUID, resumed.Pending.AttemptUID)
	require.True(t, resumed.Guard.Recovery)
	_, err = other.ResolveIssuePublication(ctx, db.IssuePublicationResolve{Guard: resumed.Guard, AttemptUID: pending.AttemptUID, Actor: "worker", Message: "Inspected the destination and confirmed no object was created."})
	require.NoError(t, err)
	_, err = other.BeginIssuePublication(ctx, resumed.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAX")
	require.Error(t, err, "a recovery claim cannot create")
	return nil
}

// publicationClaimFixture claims a native issue under a Notion binding.
func publicationClaimFixture(t *testing.T, store db.Storage, config string) (db.IssuePublicationStore, db.IssuePublicationClaim) {
	t.Helper()
	ctx := t.Context()
	f, err := CreateIssueFixture(ctx, store, "example-project", "Native title", "native-author", nil)
	require.NoError(t, err)
	// Publishing must select Notion even when another provider was bound first.
	_, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: []byte("{}"), IntervalSeconds: 60})
	require.NoError(t, err)
	_, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: "notion:example-source", RemoteID: "example-source", DisplayName: "Example", Config: []byte(config), IntervalSeconds: 60})
	require.NoError(t, err)
	p, ok := store.(db.IssuePublicationStore)
	require.True(t, ok)
	return p, claimPublication(t, p, f.Project.ID, f.Issue.ID, false)
}

const publicationAttempt = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

// publicationFixture also records the attempt, as the publisher does
// immediately before the remote create.
func publicationFixture(t *testing.T, store db.Storage, config string) (db.IssuePublicationStore, db.IssuePublicationClaim, db.IssuePublication) {
	t.Helper()
	p, claim := publicationClaimFixture(t, store, config)
	pending, err := p.BeginIssuePublication(t.Context(), claim.Guard, publicationAttempt)
	require.NoError(t, err)
	return p, claim, pending
}

func claimPublication(t *testing.T, p db.IssuePublicationStore, projectID, issueID int64, recovery bool) db.IssuePublicationClaim {
	t.Helper()
	claim, err := tryClaimPublication(t, p, projectID, issueID, recovery)
	require.NoError(t, err)
	return claim
}

func tryClaimPublication(t *testing.T, p db.IssuePublicationStore, projectID, issueID int64, recovery bool) (db.IssuePublicationClaim, error) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	return p.ClaimIssuePublication(t.Context(), db.IssuePublicationClaimParams{ProjectID: projectID, IssueID: issueID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: recovery})
}

func publicationRemote() db.IssuePublicationRemote {
	return db.IssuePublicationRemote{ExternalID: "page:example-page", URL: "https://www.notion.so/example-page", Status: "open", RawStatus: new("todo"), Version: time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)}
}

func checkIssuePublishAttach(t *testing.T, store db.Storage, _ Backend) error {
	p, claim, pending := publicationFixture(t, store, `{"status_sync":"two-way"}`)
	ctx := t.Context()
	remote := publicationRemote()
	remote.ObservationOnly = true
	require.NoError(t, p.RecordIssuePublicationCreated(ctx, claim.Guard, pending.AttemptUID, remote))
	saved, err := p.PendingIssuePublication(ctx, claim.Guard.ProjectID)
	require.NoError(t, err)
	require.Equal(t, "created", saved.Phase)
	require.Equal(t, remote.ExternalID, saved.Remote.ExternalID)
	_, _, _, err = store.CloseIssue(ctx, claim.Issue.ID, "done", "worker", "Closed during publication", nil)
	require.NoError(t, err)
	_, latest, _, err := store.ReopenIssue(ctx, claim.Issue.ID, "worker")
	require.NoError(t, err)
	// The retry reads a task edited after the create returned only its identity.
	remote.SourceSnapshot = &db.SourceSnapshot{Title: new("Renamed"), Body: new("Edited description"), Priority: new(int64(2)), Assignee: new("worker")}
	mapping, events, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
	require.NoError(t, err)
	require.Equal(t, &claim.Issue.Title, mapping.SourceSnapshot.Title)
	require.Equal(t, &claim.Issue.Body, mapping.SourceSnapshot.Body)
	require.Equal(t, remote.SourceSnapshot.Priority, mapping.SourceSnapshot.Priority)
	require.Equal(t, remote.SourceSnapshot.Assignee, mapping.SourceSnapshot.Assignee)
	require.Equal(t, claim.Issue.ID, *mapping.IssueID)
	require.Equal(t, claim.Binding.SourceKey, mapping.Source)
	require.Len(t, events, 1, "a publication is audited")
	require.Equal(t, db.IssuePublishedEventType, events[0].Type)
	require.Equal(t, "worker", events[0].Actor, "the attempt's actor publishes it")
	require.Equal(t, claim.Issue.UID, *events[0].IssueUID)
	require.NotContains(t, string(events[0].Payload), "Native title", "issue content stays out of the audit event")
	require.Equal(t, remote.ExternalID, mapping.ExternalID)
	updatedBinding, err := store.IssueSyncBindingByID(ctx, claim.Binding.ID)
	require.NoError(t, err)
	publicConfig, err := db.PublicIssueSyncConfig(updatedBinding.Config)
	require.NoError(t, err)
	require.JSONEq(t, `{"status_sync":"two-way"}`, string(publicConfig))
	published, err := db.HasIssueSyncPublishedRevision(updatedBinding.Config, remote.ExternalID)
	require.NoError(t, err)
	require.True(t, published, "an observation-only publication records the content revision it sent")
	saved, err = p.PendingIssuePublication(ctx, claim.Guard.ProjectID)
	require.NoError(t, err)
	require.Nil(t, saved)
	current, err := store.IssueByID(ctx, claim.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "Native title", current.Title)
	require.Equal(t, "native-author", current.Author)
	state, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: claim.Binding.ID, Provider: "notion", StartedAt: claim.Guard.StartedAt, BindingUpdatedAt: &updatedBinding.UpdatedAt}, mapping.ID)
	require.NoError(t, err)
	require.Equal(t, latest.UID, state.State.PendingEventUID)
	require.Equal(t, "todo", *state.State.Observed.Raw)
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	return nil
}

// A retry that finds the created object already completed lets the next import
// close the issue. Local edits and a later reopen in Kata stand.
func checkIssuePublishRemoteClose(t *testing.T, _ db.Storage, backend Backend) error {
	for _, tc := range []struct {
		name              string
		snapshot, editing bool
	}{{"snapshot", true, false}, {"timestamp only", false, false}, {"edited during create", true, true}, {"edited, timestamp only", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := backend.Open(t)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			p, claim, pending := publicationFixture(t, store, `{}`)
			title := claim.Issue.Title
			if tc.editing {
				title = "Local title"
				_, _, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: claim.Issue.ID, Title: &title, Actor: "worker"})
				require.NoError(t, err)
			}
			_, err := store.AddLabel(ctx, claim.Issue.ID, "local", "worker")
			require.NoError(t, err)
			at := time.Now().UTC().Truncate(time.Millisecond)
			item := db.ImportItem{ExternalID: "page:example-page", Title: claim.Issue.Title, Author: "worker", Status: "closed", ClosedReason: new("done"), ClosedAt: &at, CreatedAt: at, UpdatedAt: at}
			batch := db.ImportBatchParams{ProjectID: claim.Issue.ProjectID, Source: claim.Binding.SourceKey, Actor: "notion-sync", SourceOwnsContent: true, Items: []db.ImportItem{item}}
			remote := publicationRemote()
			remote.Status, remote.RawStatus, remote.Version, remote.SourceUpdatedAt = "closed", new("done"), at, &at
			if tc.snapshot {
				remote.SourceSnapshot = db.SnapshotImport(batch, item)
			}
			_, _, err = p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
			require.NoError(t, err)
			require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
			pull := func() db.Issue {
				_, _, err := store.ImportBatch(ctx, batch)
				require.NoError(t, err)
				issue, err := store.IssueByID(ctx, claim.Issue.ID)
				require.NoError(t, err)
				return issue
			}
			issue := pull()
			require.Equal(t, "closed", issue.Status)
			require.Equal(t, title, issue.Title)
			labels, err := store.LabelsByIssue(ctx, issue.ID)
			require.NoError(t, err)
			require.Len(t, labels, 1)
			_, _, _, err = store.ReopenIssue(ctx, issue.ID, "worker")
			require.NoError(t, err)
			require.Equal(t, "open", pull().Status)
		})
	}
	return nil
}

func checkIssuePublishLegacyAliasCollision(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	fixture, err := CreateIssueFixture(ctx, store, "example-project", "Existing mapped issue", "worker", nil)
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: fixture.Project.ID, Title: "Adoption target", Author: "worker"})
	require.NoError(t, err)
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: fixture.Project.ID, Provider: "github", SourceKey: "github:example-source", RemoteID: "example-repo", DisplayName: "Example repository", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	legacy, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: fixture.Project.ID, Source: binding.SourceKey, ObjectType: "issue", ExternalID: "issue-number:7", IssueID: &fixture.Issue.ID})
	require.NoError(t, err)
	_, err = store.DisableIssueSyncBindingByID(ctx, binding.ID)
	require.NoError(t, err)
	publication, ok := store.(db.IssuePublicationStore)
	require.True(t, ok)
	now := time.Now().UTC().Truncate(time.Millisecond)
	claim, err := publication.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: fixture.Project.ID, IssueID: target.ID, Provider: "github", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: true})
	require.NoError(t, err)
	var remote db.IssuePublicationRemote
	require.NoError(t, json.Unmarshal([]byte(`{"external_id":"issue-id:456","legacy_external_ids":["issue-number:7"],"status":"open"}`), &remote))
	_, _, err = publication.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, Remote: remote, Actor: "worker"})
	require.Error(t, err, "adoption must reject a legacy GitHub identity already owned by another issue")
	require.NoError(t, publication.ReleaseIssuePublication(ctx, claim.Guard))
	_, err = store.ImportMappingBySource(ctx, fixture.Project.ID, binding.SourceKey, "issue", "issue-id:456")
	require.ErrorIs(t, err, db.ErrNotFound, "rejected adoption must not create a canonical mapping for the other issue")
	gotLegacy, err := store.ImportMappingBySource(ctx, fixture.Project.ID, binding.SourceKey, "issue", "issue-number:7")
	require.NoError(t, err)
	require.Equal(t, legacy.ID, gotLegacy.ID)
	require.Equal(t, &fixture.Issue.ID, gotLegacy.IssueID)
	return nil
}

func checkIssuePublishImportFence(t *testing.T, store db.Storage, backend Backend) error {
	p, claim, pending := publicationFixture(t, store, `{}`)
	ctx := t.Context()
	// Generic import has no runner guard, but must still respect source ownership.
	other := backend.OpenSame(t, store)
	now := time.Now().UTC().Add(time.Hour)
	batch := db.ImportBatchParams{ProjectID: claim.Issue.ProjectID, Source: claim.Binding.SourceKey, Actor: "worker", Items: []db.ImportItem{{ExternalID: "page:example-page", Title: "Remote title", Author: "remote-author", Status: "open", CreatedAt: now, UpdatedAt: now}}}
	_, _, err := other.ImportBatch(ctx, batch)
	require.Error(t, err, "pending publication must prevent duplicate native issue through generic import")
	remote := publicationRemote()
	require.NoError(t, p.RecordIssuePublicationCreated(ctx, claim.Guard, pending.AttemptUID, remote))
	_, _, err = p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
	require.NoError(t, err)
	result, _, err := other.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Zero(t, result.Created)
	require.Equal(t, 1, result.Updated)
	mapping, err := other.ImportMappingBySource(ctx, claim.Issue.ProjectID, claim.Binding.SourceKey, "issue", remote.ExternalID)
	require.NoError(t, err)
	require.Equal(t, claim.Issue.ID, *mapping.IssueID)
	return nil
}

func checkIssuePublishPendingDetails(t *testing.T, store db.Storage, _ Backend) error {
	p, claim, pending := publicationFixture(t, store, `{}`)
	other, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: claim.Issue.ProjectID, Title: "Other", Author: "worker"})
	require.NoError(t, err)
	_, err = p.ClaimIssuePublication(t.Context(), db.IssuePublicationClaimParams{ProjectID: claim.Issue.ProjectID, IssueID: other.ID, Provider: "notion", Now: time.Now(), StaleBefore: time.Now().Add(-time.Hour), Recovery: true})
	var blocked *db.IssuePublicationPendingError
	require.ErrorAs(t, err, &blocked)
	require.NotNil(t, blocked)
	require.Equal(t, pending.AttemptUID, blocked.AttemptUID)
	require.Equal(t, claim.Issue.UID, blocked.IssueUID)
	return nil
}

func checkIssuePublishConflict(t *testing.T, store db.Storage, _ Backend) error {
	p, claim, pending := publicationFixture(t, store, `{}`)
	ctx := t.Context()
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: claim.Issue.ProjectID, Title: "Other", Author: "worker"})
	require.NoError(t, err)
	remote := publicationRemote()
	existing, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: claim.Issue.ProjectID, Source: claim.Binding.SourceKey, ObjectType: "issue", ExternalID: remote.ExternalID, IssueID: &other.ID})
	require.NoError(t, err)
	require.NoError(t, p.RecordIssuePublicationCreated(ctx, claim.Guard, pending.AttemptUID, remote))
	_, _, err = p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
	require.Error(t, err)
	actual, err := store.ImportMappingBySource(ctx, claim.Issue.ProjectID, claim.Binding.SourceKey, "issue", remote.ExternalID)
	require.NoError(t, err)
	require.Equal(t, existing.ID, actual.ID)
	require.Equal(t, other.ID, *actual.IssueID)
	saved, err := p.PendingIssuePublication(ctx, claim.Issue.ProjectID)
	require.NoError(t, err)
	require.Equal(t, pending.AttemptUID, saved.AttemptUID)
	return nil
}

func checkIssuePublishResolve(t *testing.T, store db.Storage, _ Backend) error {
	p, claim, pending := publicationFixture(t, store, `{}`)
	ctx := t.Context()
	params := db.IssuePublicationResolve{Guard: claim.Guard, AttemptUID: "01ARZ3NDEKTSV4RRFFQ69G5FAX", Actor: "operator", Message: "Inspected the destination and confirmed no object was created."}
	_, err := p.ResolveIssuePublication(ctx, params)
	require.Error(t, err, "stale attempt cannot clear pending")
	params.AttemptUID = pending.AttemptUID
	params.Message = " \n\t "
	_, err = p.ResolveIssuePublication(ctx, params)
	require.Error(t, err, "inspection evidence is required")
	params.Message = "Inspected the destination and confirmed no object was created."
	events, err := p.ResolveIssuePublication(ctx, params)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, "operator", events[0].Actor)
	require.Equal(t, "example-project", events[0].ProjectName)
	require.Contains(t, events[0].Payload, params.Message)
	require.Contains(t, events[0].Payload, pending.AttemptUID)
	saved, err := p.PendingIssuePublication(ctx, claim.Issue.ProjectID)
	require.NoError(t, err)
	require.Nil(t, saved)
	_, err = p.ResolveIssuePublication(ctx, params)
	require.Error(t, err, "same attestation cannot clear a later attempt")
	return nil
}

func checkIssuePublishDisabledAdoption(t *testing.T, store db.Storage, _ Backend) error {
	p, claim := publicationClaimFixture(t, store, `{}`)
	ctx := t.Context()
	_, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, Remote: publicationRemote(), Actor: "worker"})
	require.Error(t, err, "adoption without pending requires disabled binding")
	_, err = store.DisableIssueSyncBindingByID(ctx, claim.Binding.ID)
	require.NoError(t, err)
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	now := time.Now().UTC().Add(time.Second)
	recovery, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: claim.Issue.ProjectID, IssueID: claim.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: true})
	require.NoError(t, err)
	require.Nil(t, recovery.Pending)
	mapping, events, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: recovery.Guard, Remote: publicationRemote(), Actor: "restorer"})
	require.NoError(t, err)
	require.Equal(t, claim.Issue.ID, *mapping.IssueID)
	require.Len(t, events, 1, "an adoption is audited")
	require.Equal(t, db.IssuePublishedEventType, events[0].Type)
	require.Equal(t, "restorer", events[0].Actor)
	require.JSONEq(t, `{"provider":"notion","external_id":"page:example-page","url":"https://www.notion.so/example-page","adopted":true}`, string(events[0].Payload))
	_, replayed, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: recovery.Guard, Remote: publicationRemote(), Actor: "restorer"})
	require.NoError(t, err)
	require.Empty(t, replayed, "a repeated adoption records nothing")
	b, err := store.IssueSyncBindingByID(ctx, claim.Binding.ID)
	require.NoError(t, err)
	require.False(t, b.Enabled)
	return nil
}

func checkIssuePublishConfigRecovery(t *testing.T, _ db.Storage, backend Backend) error {
	for _, change := range []string{"config", "disable"} {
		t.Run(change, func(t *testing.T) {
			store := backend.Open(t)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			p, claim, pending := publicationFixture(t, store, `{}`)
			ctx := t.Context()
			var err error
			if change == "disable" {
				_, err = store.DisableIssueSyncBindingByID(ctx, claim.Binding.ID)
			} else {
				_, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: claim.Issue.ProjectID, Provider: "notion", SourceKey: claim.Binding.SourceKey, RemoteID: claim.Binding.RemoteID, DisplayName: "Example renamed", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
			}
			require.NoError(t, err)
			remote := publicationRemote()
			require.NoError(t, p.RecordIssuePublicationCreated(ctx, claim.Guard, pending.AttemptUID, remote))
			_, _, err = p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
			require.Error(t, err)
			require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
			now := time.Now().UTC().Add(time.Second)
			recovery, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: claim.Issue.ProjectID, IssueID: claim.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: true})
			require.NoError(t, err)
			_, _, err = p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: recovery.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
			require.NoError(t, err)
			if change == "disable" {
				binding, err := store.IssueSyncBindingByID(ctx, claim.Binding.ID)
				require.NoError(t, err)
				require.False(t, binding.Enabled)
			}
		})
	}
	return nil
}

// A closed issue cannot be sent. An issue that is already mapped claims as an
// idempotent read even when closed and disabled.
func checkIssuePublishInputFences(t *testing.T, store db.Storage, _ Backend) error {
	p, claim := publicationClaimFixture(t, store, `{}`)
	ctx := t.Context()
	_, _, _, err := store.CloseIssue(ctx, claim.Issue.ID, "done", "worker", "Closed before publication", nil)
	require.NoError(t, err)
	_, err = p.BeginIssuePublication(ctx, claim.Guard, publicationAttempt)
	require.ErrorIs(t, err, db.ErrImportValidation, "closed issues cannot create")
	saved, err := p.PendingIssuePublication(ctx, claim.Issue.ProjectID)
	require.NoError(t, err)
	require.Nil(t, saved)
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	_, err = tryClaimPublication(t, p, claim.Issue.ProjectID, claim.Issue.ID, false)
	require.ErrorIs(t, err, db.ErrImportValidation, "closed issues cannot be claimed for a new publication")
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: claim.Issue.ProjectID, Source: claim.Binding.SourceKey, ObjectType: "issue", ExternalID: "page:existing", IssueID: &claim.Issue.ID})
	require.NoError(t, err)
	_, err = store.DisableIssueSyncBindingByID(ctx, claim.Binding.ID)
	require.NoError(t, err)
	existing := claimPublication(t, p, claim.Issue.ProjectID, claim.Issue.ID, false)
	require.NotNil(t, existing.Mapping)
	require.Equal(t, "page:existing", existing.Mapping.ExternalID)
	return nil
}

func checkIssuePublishConcurrentClaim(t *testing.T, store db.Storage, backend Backend) error {
	p, claim := publicationClaimFixture(t, store, `{}`)
	ctx := t.Context()
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	status, err := store.IssueSyncStatusByBinding(ctx, claim.Binding.ID)
	require.NoError(t, err)
	require.Nil(t, status.LastAttemptAt, "publishing must not postpone the next sync")
	other := backend.OpenSame(t, store).(db.IssuePublicationStore)
	now := time.Now().UTC().Add(time.Second).Truncate(time.Millisecond)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, claim.Binding.ID, "notion", now, now)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NoError(t, store.RenewIssueSyncClaim(ctx, claim.Binding.ID, now, now.Add(50*time.Minute)))
	_, err = p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: claim.Issue.ProjectID, IssueID: claim.Issue.ID, Provider: "notion", Now: now.Add(51 * time.Minute), StaleBefore: now.Add(time.Minute)})
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning, "publishing cannot take over a run that makes progress")
	_, err = store.RecordIssueSyncError(ctx, db.IssueSyncErrorParams{BindingID: claim.Binding.ID, StartedAt: now, At: now, Error: "example failure"})
	require.NoError(t, err)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, candidate := range []db.IssuePublicationStore{p, other} {
		go func() {
			<-start
			_, err := candidate.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: claim.Issue.ProjectID, IssueID: claim.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
			results <- err
		}()
	}
	close(start)
	a, b := <-results, <-results
	require.True(t, (a == nil) != (b == nil), "exactly one publisher owns the binding: %v, %v", a, b)
	if a != nil {
		require.ErrorIs(t, a, db.ErrIssueSyncAlreadyRunning)
	}
	if b != nil {
		require.ErrorIs(t, b, db.ErrIssueSyncAlreadyRunning)
	}
	return nil
}

func checkIssuePublishMappedDuringPending(t *testing.T, store db.Storage, _ Backend) error {
	p, claim, _ := publicationFixture(t, store, `{}`)
	ctx := t.Context()
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: claim.Issue.ProjectID, Title: "Already published", Author: "worker"})
	require.NoError(t, err)
	m, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: other.ProjectID, Source: claim.Binding.SourceKey, ObjectType: "issue", ExternalID: "page:existing", IssueID: &other.ID})
	require.NoError(t, err)
	now := time.Now().UTC()
	result, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: other.ProjectID, IssueID: other.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
	require.NoError(t, err, "already-published read does not compete with another pending create")
	require.NotNil(t, result.Mapping)
	require.Equal(t, m.ID, result.Mapping.ID)
	return nil
}

func checkIssuePublishOwnership(t *testing.T, store db.Storage, _ Backend) error {
	p, claim := publicationClaimFixture(t, store, `{}`)
	ctx := t.Context()
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	_, _, err := store.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{ProjectID: claim.Issue.ProjectID, IssueID: claim.Issue.ID, ConnectorInstance: "notes", ExternalRootKey: "example-root", ExternalAccountKey: "example-account", Actor: "worker", ReceiveCommentsAfter: time.Now().UTC()})
	require.NoError(t, err)
	now := time.Now().UTC()
	_, err = p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: claim.Issue.ProjectID, IssueID: claim.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
	require.ErrorIs(t, err, db.ErrExternalRootIssueSyncConflict)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: claim.Issue.ProjectID, Title: "Other source", Author: "worker"})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: other.ProjectID, Source: "other:source", ObjectType: "issue", ExternalID: "item:existing", IssueID: &other.ID})
	require.NoError(t, err)
	_, err = p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: other.ProjectID, IssueID: other.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
	require.Error(t, err)
	second, err := store.CreateProject(ctx, "second-project")
	require.NoError(t, err)
	_, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: second.ID, Provider: "notion", SourceKey: "notion:second", RemoteID: "second", DisplayName: "Second source", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	unowned, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: claim.Issue.ProjectID, Title: "Unmapped native issue", Author: "worker"})
	require.NoError(t, err)
	_, err = p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: second.ID, IssueID: unowned.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
	require.Error(t, err, "project mismatch fails despite a valid binding and unowned issue")
	status, err := syncfixture.SingleIssueSyncStatus(ctx, store, second.ID)
	require.NoError(t, err)
	require.Nil(t, status.SyncStartedAt, "rejected cross-project publication never acquires the binding")
	return nil
}

// Attachment requires a validated remote observation.
func checkIssuePublishRejectsUnobservedRemote(t *testing.T, store db.Storage, _ Backend) error {
	p, claim, pending := publicationFixture(t, store, `{}`)
	remote := db.IssuePublicationRemote{ExternalID: "page:remote"}
	require.NoError(t, p.RecordIssuePublicationCreated(t.Context(), claim.Guard, pending.AttemptUID, remote))
	_, _, err := p.AttachIssuePublication(t.Context(), db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
	require.ErrorIs(t, err, db.ErrImportValidation, "attachment still requires a validated observation")
	return nil
}

func checkIssuePublishFederatedIntent(t *testing.T, store db.Storage, _ Backend) error {
	p, claim, pending := publicationFixture(t, store, `{"status_sync":"two-way"}`)
	ctx := t.Context()
	_, err := store.EnableProjectFederation(ctx, claim.Guard.ProjectID, "worker")
	require.NoError(t, err)
	project, err := store.ProjectByID(ctx, claim.Guard.ProjectID)
	require.NoError(t, err)
	events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
	require.NoError(t, err)
	var base int64
	for _, e := range events {
		if e.HLCPhysicalMS > base {
			base = e.HLCPhysicalMS
		}
	}
	spoke := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	closeEvent := NewRemoteEvent(t, project, &claim.Issue.UID, "issue.closed", "worker", spoke, base+10, []byte(`{"reason":"done","closed_at":"2026-10-18T12:00:00Z"}`))
	restate := NewRemoteEvent(t, project, &claim.Issue.UID, "issue.updated", "worker", spoke, base+30, []byte(`{"status":"closed","closed_reason":"done","closed_at":"2026-10-18T12:00:00Z"}`))
	historical := NewRemoteEvent(t, project, &claim.Issue.UID, "issue.reopened", "worker", spoke, base+20, []byte(`{"reopened_at":"2026-10-18T12:00:00Z"}`))
	for index, e := range []db.RemoteEvent{closeEvent, restate, historical} {
		_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: project.ID, SpokeInstanceUID: spoke, BoundActor: "worker", Events: []db.FederationIngestEvent{{SourceEventID: int64(index + 1), Event: e}}})
		require.NoError(t, err, "ingest event %d", index)
	}
	mapping, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: publicationRemote(), Actor: "worker"})
	require.NoError(t, err)
	observed, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: claim.Binding.ID, Provider: "notion", StartedAt: claim.Guard.StartedAt}, mapping.ID)
	require.NoError(t, err)
	require.Equal(t, closeEvent.EventUID, observed.State.PendingEventUID, "late historical opposite event is not a fresh outbound intent")
	return nil
}

// Leaving two-way mode revokes pending writeback intent before a later mode
// switch or publication recovery can turn it into an outbound mapping event.
func checkIssuePublishModeChangeDiscardsIntent(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	publications, claim, attempt := publicationFixture(t, store, `{"status_sync":"two-way"}`)
	_, closed, _, err := store.CloseIssue(ctx, claim.Issue.ID, "done", "worker", "Closed during publication", nil)
	require.NoError(t, err)
	before, err := publications.PendingIssuePublication(ctx, claim.Guard.ProjectID)
	require.NoError(t, err)
	require.Equal(t, closed.UID, before.PendingEventUID)
	setMode := func(mode string) {
		_, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
			ProjectID: claim.Guard.ProjectID, Provider: claim.Binding.Provider,
			SourceKey: claim.Binding.SourceKey, RemoteID: claim.Binding.RemoteID,
			DisplayName: claim.Binding.DisplayName, IntervalSeconds: claim.Binding.IntervalSeconds,
			Config: []byte(`{"status_sync":"` + mode + `"}`),
		})
		require.NoError(t, err)
	}
	setMode("one-way")
	after, err := publications.PendingIssuePublication(ctx, claim.Guard.ProjectID)
	require.NoError(t, err)
	require.Empty(t, after.PendingEventUID, "one-way mode must revoke publication writeback intent")
	before.PendingEventUID = ""
	require.Equal(t, before, after, "mode change preserves the recovery identity")
	_, _, _, err = store.ReopenIssue(ctx, claim.Issue.ID, "worker")
	require.NoError(t, err)
	setMode("two-way")
	require.NoError(t, publications.ReleaseIssuePublication(ctx, claim.Guard))
	now := time.Now().UTC().Add(time.Second)
	recovery, err := publications.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: claim.Guard.ProjectID, IssueID: claim.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: true})
	require.NoError(t, err)
	require.Empty(t, recovery.Pending.PendingEventUID, "switching back must not resurrect old intent")
	mapping, _, err := publications.AttachIssuePublication(ctx, db.IssuePublicationAttach{
		Guard: recovery.Guard, AttemptUID: attempt.AttemptUID, Remote: publicationRemote(), Actor: "worker",
	})
	require.NoError(t, err)
	current, err := store.IssueByID(ctx, claim.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "open", current.Status)
	state, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{
		BindingID: claim.Binding.ID, Provider: "notion", StartedAt: recovery.Guard.StartedAt,
	}, mapping.ID)
	require.NoError(t, err)
	require.Empty(t, state.State.PendingEventUID)
	require.Nil(t, state.PendingEvent, "recovery must not queue the obsolete close for delivery")
	require.NoError(t, publications.ReleaseIssuePublication(ctx, recovery.Guard))
	return nil
}

// A connected spoke's move obeys the same publication recovery limits as a
// local move: the pending issue keeps its project and its recovery record.
func checkIssuePublishFederatedMove(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	source, target, issue, move := FederatedRehomeFixture(t, store, "publication")
	_, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: source.ID, Provider: "notion", SourceKey: "notion:example-source", RemoteID: "example-source", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	p := store.(db.IssuePublicationStore)
	now := time.Now().UTC().Truncate(time.Millisecond)
	claim, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: source.ID, IssueID: issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
	require.NoError(t, err)
	pending, err := p.BeginIssuePublication(ctx, claim.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
	require.NoError(t, err)

	_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: target.ID, SpokeInstanceUID: move.OriginInstanceUID, BoundActor: "worker", EventFeatures: db.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: move}}})
	pendingErr, ok := errors.AsType[*db.IssuePublicationPendingError](err)
	require.True(t, ok, "a pushed move of the pending issue must be refused: %v", err)
	require.NotNil(t, pendingErr)
	require.Equal(t, pending.AttemptUID, pendingErr.AttemptUID)
	got, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, source.ID, got.ProjectID, "the pending issue stays in its project")
	saved, err := p.PendingIssuePublication(ctx, source.ID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Equal(t, pending.AttemptUID, saved.AttemptUID)
	return nil
}

// A pending publication protects only its own issue: a connected spoke's edit
// to an unrelated issue in the same project still applies.
func checkIssuePublishUnrelatedFederatedEdit(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	f, err := CreateIssueFixture(ctx, store, "publication-hub", "Pending publication", "worker", nil)
	require.NoError(t, err)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.Project.ID, Title: "Unrelated", Author: "worker"})
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, f.Project.ID, "worker")
	require.NoError(t, err)
	_, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: "notion:example-source", RemoteID: "example-source", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	p := store.(db.IssuePublicationStore)
	now := time.Now().UTC().Truncate(time.Millisecond)
	claim, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
	require.NoError(t, err)
	pending, err := p.BeginIssuePublication(ctx, claim.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
	require.NoError(t, err)

	origin, err := uid.New()
	require.NoError(t, err)
	payload, err := json.Marshal(map[string]any{"uid": other.UID, "title": "Edited by a spoke"})
	require.NoError(t, err)
	edit := NewRemoteEvent(t, f.Project, &other.UID, "issue.updated", "worker", origin, time.Now().Add(time.Hour).UnixMilli(), jsontext.Value(payload))
	_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{ProjectID: f.Project.ID, SpokeInstanceUID: origin, BoundActor: "worker", EventFeatures: db.SupportedEventFeatures, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: edit}}})
	require.NoError(t, err, "an unrelated issue's edit must not wait for the pending publication")
	got, err := store.IssueByID(ctx, other.ID)
	require.NoError(t, err)
	require.Equal(t, "Edited by a spoke", got.Title)
	saved, err := p.PendingIssuePublication(ctx, f.Project.ID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Equal(t, pending.AttemptUID, saved.AttemptUID)
	return nil
}
