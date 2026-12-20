package dbtest

import (
	"encoding/json/v2"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Publication must preserve recoverability when an operator disables its binding
// and then tries to replace the project's identity or source authority.
func checkIssuePublishFederationAdoption(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	p, claim, pending := publicationFixture(t, store, `{}`)
	_, err := store.DisableIssueSyncBindingByID(ctx, claim.Binding.ID)
	require.NoError(t, err)
	for _, action := range []string{"adopt", "spoke"} {
		t.Run(action, func(t *testing.T) {
			if action == "adopt" {
				_, err = store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: claim.Guard.ProjectID, HubProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", HubProjectID: 42, HubURL: "https://daemon.example", Actor: "worker"})
			} else {
				_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: claim.Guard.ProjectID, Role: db.FederationRoleSpoke, HubProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", HubProjectID: 42, HubURL: "https://daemon.example", Enabled: true})
			}
			var blocked *db.IssuePublicationPendingError
			require.ErrorAs(t, err, &blocked)
			project, e := store.ProjectByID(ctx, claim.Guard.ProjectID)
			require.NoError(t, e)
			require.Equal(t, claim.Guard.ProjectUID, project.UID)
			saved, e := p.PendingIssuePublication(ctx, project.ID)
			require.NoError(t, e)
			require.NotNil(t, saved)
			require.Equal(t, pending.AttemptUID, saved.AttemptUID)
		})
	}
	return nil
}

// Content has a distinct revision from workflow edits. A real edit between the
// claim snapshot and preparation must prevent saving the obsolete request.
func checkIssuePublishPreflightContent(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	for _, field := range []string{"title", "body"} {
		f, err := createIssueFixture(ctx, store, "preflight-"+field, "Native", "worker", nil)
		require.NoError(t, err)
		_, err = store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: "notion:" + field, RemoteID: field, DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
		require.NoError(t, err)
		p := store.(db.IssuePublicationStore)
		now := time.Now().UTC().Truncate(time.Millisecond)
		claim, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
		require.NoError(t, err)
		edit := db.EditIssueParams{IssueID: f.Issue.ID, Actor: "worker"}
		if field == "title" {
			edit.Title = new("New title")
		} else {
			edit.Body = new("New body")
		}
		_, _, _, err = store.EditIssue(ctx, edit)
		require.NoError(t, err)
		current, err := store.IssueByID(ctx, f.Issue.ID)
		require.NoError(t, err)
		require.Equal(t, claim.Issue.Revision, current.Revision)
		require.NotEqual(t, claim.Issue.Title+claim.Issue.Body, current.Title+current.Body)
		_, err = p.BeginIssuePublication(ctx, claim.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
		require.ErrorIs(t, err, db.ErrImportValidation)
		saved, err := p.PendingIssuePublication(ctx, f.Project.ID)
		require.NoError(t, err)
		require.Nil(t, saved)
	}
	return nil
}

// A completion observed during recovery must still reach an observation-only
// provider's importer, unless an intervening two-way local intent owns the
// next delivery.
func checkIssuePublishTickTickRecoveryStatus(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	for _, scenario := range []string{"remote-close", "local-intent", "local-close"} {
		localIntent := scenario == "local-intent"
		f, err := createIssueFixture(ctx, store, "recovery-"+scenario, "Native", "worker", nil)
		require.NoError(t, err)
		config := `{"status_sync":"one-way"}`
		if localIntent {
			config = `{"status_sync":"two-way"}`
		}
		b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "ticktick", SourceKey: "ticktick:" + f.Project.UID, RemoteID: "example", DisplayName: "Example", Config: []byte(config), IntervalSeconds: 60})
		require.NoError(t, err)
		p := store.(db.IssuePublicationStore)
		now := time.Now().UTC().Truncate(time.Millisecond)
		claim, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "ticktick", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
		require.NoError(t, err)
		attempt, err := p.BeginIssuePublication(ctx, claim.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
		require.NoError(t, err)
		if localIntent || scenario == "local-close" {
			_, _, _, err = store.CloseIssue(ctx, f.Issue.ID, "done", "worker", "Completed locally", nil)
			require.NoError(t, err)
			if localIntent {
				_, _, _, err = store.ReopenIssue(ctx, f.Issue.ID, "worker")
				require.NoError(t, err)
			}
		}
		observed := now.Add(time.Minute)
		remote := db.IssuePublicationRemote{ExternalID: "task:remote", Status: "closed", RawStatus: new("2"), Version: observed, ObservationOnly: true}
		if scenario == "local-close" {
			remote.Status, remote.RawStatus = "open", new("0")
		}
		m, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: attempt.AttemptUID, Remote: remote, Actor: "worker"})
		require.NoError(t, err)
		guard := db.IssueSyncImportGuard{BindingID: b.ID, Provider: "ticktick", StartedAt: now}
		state, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, m.ID)
		require.NoError(t, err)
		if state.State.Observed == nil {
			require.Empty(t, state.State.ObservedEffectiveStatus)
		} else {
			require.Equal(t, remote.Status, state.State.ObservedEffectiveStatus)
		}
		if localIntent {
			require.NotEmpty(t, state.State.PendingEventUID)
			require.NotNil(t, state.State.Observed)
			continue
		}
		if scenario == "local-close" {
			require.NotNil(t, state.State.Observed)
			require.NotNil(t, state.State.Observed.Raw)
			require.Equal(t, "0", *state.State.Observed.Raw)
			require.Equal(t, observed, state.State.Observed.Version)
		}
		batch := db.ImportBatchParams{ProjectID: f.Project.ID, Source: b.SourceKey, Actor: "ticktick-sync", ImportStatusObservations: map[string]db.IssueStatusObservation{remote.ExternalID: {Raw: remote.RawStatus, Version: observed}}, Items: []db.ImportItem{{ExternalID: remote.ExternalID, Title: "Remote title", Body: "Remote body", Author: "worker", Status: remote.Status, CreatedAt: now.Add(-time.Hour), UpdatedAt: observed}}}
		if scenario == "local-close" {
			batch.Items[0].Title, batch.Items[0].Body = "Native", ""
		} else {
			batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = new("done"), &observed
		}
		_, _, err = store.ImportBatch(ctx, batch)
		require.NoError(t, err)
		current, err := store.IssueByID(ctx, f.Issue.ID)
		require.NoError(t, err)
		require.Equal(t, "closed", current.Status, "first import preserves the observed or later local close")
	}
	return nil
}

