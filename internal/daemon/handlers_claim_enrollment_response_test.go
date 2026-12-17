package daemon_test

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
	katauid "go.kenn.io/kata/internal/uid"
)

// Distinctive private content seeded on the hub copy of a claimed issue. A
// claim-only enrollment response must never carry any of these strings.
const (
	enrollmentSecretTitle     = "CLASSIFIED-title-Ω-7f3k-q9"
	enrollmentSecretBody      = "CLASSIFIED-body-λ-2m8x-z5"
	enrollmentSecretMetaKey   = "vendor"
	enrollmentSecretMetaVal   = "CLASSIFIED-metadata-μ-6n2w-r8"
	enrollmentSecretAuthor    = "CLASSIFIED-author-θ-4p7s-t1"
	enrollmentSecretEditTitle = "CLASSIFIED-edited-title-ξ-8v4k-n2"
	enrollmentSecretEditBody  = "CLASSIFIED-edited-body-δ-3j9h-m6"
)

func enrollmentSecrets() []string {
	return []string{
		enrollmentSecretTitle, enrollmentSecretBody, enrollmentSecretMetaVal,
		enrollmentSecretAuthor, enrollmentSecretEditTitle, enrollmentSecretEditBody,
	}
}

func createPrivateEnrollmentIssue(
	t *testing.T,
	env *testenv.Env,
	projectID int64,
) db.Issue {
	t.Helper()
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID,
		Title:     enrollmentSecretTitle,
		Body:      enrollmentSecretBody,
		Author:    enrollmentSecretAuthor,
		Metadata: map[string]jsontext.Value{
			enrollmentSecretMetaKey: jsontext.Value(`"` + enrollmentSecretMetaVal + `"`),
		},
	})
	require.NoError(t, err)
	return issue
}

// enrollmentAssignmentSafeEventTypes lists the event types a claim-only
// enrollment response may carry: assignment lifecycle only, never content.
var enrollmentAssignmentSafeEventTypes = map[string]bool{
	"issue.assigned":           true,
	"issue.unassigned":         true,
	"issue.assignment_renewed": true,
	"issue.assignment_expired": true,
}

func createPrivateContentHubProject(t *testing.T, env *testenv.Env, name string) db.Project {
	t.Helper()
	project, err := env.DB.CreateProject(t.Context(), name)
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(t.Context(), project.ID, "tester")
	require.NoError(t, err)
	return project
}

func TestClaim_EnrollmentBearerResponseOmitsPrivateIssueContent(t *testing.T) {
	hub := testenv.New(t)
	hubProject := createPrivateContentHubProject(t, hub, "github.com/test/private-hub")
	issue := createPrivateEnrollmentIssue(t, hub, hubProject.ID)
	spokeUID, err := katauid.New()
	require.NoError(t, err)
	enrollment := createClaimEnrollment(t, hub, hubProject.ID, spokeUID, "claim")

	headers := map[string]string{"Authorization": "Bearer " + enrollment.Token}
	resp, raw := envDoRaw(t, hub, http.MethodPost,
		issuePathRef(hubProject.ID, issue.ShortID, "actions/claim"),
		map[string]any{"ttl_seconds": 300}, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)

	// A claim-only enrollment bearer is authorized to assign, not to read:
	// no private title/body/metadata/author may cross the boundary.
	for _, secret := range enrollmentSecrets() {
		assert.NotContainsf(t, string(raw), secret,
			"claim-only enrollment response leaked private content")
	}

	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
	require.NotNil(t, out.Issue.AssignmentExpiresOn)
	assert.Empty(t, out.Issue.Title)
	assert.Empty(t, out.Issue.Body)
	assert.Empty(t, out.Issue.Author)
	assert.Empty(t, out.Issue.Metadata)
	assert.Empty(t, out.ReplayEvents)
	require.Len(t, out.Events, 1)
	assert.Equal(t, "issue.assigned", out.Events[0].Type)
}

