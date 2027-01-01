package federation

import (
	"encoding/json/jsontext"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestFederationInboxDesignationsStayLocalAcrossPeers(t *testing.T) {
	ctx := t.Context()
	h := newHubSpokeHarness(t, true)

	// Hub designates the shared project as its own local Inbox.
	_, err := h.hubDB.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{
		ProjectID: h.hubProject.ID, Actor: "hub-user",
	})
	require.NoError(t, err)
	_, _, err = h.hubDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: h.hubProject.ID, Title: "shared task", Author: "hub-user",
	})
	require.NoError(t, err)

	// Spoke A (read-only) keeps a separate personal Inbox.
	spokeAPersonal, err := h.spokeDB.CreateProject(ctx, "personal")
	require.NoError(t, err)
	_, err = h.spokeDB.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{
		ProjectID: spokeAPersonal.ID, Actor: "spoke-a",
	})
	require.NoError(t, err)
	_, _, err = h.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeAPersonal.ID, Title: "spoke-a personal task", Author: "spoke-a",
	})
	require.NoError(t, err)
	bindingA, err := h.spokeDB.FederationBindingByProject(ctx, h.spokeProject.ID)
	require.NoError(t, err)
	credsA := config.FederationCredential{
		HubURL: h.url, HubProjectID: h.hubProject.ID, Token: h.pullToken,
	}

	// Spoke B (push-enabled) designates the shared project as its own local Inbox.
	spokeBDB, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "spoke-b.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = spokeBDB.Close() })
	spokeBEnroll, err := h.hubDB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token: "spoke-b-push-token", SpokeInstanceUID: spokeBDB.InstanceUID(),
		ProjectID: &h.hubProject.ID, Capabilities: "pull,push", Actor: "spoke-b",
	})
	require.NoError(t, err)
	spokeBProject, err := spokeBDB.CreateProjectWithUID(ctx, "hub-project", h.hubProject.UID)
	require.NoError(t, err)
	bindingB, err := spokeBDB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spokeBProject.ID, Role: db.FederationRoleSpoke, HubURL: h.url,
		HubProjectID: h.hubProject.ID, HubProjectUID: h.hubProject.UID,
		ReplayHorizonEventID: bindingA.ReplayHorizonEventID,
		Enabled:              true, PushEnabled: true, Actor: "spoke-b",
	})
	require.NoError(t, err)
	credsB := config.FederationCredential{
		HubURL: h.url, HubProjectID: h.hubProject.ID, Token: spokeBEnroll.Token,
	}

	syncA := func() {
		t.Helper()
		b, err := h.spokeDB.FederationBindingByProject(ctx, h.spokeProject.ID)
		require.NoError(t, err)
		require.NoError(t, SyncFederationOnce(ctx, h.spokeDB, b, credsA))
	}
	syncB := func() {
		t.Helper()
		b, err := spokeBDB.FederationBindingByProject(ctx, spokeBProject.ID)
		require.NoError(t, err)
		require.NoError(t, SyncFederationOnce(ctx, spokeBDB, b, credsB))
	}
	_ = bindingB

	syncA()
	syncB()

	// Spoke B designates the shared project locally and also edits shared metadata.
	_, err = spokeBDB.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{
		ProjectID: spokeBProject.ID, Actor: "spoke-b",
	})
	require.NoError(t, err)
	_, err = spokeBDB.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: spokeBProject.ID, Actor: "spoke-b",
		Patch: map[string]jsontext.Value{"area": jsontext.Value(`"Team"`)},
	})
	require.NoError(t, err)

	// Push from Spoke B, pull onto Spoke A.
	syncB()
	syncA()

	// Verify shared metadata synced everywhere, while Inbox stayed daemon-local.
	hubProj, err := h.hubDB.ProjectByID(ctx, h.hubProject.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"area":"Team","role":"inbox"}`, string(hubProj.Metadata))

	spokeAShared, err := h.spokeDB.ProjectByID(ctx, h.spokeProject.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"area":"Team"}`, string(spokeAShared.Metadata))
	spokeAPersonalAfter, err := h.spokeDB.ProjectByID(ctx, spokeAPersonal.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"role":"inbox"}`, string(spokeAPersonalAfter.Metadata))

	// Spoke A's Inbox UI view must show only Spoke A's personal task, never the shared task.
	snapA, err := h.spokeDB.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "inbox"})
	require.NoError(t, err)
	require.Len(t, snapA.Issues, 1)
	require.Equal(t, "spoke-a personal task", snapA.Issues[0].Title)

	// Spoke B's Inbox UI view must show the shared task.
	snapB, err := spokeBDB.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "inbox"})
	require.NoError(t, err)
	require.Len(t, snapB.Issues, 1)
	require.Equal(t, "shared task", snapB.Issues[0].Title)

	// Spoke A (read-only) can switch its own local Inbox to the shared project.
	_, err = h.spokeDB.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{
		ProjectID: h.spokeProject.ID, Actor: "spoke-a",
	})
	require.NoError(t, err)
	snapA, err = h.spokeDB.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "inbox"})
	require.NoError(t, err)
	require.Len(t, snapA.Issues, 1)
	require.Equal(t, "shared task", snapA.Issues[0].Title)
}