// A status-only first import records the source version it saw. Without one,
// a provider that stops tracking the object and later sees it again has no
// version to hold its unchanged content at, and would import it over a native
// edit.
func checkIssuePublishStatusOnlyImportRecordsSourceVersion(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	p, claim, pending := publicationFixture(t, store, `{}`)
	remote := publicationRemote()
	remote.ObservationOnly = true
	mapping, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
	require.NoError(t, err)
	require.Nil(t, mapping.SourceUpdatedAt)
	require.NoError(t, p.ReleaseIssuePublication(ctx, claim.Guard))
	edited, _, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: claim.Issue.ID, Title: new("Native edit"), Actor: "worker"})
	require.NoError(t, err)

	version := edited.UpdatedAt.UTC().Truncate(time.Millisecond).Add(-time.Millisecond)
	closedAt := edited.UpdatedAt.Add(time.Minute)
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{
		ProjectID: claim.Issue.ProjectID, Source: claim.Binding.SourceKey, Actor: "sync", ReconcileStatusForUnchanged: true,
		ImportStatusObservations: map[string]db.IssueStatusObservation{remote.ExternalID: {Raw: new("done"), Version: closedAt}},
		Items:                    []db.ImportItem{{ExternalID: remote.ExternalID, Title: "Native title", Author: "worker", Status: "closed", ClosedReason: new("done"), ClosedAt: &closedAt, CreatedAt: version, UpdatedAt: version}},
	})
	require.NoError(t, err)
	current, err := store.IssueByID(ctx, claim.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	require.Equal(t, "Native edit", current.Title, "a status-only import leaves the native text alone")
	mapping, err = store.ImportMappingBySource(ctx, claim.Issue.ProjectID, claim.Binding.SourceKey, "issue", remote.ExternalID)
	require.NoError(t, err)
	require.NotNil(t, mapping.SourceUpdatedAt)
	require.True(t, mapping.SourceUpdatedAt.Equal(version), "got %s", mapping.SourceUpdatedAt)
	return nil
}

// Incoming mappings must not consume an identity reserved for recovery.
func checkIssuePublishMoveDestination(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	p, claim, pending := publicationFixture(t, store, `{}`)
	remote := publicationRemote()
	require.NoError(t, p.RecordIssuePublicationCreated(ctx, claim.Guard, pending.AttemptUID, remote))
	source, err := createIssueFixture(ctx, store, "source-project", "Imported issue", "worker", nil)
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: source.Project.ID, Source: claim.Binding.SourceKey, ObjectType: "issue", ExternalID: remote.ExternalID, IssueID: &source.Issue.ID})
	require.NoError(t, err)
	for _, dry := range []bool{true, false} {
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: source.Issue.ID, FromProjectID: source.Project.ID, ToProjectID: claim.Guard.ProjectID, IfMatchRev: source.Issue.Revision, Actor: "worker", DryRun: dry})
		var blocked *db.IssuePublicationPendingError
		require.ErrorAs(t, err, &blocked)
	}
	current, err := store.IssueByID(ctx, source.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, source.Project.ID, current.ProjectID)
	mapping, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
	require.NoError(t, err)
	require.Equal(t, claim.Issue.ID, *mapping.IssueID)
	return nil
}

// A published issue whose first import has not consumed its published content
// revision cannot move away from the binding that holds it.
func checkIssuePublishMovePendingBaseline(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	p, claim, pending := publicationFixture(t, store, `{}`)
	target, err := store.CreateProject(ctx, "target-project")
	require.NoError(t, err)
	remote := publicationRemote()
	remote.ObservationOnly = true
	_, _, err = p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
	require.NoError(t, err)
	for _, dryRun := range []bool{true, false} {
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: claim.Issue.ID, FromProjectID: claim.Issue.ProjectID, ToProjectID: target.ID,
			IfMatchRev: claim.Issue.Revision, Actor: "worker", DryRun: dryRun,
		})
		require.ErrorIs(t, err, db.ErrImportValidation)
	}
	current, err := store.IssueByID(ctx, claim.Issue.ID)
	require.NoError(t, err)
	require.Equal(t, claim.Issue.ProjectID, current.ProjectID)
	return nil
}