func TestClaim_EnrollmentRenewalReplayCarriesOnlyAssignmentEvents(t *testing.T) {
	hub := testenv.New(t)
	hubProject := createPrivateContentHubProject(t, hub, "github.com/test/private-renewal")
	issue := createPrivateEnrollmentIssue(t, hub, hubProject.ID)
	spokeUID, err := katauid.New()
	require.NoError(t, err)
	enrollment := createClaimEnrollment(t, hub, hubProject.ID, spokeUID, "claim")

	// An existing timed assignment turns the enrollment claim into a renewal,
	// which is the path that attaches assignment replay events.
	_, err = hub.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{
		IssueID: issue.ID, Actor: "tester", TTL: time.Hour,
	})
	require.NoError(t, err)
	// Private content edits land inside the renewal replay window so the raw
	// issue.created/issue.updated replay events would carry them if they ever
	// crossed the enrollment boundary.
	editedTitle := enrollmentSecretEditTitle
	editedBody := enrollmentSecretEditBody
	_, _, changed, err := hub.DB.EditIssue(t.Context(), db.EditIssueParams{
		IssueID: issue.ID, Title: &editedTitle, Body: &editedBody, Actor: "editor",
	})
	require.NoError(t, err)
	require.True(t, changed)

	headers := map[string]string{"Authorization": "Bearer " + enrollment.Token}
	resp, raw := envDoRaw(t, hub, http.MethodPost,
		issuePathRef(hubProject.ID, issue.ShortID, "actions/claim"),
		map[string]any{"ttl_seconds": 300}, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)

	for _, secret := range enrollmentSecrets() {
		assert.NotContainsf(t, string(raw), secret,
			"claim-only enrollment renewal replay leaked private content")
	}

	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
	require.NotNil(t, out.Issue.AssignmentExpiresOn)
	assert.Empty(t, out.Issue.Title)
	assert.Empty(t, out.Issue.Body)
	assert.Empty(t, out.Issue.Author)
	assert.Empty(t, out.Issue.Metadata)
	require.NotEmpty(t, out.ReplayEvents, "renewal must still repair assignment state")
	for _, event := range out.ReplayEvents {
		assert.Truef(t, enrollmentAssignmentSafeEventTypes[event.Type],
			"renewal replay carried non-assignment event %q", event.Type)
	}
	require.NotNil(t, out.Event)
	assert.Equal(t, "issue.assignment_renewed", out.Event.Type)
}

func TestClaim_TimedAssignmentForwardingSpokeRepairsWithoutIssueContent(t *testing.T) {
	hub, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL: hub.URL, HubProjectID: hubProject.ID, Token: token, Capabilities: "claim",
	}))

	// The hub copy carries private content that never reached the spoke: the
	// spoke must repair assignment state without the claim response carrying
	// any of it across. The content edit lands after the hub assignment so it
	// sits inside the renewal replay window a claim-only credential receives.
	_, err := hub.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{
		IssueID: issue.ID, Actor: "tester", TTL: time.Hour,
	})
	require.NoError(t, err)
	editedTitle := enrollmentSecretEditTitle
	editedBody := enrollmentSecretEditBody
	_, _, changed, err := hub.DB.EditIssue(t.Context(), db.EditIssueParams{
		IssueID: issue.ID, Title: &editedTitle, Body: &editedBody, Actor: "editor",
	})
	require.NoError(t, err)
	require.True(t, changed)
	_, err = hub.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
		IssueID: issue.ID,
		Actor:   "editor",
		Patch: map[string]jsontext.Value{
			enrollmentSecretMetaKey: jsontext.Value(`"` + enrollmentSecretMetaVal + `"`),
		},
	})
	require.NoError(t, err)

	// A refreshed baseline contains the assignment but must not hide the
	// earlier assignment event needed by a spoke that has not pulled it.
	_, refreshed, err := hub.DB.RefreshProjectFederationBaseline(t.Context(), hubProject.ID, "tester")
	require.NoError(t, err)
	require.True(t, refreshed)

	resp, raw := envDoRaw(t, spoke, http.MethodPost,
		issuePathRef(spokeProject.ID, issue.ShortID, "actions/claim"),
		map[string]any{"actor": "tester", "ttl_seconds": 300}, nil)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)

	for _, secret := range enrollmentSecrets() {
		assert.NotContainsf(t, string(raw), secret,
			"forwarded claim response leaked hub-private content to the spoke")
	}

	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
	require.NotNil(t, out.Issue.AssignmentExpiresOn)
	assert.Nil(t, out.ReplayEvents, "spoke responses never forward replay events")
	require.Len(t, out.Events, 1)
	assert.Truef(t, enrollmentAssignmentSafeEventTypes[out.Events[0].Type],
		"spoke response carried non-assignment event %q", out.Events[0].Type)

	// The spoke applied the assignment events and repaired its own replica.
	stored, err := spoke.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, stored.Owner)
	assert.Equal(t, "tester", *stored.Owner)
	authoritative, err := hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, authoritative.AssignmentExpiresOn, stored.AssignmentExpiresOn)
	assert.Equal(t, out.Issue.AssignmentExpiresOn, stored.AssignmentExpiresOn)
}

