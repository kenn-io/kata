package storetest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federation/federationtest"
)

type migrationCredentialStore struct {
	*federationtest.FakeCredentialStore
}

func (s *migrationCredentialStore) PendingRelayCredentialMetadata(_ context.Context, name string) (string, config.FederationCredentialMetadata, bool, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	var foundUID string
	var metadata config.FederationCredentialMetadata
	for projectUID, cred := range s.Credentials {
		if !cred.RelayEnrollmentPending || cred.SpokeProjectName != name {
			continue
		}
		if foundUID != "" {
			return "", config.FederationCredentialMetadata{}, false, config.ErrFederationCredentialConflict
		}
		foundUID = projectUID
		metadata = cred.Metadata()
	}
	return foundUID, metadata, foundUID != "", nil
}

func (s *migrationCredentialStore) ReplaceFederationCredential(_ context.Context, replacement config.FederationCredentialReplacement) error {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	current, ok := s.Credentials[replacement.ProjectUID]
	if !ok || !current.Equal(replacement.Expected) {
		return config.ErrFederationCredentialConflict
	}
	s.Credentials[replacement.ProjectUID] = replacement.Replacement
	return nil
}

type directSpokeMigrationNode struct {
	store       db.Storage
	http        *httptest.Server
	credentials *migrationCredentialStore
	ownerToken  string
}

func newDirectSpokeMigrationDevice(t *testing.T, backend, hubURL, hubInstanceUID, hubUserToken string) *directSpokeMigrationNode {
	t.Helper()
	store := federationtest.OpenRelayMatrixStore(t, backend, false)
	credentials := &migrationCredentialStore{FakeCredentialStore: federationtest.NewFakeCredentialStore()}
	//nolint:gosec // Synthetic test-only bearer token for loopback daemon auth.
	ownerToken := "device-owner-test-token"
	catalog := []config.CatalogDaemonConfig{{
		Name:          "hub",
		URL:           hubURL,
		InstanceUID:   hubInstanceUID,
		Token:         hubUserToken,
		AllowInsecure: true,
	}}
	server := daemon.NewServer(httpd.Config{
		DB:                    store,
		FederationCredentials: credentials,
		FederationCatalog:     catalog,
		Auth:                  config.AuthConfig{Token: ownerToken},
		FederationSyncOnce: func(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) error {
			return federation.SyncFederationOnce(ctx, store, binding, cred, credentials)
		},
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	endpoint := httptest.NewServer(server.Handler())
	t.Cleanup(endpoint.Close)
	return &directSpokeMigrationNode{
		store:       store,
		http:        endpoint,
		credentials: credentials,
		ownerToken:  ownerToken,
	}
}

func (n *directSpokeMigrationNode) joinDirectSpoke(t *testing.T, hub *federationtest.RelayMatrixNode, hubProject db.Project, localName string) db.Project {
	t.Helper()
	ctx := t.Context()
	grant, err := hub.Store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: n.store.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "claim,pull,push",
		Actor:            hub.Account,
	})
	require.NoError(t, err)
	cred := config.FederationCredential{
		HubURL:        hub.HTTP.URL,
		HubProjectID:  hubProject.ID,
		Token:         grant.Token,
		Capabilities:  grant.Enrollment.Capabilities,
		Actor:         grant.Enrollment.Actor,
		AllowInsecure: true,
	}
	meta, err := hub.Store.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)
	res, err := replica.EnsureFederationReplica(ctx, n.store, n.credentials, nil, replica.EnsureFederationReplicaParams{
		HubURL:               hub.HTTP.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ProjectName:          localName,
		ReplayHorizonEventID: meta.ReplayHorizonEventID,
		Credential:           cred,
		PushEnabled:          true,
	})
	require.NoError(t, err)
	n.syncProject(t, res.Project.ID)
	return res.Project
}

func (n *directSpokeMigrationNode) syncProject(t *testing.T, projectID int64) {
	t.Helper()
	ctx := t.Context()
	project, err := n.store.ProjectByID(ctx, projectID)
	require.NoError(t, err)
	binding, err := n.store.FederationBindingByProject(ctx, projectID)
	require.NoError(t, err)
	cred, found, err := n.credentials.FederationCredential(ctx, project.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, federation.SyncFederationOnce(ctx, n.store, binding, cred, n.credentials))
	quarantines, err := n.store.ActiveFederationQuarantinesByProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, quarantines, "sync for project %s must not quarantine", project.Name)
}