func checkIssuePublishEditDuringCreate(t *testing.T, store db.Storage, _ Backend) error {
	ctx := t.Context()
	for _, observationOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("observation-only-%v", observationOnly), func(t *testing.T) {
			f, err := createIssueFixture(ctx, store, fmt.Sprintf("publication-fence-%v", observationOnly), "Native title", "worker", nil)
			require.NoError(t, err)
			binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: "notion", SourceKey: fmt.Sprintf("notion:fence-%v", observationOnly), RemoteID: "example", DisplayName: "Example", Config: []byte(`{}`), IntervalSeconds: 60})
			require.NoError(t, err)
			p := store.(db.IssuePublicationStore)
			now := time.Now().UTC().Truncate(time.Millisecond)
			claim, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: f.Project.ID, IssueID: f.Issue.ID, Provider: "notion", Now: now, StaleBefore: now.Add(-time.Hour), Recovery: false})
			require.NoError(t, err)
			pending, err := p.BeginIssuePublication(ctx, claim.Guard, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
			require.NoError(t, err)
			_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: f.Issue.ID, Actor: "worker", Title: new("Local edit"), Body: new("Local body")})
			require.NoError(t, err)
			remoteAt := now.Add(time.Minute)
			remote := db.IssuePublicationRemote{ExternalID: "page:remote", Status: "open", Version: remoteAt, ObservationOnly: observationOnly}
			if !observationOnly {
				remote.SourceUpdatedAt = &remoteAt
			}
			mapping, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: remote, Actor: "worker"})
			require.NoError(t, err)
			if observationOnly {
				require.Nil(t, mapping.SourceUpdatedAt, "an observation-only provider has no source clock to date")
				saved, err := store.IssueSyncBindingByID(ctx, binding.ID)
				require.NoError(t, err)
				var config struct {
					Checkpoint struct {
						Published map[string]int64 `json:"published_content_revisions"`
					} `json:"_provider_checkpoint"`
				}
				require.NoError(t, json.Unmarshal(saved.Config, &config))
				require.Equal(t, map[string]int64{"page:remote": claim.Issue.ContentRevision}, config.Checkpoint.Published, "the first import compares the revision that was sent, not the edited one")
				return
			}
			require.NotNil(t, mapping.SourceUpdatedAt)
			require.Equal(t, remoteAt.Add(time.Millisecond), *mapping.SourceUpdatedAt)
			batch := db.ImportBatchParams{ProjectID: f.Project.ID, Source: binding.SourceKey, Actor: "sync", Items: []db.ImportItem{{ExternalID: remote.ExternalID, Title: "Upstream edit", Body: "Upstream body", Author: "worker", Status: "open", CreatedAt: remoteAt, UpdatedAt: remoteAt}}}
			_, _, err = store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			issue, err := store.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			require.Equal(t, "Local edit", issue.Title)
			require.Equal(t, "Local body", issue.Body)
			batch.Items[0].UpdatedAt = remoteAt.Add(2 * time.Millisecond)
			_, _, err = store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			issue, err = store.IssueByID(ctx, f.Issue.ID)
			require.NoError(t, err)
			require.Equal(t, "Upstream edit", issue.Title)
			require.Equal(t, "Upstream body", issue.Body)
		})
	}
	t.Run("one-way-body-and-status", func(t *testing.T) {
		p, claim, pending := publicationFixture(t, store, `{}`)
		ctx := t.Context()
		_, _, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: claim.Issue.ID, Body: new("Edited locally during create"), Actor: "worker"})
		require.NoError(t, err)
		_, _, _, err = store.CloseIssue(ctx, claim.Issue.ID, "done", "worker", "Closed locally during create", nil)
		require.NoError(t, err)
		require.NoError(t, p.RecordIssuePublicationCreated(ctx, claim.Guard, pending.AttemptUID, publicationRemote()))
		m, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: claim.Guard, AttemptUID: pending.AttemptUID, Remote: publicationRemote(), Actor: "worker"})
		require.NoError(t, err)
		current, err := store.IssueByID(ctx, claim.Issue.ID)
		require.NoError(t, err)
		require.Equal(t, "Edited locally during create", current.Body)
		require.Equal(t, "closed", current.Status, "attachment does not apply a synthetic reopen")
		state, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, db.IssueSyncImportGuard{BindingID: claim.Binding.ID, Provider: "notion", StartedAt: claim.Guard.StartedAt, BindingUpdatedAt: &claim.Binding.UpdatedAt}, m.ID)
		require.NoError(t, err)
		require.Empty(t, state.State.PendingEventUID, "one-way mode does not acquire writeback authority")
	})
	return nil
}