func TestClaim_TimedAssignmentClearsStatusRefreshFailure(t *testing.T) {
	hub, spoke, hubProject, spokeProject, issue, token := createClaimForwardingPair(t, "claim")
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL: hub.URL, HubProjectID: hubProject.ID, Token: token, Capabilities: "claim",
	}))
	for _, phase := range []string{"claim", "renewal"} {
		t.Run(phase, func(t *testing.T) {
			require.NoError(t, spoke.DB.MarkClaimStatusRefreshError(t.Context(), spokeProject.ID, issue.UID, 503, "temporary failure", time.Now().UTC()))
			before := getShowIssueClaimBody(t, spoke, spokeProject.ID, issue.ShortID)
			assert.Empty(t, before.TimedClaimActor)
			resp, raw := envDoRaw(t, spoke, http.MethodPost,
				issuePathRef(spokeProject.ID, issue.ShortID, "actions/claim"),
				map[string]any{"actor": "tester", "ttl_seconds": 300}, nil)
			require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
			after := getShowIssueClaimBody(t, spoke, spokeProject.ID, issue.ShortID)
			assert.Equal(t, "tester", after.TimedClaimActor)
		})
	}
}

func TestClaim_TimedAssignmentPullsUnseenMoveWithDestinationCredential(t *testing.T) {
	runTimedAssignmentPullsUnseenMove(t, false)
}

func TestClaim_TimedAssignmentResetPreservesUnpushedDestinationWork(t *testing.T) {
	runTimedAssignmentPullsUnseenMove(t, true)
}