func (n *directSpokeMigrationNode) leaveDirectSpoke(t *testing.T, projectID int64) {
	t.Helper()
	ctx := t.Context()
	project, err := n.store.ProjectByID(ctx, projectID)
	require.NoError(t, err)
	_, err = n.store.LeaveFederationReplica(ctx, projectID)
	require.NoError(t, err)
	require.NoError(t, n.credentials.DeleteFederationCredential(ctx, project.UID))
}

func (n *directSpokeMigrationNode) bridgeConnect(t *testing.T, hubProject, localProject string, preflight bool) (int, []byte) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"hub_catalog":  "hub",
		"hub_project":  hubProject,
		"project_name": localProject,
		"actor":        "member",
		"preflight":    preflight,
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, n.http.URL+"/api/v1/federation/bridges", bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+n.ownerToken)
	resp, err := n.http.Client().Do(req)
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode, raw
}

// TestDirectSpokeWithCrossProjectLinksMigratesToBridgeConnect reproduces both
// migration routes from issue #1786 across SQLite and PostgreSQL daemons:
//   - Device 1 moves projects a and b one at a time in place (leave + bridge connect)
//     without losing issues, local history, or cross-project links.
//   - Device 2 purges a and connects fresh while b is still a direct spoke,
//     recovering issues Device 2 itself created as a direct spoke and pulling
//     subsequent edits and cross-project links without quarantine.
func TestDirectSpokeWithCrossProjectLinksMigratesToBridgeConnect(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			hub := federationtest.NewRelayMatrixNode(t, backend, "member")

			projA, err := hub.Store.CreateProject(ctx, "a")
			require.NoError(t, err)
			projB, err := hub.Store.CreateProject(ctx, "b")
			require.NoError(t, err)
			public := hub.Signer.PrivateKey.Public().(ed25519.PublicKey)
			for _, p := range []db.Project{projA, projB} {
				_, err = hub.Store.EnableProjectFederation(ctx, p.ID, "member")
				require.NoError(t, err)
				require.NoError(t, hub.Store.PinRootAuthority(ctx, db.RootKeyPin{
					ProjectUID: p.UID, AuthorityUID: hub.Store.InstanceUID(),
					KeyID: db.RootPublicKeyID(public), PublicKey: public,
				}))
			}

			rootCtx := feddb.WithRootAttribution(ctx, hub.Signer, "member")
			issueAX, _, err := hub.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: projA.ID, Title: "Hub A issue", Author: "member"})
			require.NoError(t, err)
			issueBY, _, err := hub.Store.CreateIssue(rootCtx, db.CreateIssueParams{ProjectID: projB.ID, Title: "Hub B issue", Author: "member"})
			require.NoError(t, err)
			_, _, err = hub.Store.CreateLinkAndEvent(
				rootCtx,
				db.CreateLinkParams{FromIssueID: issueAX.ID, ToIssueID: issueBY.ID, Type: "related", Author: "member"},
				db.LinkEventParams{
					EventType: "issue.linked", EventIssueID: issueAX.ID, Actor: "member",
					FromUID: issueAX.UID, ToUID: issueBY.UID, FromShortID: issueAX.ShortID, ToShortID: issueBY.ShortID,
				},
			)
			require.NoError(t, err)

			device1 := newDirectSpokeMigrationDevice(t, backend, hub.HTTP.URL, hub.Store.InstanceUID(), hub.UserToken)
			device2 := newDirectSpokeMigrationDevice(t, backend, hub.HTTP.URL, hub.Store.InstanceUID(), hub.UserToken)

			d1A := device1.joinDirectSpoke(t, hub, projA, "a")
			d1B := device1.joinDirectSpoke(t, hub, projB, "b")
			d2A := device2.joinDirectSpoke(t, hub, projA, "a")
			d2B := device2.joinDirectSpoke(t, hub, projB, "b")

			// Both devices write issues as direct spokes and push them to the hub.
			d1Issue, _, err := device1.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: d1A.ID, Title: "Device 1 direct issue", Author: "member"})
			require.NoError(t, err)
			device1.syncProject(t, d1A.ID)

			d2Issue, _, err := device2.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: d2A.ID, Title: "Device 2 direct issue", Author: "member"})
			require.NoError(t, err)
			device2.syncProject(t, d2A.ID)

			assertRelatedLink := func(store db.Storage, fromUID, toUID string) {
				t.Helper()
				issue, err := store.IssueByUID(ctx, fromUID, db.IncludeDeletedNo)
				require.NoError(t, err)
				links, err := store.LinksByIssue(ctx, issue.ID)
				require.NoError(t, err)
				require.Len(t, links, 1)
				require.Equal(t, "related", links[0].Type)
				require.ElementsMatch(t, []string{fromUID, toUID}, []string{links[0].FromIssueUID, links[0].ToIssueUID})
			}

			// Device 1 also sees the cross-project link before migrating.
			assertRelatedLink(device1.store, issueAX.UID, issueBY.UID)

			// Route 1 (Device 1): in-place conversion of a while b is still a direct spoke.
			device1.leaveDirectSpoke(t, d1A.ID)
			status, raw := device1.bridgeConnect(t, "a", "a", true)
			require.Equal(t, http.StatusOK, status, "preflight for in-place migration of a must succeed: %s", raw)
			status, raw = device1.bridgeConnect(t, "a", "a", false)
			require.Equal(t, http.StatusOK, status, "in-place bridge connect for a must succeed: %s", raw)

			device1.syncProject(t, d1A.ID)
			// Second sync verifies steady state (no reset loop).
			device1.syncProject(t, d1A.ID)

			// Device 1 kept its local issues and the cross-project link while b is still a direct spoke.
			_, err = device1.store.IssueByUID(ctx, d1Issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			_, err = device1.store.IssueByUID(ctx, d2Issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assertRelatedLink(device1.store, issueAX.UID, issueBY.UID)

			// A new write on Device 1 gets verified root attribution.
			d1Verified, _, err := device1.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: d1A.ID, Title: "Device 1 verified issue", Author: "member"})
			require.NoError(t, err)
			device1.syncProject(t, d1A.ID)
			verifiedRow, err := device1.store.IssueByUID(ctx, d1Verified.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, "verified", verifiedRow.Verification, "new writes after bridge connect must become verified")

			// Now Device 1 moves b in place as well.
			device1.leaveDirectSpoke(t, d1B.ID)
			status, raw = device1.bridgeConnect(t, "b", "b", false)
			require.Equal(t, http.StatusOK, status, "in-place bridge connect for b must succeed: %s", raw)
			device1.syncProject(t, d1B.ID)
			assertRelatedLink(device1.store, issueAX.UID, issueBY.UID)

			// Route 2 (Device 2): leave, remove, purge a, and connect fresh while b is still a direct spoke.
			device2.leaveDirectSpoke(t, d2A.ID)
			_, _, err = device2.store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: d2A.ID, Actor: "member", Force: true})
			require.NoError(t, err)
			_, err = device2.store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: d2A.ID, Actor: "member"})
			require.NoError(t, err)

			status, raw = device2.bridgeConnect(t, "a", "a", false)
			require.Equal(t, http.StatusOK, status, "fresh bridge connect for a must succeed: %s", raw)
			d2FreshA, err := device2.store.ProjectByName(ctx, "a")
			require.NoError(t, err)
			device2.syncProject(t, d2FreshA.ID)
			// Second sync activates epoch 2 and confirms steady state.
			device2.syncProject(t, d2FreshA.ID)

			// Device 2 recovered the issue it originally wrote as a direct spoke, AND kept the link to b.
			recoveredD2, err := device2.store.IssueByUID(ctx, d2Issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err, "fresh relay enrollment must recover issues previously authored by this daemon")
			require.Equal(t, "Device 2 direct issue", recoveredD2.Title)
			assertRelatedLink(device2.store, issueAX.UID, issueBY.UID)

			// Device 1 comments on Device 2's issue; Device 2 pulls the comment cleanly without quarantine.
			d1CopyOfD2, err := device1.store.IssueByUID(ctx, d2Issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			comment, _, err := device1.store.CreateComment(ctx, db.CreateCommentParams{
				IssueID: d1CopyOfD2.ID, Author: "member", Body: "comment from device 1 on device 2 issue",
			})
			require.NoError(t, err)
			device1.syncProject(t, d1A.ID)
			device2.syncProject(t, d2FreshA.ID)

			d2Comments, err := device2.store.CommentsByIssue(ctx, recoveredD2.ID)
			require.NoError(t, err)
			require.Len(t, d2Comments, 1)
			require.Equal(t, comment.UID, d2Comments[0].UID)

			// Finally Device 2 migrates b in place while a is already bridged.
			device2.leaveDirectSpoke(t, d2B.ID)
			status, raw = device2.bridgeConnect(t, "b", "b", false)
			require.Equal(t, http.StatusOK, status, "in-place bridge connect for b on device 2 must succeed: %s", raw)
			device2.syncProject(t, d2B.ID)
			assertRelatedLink(device2.store, issueAX.UID, issueBY.UID)
		})
	}
}