func runTimedAssignmentPullsUnseenMove(t *testing.T, pendingDestinationWork bool) {
	ctx := t.Context()
	hub := testenv.New(t)
	source := createPrivateContentHubProject(t, hub, "example-source")
	target := createPrivateContentHubProject(t, hub, "example-target")
	if pendingDestinationWork {
		resetIssue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: target.ID, Title: "purged reset trigger", Author: "tester",
		})
		require.NoError(t, err)
		_, err = hub.DB.PurgeIssue(ctx, resetIssue.ID, "tester", nil)
		require.NoError(t, err)
		_, refreshed, err := hub.DB.RefreshProjectFederationBaseline(ctx, target.ID, "tester")
		require.NoError(t, err)
		require.True(t, refreshed)
	}
	// Keep real hub pagination and replay, with small pages so recovery does
	// not rebuild thousands of unrelated issues within the HTTP timeout.
	upstream, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	hubEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == fmt.Sprintf("/api/v1/projects/%d/federation/events", target.ID) {
			query := r.URL.Query()
			query.Set("limit", "2")
			r.URL.RawQuery = query.Encode()
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(hubEndpoint.Close)
	for i := range 3 {
		_, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: target.ID, Title: fmt.Sprintf("unrelated pending issue %d", i), Author: "tester",
		})
		require.NoError(t, err)
	}
	hubTargetBinding, err := hub.DB.FederationBindingByProject(ctx, target.ID)
	require.NoError(t, err)
	pendingTargetEvents, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: target.ID, AfterID: hubTargetBinding.ReplayHorizonEventID - 1, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, pendingTargetEvents, 4)
	issue := createPrivateEnrollmentIssue(t, hub, source.ID)
	var spokeStore db.Storage
	var pullCalls int
	var localTarget db.Project
	var firstPullCursor int64
	var pullErr error
	spoke := testenv.New(t, testenv.WithFederationPullOnce(func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential) error {
		pullCalls++
		if pendingDestinationWork {
			require.True(t, binding.PushEnabled, "claim recovery must preserve the durable destination push capability")
		}
		if pullErr = federation.SyncFederationPullOnlyOnce(ctx, spokeStore, binding, credential, config.DefaultFederationCredentialStore()); pullErr != nil {
			return pullErr
		}
		pulled, err := spokeStore.FederationBindingByProject(ctx, localTarget.ID)
		if err != nil {
			return err
		}
		if pullCalls == 1 {
			firstPullCursor = pulled.PullCursorEventID
		}
		return nil
	}))
	spokeStore = spoke.DB
	localSource, err := spoke.DB.CreateProjectWithUID(ctx, source.Name, source.UID)
	require.NoError(t, err)
	localTarget, err = spoke.DB.CreateProjectWithUID(ctx, target.Name, target.UID)
	require.NoError(t, err)
	for _, pair := range []struct {
		local       db.Project
		hub         db.Project
		pushEnabled bool
	}{{localSource, source, true}, {localTarget, target, pendingDestinationWork}} {
		_, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: pair.local.ID, Role: db.FederationRoleSpoke,
			HubURL: hubEndpoint.URL, HubProjectID: pair.hub.ID, HubProjectUID: pair.hub.UID,
			ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: pair.pushEnabled,
		})
		require.NoError(t, err)
	}
	var localPendingIssue db.Issue
	var pendingEvents []db.Event
	if pendingDestinationWork {
		localPendingIssue, _, err = spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: localTarget.ID, Title: "local destination work", Author: "local-worker",
		})
		require.NoError(t, err)
		binding, err := spoke.DB.FederationBindingByProject(ctx, localTarget.ID)
		require.NoError(t, err)
		require.True(t, binding.PushEnabled, "the destination spoke must retain its durable push capability")
		pendingEvents, err = spoke.DB.PendingFederationPushEvents(ctx, localTarget.ID, spoke.DB.InstanceUID(), binding.PushCursorEventID, 10)
		require.NoError(t, err)
		require.NotEmpty(t, pendingEvents)
	}
	created, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: source.ID, IssueUID: issue.UID, Types: []string{"issue.created"}, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, created, 1)
	inserted, err := spoke.DB.InsertRemoteEvent(ctx, localSource.ID, db.RemoteEvent{
		EventUID: created[0].UID, OriginInstanceUID: created[0].OriginInstanceUID,
		ProjectUID: created[0].ProjectUID, ProjectName: created[0].ProjectName,
		IssueUID: created[0].IssueUID, RelatedIssueUID: created[0].RelatedIssueUID,
		Type: created[0].Type, Actor: created[0].Actor,
		HLCPhysicalMS: created[0].HLCPhysicalMS, HLCCounter: created[0].HLCCounter,
		ContentHash: created[0].ContentHash, Payload: jsontext.Value(created[0].Payload),
		CreatedAt: created[0].CreatedAt,
	})
	require.NoError(t, err)
	require.True(t, inserted)
	require.NoError(t, spoke.DB.MaterializeFederatedProject(ctx, localSource.ID))
	localIssue, err := spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, localSource.ID, localIssue.ProjectID)

	claimEnrollment, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(), Capabilities: "claim", Actor: "tester",
	})
	require.NoError(t, err)
	pullEnrollment, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &target.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(localSource.UID, config.FederationCredential{
		HubURL: hubEndpoint.URL, HubProjectID: source.ID, Token: claimEnrollment.Token,
		Capabilities: "claim", Actor: "tester",
	}))
	require.NoError(t, config.WriteFederationCredential(localTarget.UID, config.FederationCredential{
		HubURL: hubEndpoint.URL, HubProjectID: target.ID, Token: pullEnrollment.Token,
		Capabilities: "pull", Actor: "tester",
	}))
	if pendingDestinationWork {
		localBinding, err := spoke.DB.FederationBindingByProject(ctx, localTarget.ID)
		require.NoError(t, err)
		pullClient, err := federation.NewClient(ctx, hubEndpoint.URL, pullEnrollment.Token, clientpkg.Opts{})
		require.NoError(t, err)
		page, err := pullClient.PollProjectEvents(ctx, target.ID, localBinding.PullCursorEventID, 1000)
		require.NoError(t, err)
		require.True(t, page.ResetRequired,
			"fixture must require a reset: hub replay horizon %d, spoke cursor %d", hubTargetBinding.ReplayHorizonEventID, localBinding.PullCursorEventID)
	}

	moved, err := hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID,
		IfMatchRev: issue.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	require.NotNil(t, moved.Event)
	require.Greater(t, moved.Event.ID, pendingTargetEvents[len(pendingTargetEvents)-1].ID,
		"the move must follow more events than the destination pull page can return")

	// The all-project claim-only credential can make the move destination's
	// assignment without seeing the issue snapshot in its response.
	resp, raw := envDoRaw(t, hub, http.MethodPost,
		issuePathRef(target.ID, issue.ShortID, "actions/claim"),
		map[string]any{"ttl_seconds": 300}, bearer(claimEnrollment.Token))
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	for _, secret := range enrollmentSecrets() {
		assert.NotContainsf(t, string(raw), secret, "claim-only response leaked project content")
	}
	var hubClaim api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &hubClaim))
	require.Equal(t, target.UID, hubClaim.Issue.ProjectUID)
	for _, event := range hubClaim.Events {
		assert.Truef(t, enrollmentAssignmentSafeEventTypes[event.Type],
			"claim-only response carried non-assignment event %q", event.Type)
	}

	// The spoke forwards from its stale source replica. It must use the
	// destination's separate pull-only credential to recover the move before
	// returning the now-current assignment state.
	resp, raw = envDoRaw(t, spoke, http.MethodPost,
		issuePathRef(localSource.ID, localIssue.ShortID, "actions/claim"),
		map[string]any{"actor": "tester", "ttl_seconds": 300}, nil)
	if pendingDestinationWork {
		require.Equalf(t, http.StatusBadGateway, resp.StatusCode, "body: %s", raw)
		require.ErrorIs(t, pullErr, db.ErrFederationResetBlockedByPendingPush)
		preserved, err := spoke.DB.IssueByUID(ctx, localPendingIssue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "local destination work", preserved.Title)
		binding, err := spoke.DB.FederationBindingByProject(ctx, localTarget.ID)
		require.NoError(t, err)
		pendingAfter, err := spoke.DB.PendingFederationPushEvents(ctx, localTarget.ID, spoke.DB.InstanceUID(), binding.PushCursorEventID, 10)
		require.NoError(t, err)
		require.Equal(t, pendingEvents, pendingAfter)
		staleIssue, err := spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, localSource.ID, staleIssue.ProjectID, "failed reset must leave the stale source projection intact")
		return
	}
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", raw)
	var spokeClaim api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &spokeClaim))
	require.Less(t, firstPullCursor, moved.Event.ID,
		"the first destination pull page must stop before the move event")
	current, err := spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, localTarget.ID, current.ProjectID)
	require.NotNil(t, current.Owner)
	assert.Equal(t, "tester", *current.Owner)
	assert.Equal(t, target.UID, spokeClaim.Issue.ProjectUID)
	require.GreaterOrEqual(t, pullCalls, 2,
		"destination recovery must continue across pages until it materializes the moved issue")
}
