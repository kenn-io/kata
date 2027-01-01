package attachmentapi_test

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

func authAttachmentEnv(t *testing.T) (*testenv.Env, *docbanktest.Fake) {
	t.Helper()
	f := docbanktest.New(t)
	client := docbank.NewClient(f.Server.URL, func() (string, error) { return "test-key", nil })
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.Auth = config.AuthConfig{Token: "bootstrap-secret", RequireTokenIdentity: true}
		cfg.Docbank = client
		cfg.DocbankFolder = "/kata"
	})
	return env, f
}

func doBearerJSON(t *testing.T, env *testenv.Env, token, method, endpoint, body string, extraHeaders map[string]string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, env.URL+endpoint, reader)
	require.NoError(t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := env.HTTP.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

func doBearerUpload(t *testing.T, env *testenv.Env, token, endpoint, name, content string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, env.URL+endpoint+"?name="+name, strings.NewReader(content))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := env.HTTP.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

func TestIssueScopedTokenCannotLinkOrForgeDocbankAttachments(t *testing.T) {
	env, f := authAttachmentEnv(t)
	ctx := t.Context()

	openProj, err := env.DB.CreateProject(ctx, "open")
	require.NoError(t, err)
	hrProj, err := env.DB.CreateProject(ctx, "hr")
	require.NoError(t, err)

	openTask, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: openProj.ID, Title: "Open task", Author: "admin"})
	require.NoError(t, err)
	hrTask, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hrProj.ID, Title: "HR task", Author: "admin"})
	require.NoError(t, err)

	// Upload a file to the hidden project as an authorized user and seed an unattached private vault file.
	//nolint:gosec // G101: synthetic fixture token for isolated test.
	const adminToken = "admin-user-test-token"
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: adminToken, Actor: "admin", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	status, raw := doBearerUpload(t, env, adminToken,
		fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", hrProj.ID, hrTask.ShortID),
		"secret.txt", "hr secret")
	require.Equal(t, http.StatusOK, status, string(raw))
	var hrAttachment api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal(raw, &hrAttachment))

	privateVersion := uuid.MustParse(daemontest.LinkVersion)
	f.Seed("/private/b.txt", docbank.Node{ID: 99, Name: "b.txt", Kind: "file", CurrentVersionID: privateVersion}, map[uuid.UUID][]byte{
		privateVersion: []byte("private vault bytes"),
	})

	expires := time.Now().UTC().Add(time.Hour)
	//nolint:gosec // G101: synthetic fixture token for isolated test.
	const scopedToken = "scoped-worker-test-token"
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: scopedToken,
		Actor:          "worker",
		AdminActor:     db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind:         db.APITokenScopeIssueSubtree,
			ProjectUID:   openProj.UID,
			RootIssueUID: openTask.UID,
		},
		ExpiresAt: &expires,
	})
	require.NoError(t, err)

	beforeRequests := len(f.Requests())
	linkEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/links", openProj.ID, openTask.ShortID)
	for _, body := range []string{`{"node_id":99}`, `{"path":"/private/b.txt"}`} {
		code, respBody := doBearerJSON(t, env, scopedToken, http.MethodPost, linkEndpoint, body, nil)
		daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "scoped_operation_forbidden")
	}
	require.Len(t, f.Requests(), beforeRequests, "refused link must not contact Docbank")

	// Forging a raw attachment.* metadata entry via metadata patch or child creation is also refused.
	forgedMeta := fmt.Sprintf(`{"name":"secret.txt","media_type":"text/plain","size":9,"docbank_version":%q}`, hrAttachment.Attachment.DocbankVersion.String())
	metaEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/metadata", openProj.ID, openTask.ShortID)
	code, respBody := doBearerJSON(t, env, scopedToken, http.MethodPost, metaEndpoint, fmt.Sprintf(`{"patch":{"attachment.forged":%s}}`, forgedMeta), nil)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "scoped_operation_forbidden")

	createEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues", openProj.ID)
	code, respBody = doBearerJSON(t, env, scopedToken, http.MethodPost, createEndpoint,
		fmt.Sprintf(`{"title":"Child","links":[{"type":"parent","to_ref":%q}],"metadata":{"attachment.forged":%s}}`, openTask.ShortID, forgedMeta), nil)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "scoped_operation_forbidden")

	// Ordinary upload, content read, and unlink (null) still work for the scoped issue.
	uploadEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", openProj.ID, openTask.ShortID)
	code, respBody = doBearerUpload(t, env, scopedToken, uploadEndpoint, "work.txt", "worker output")
	require.Equal(t, http.StatusOK, code, string(respBody))
	var uploaded api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal(respBody, &uploaded))

	code, content := doBearerJSON(t, env, scopedToken, http.MethodGet, uploadEndpoint+"/"+uploaded.ID+"/content", "", nil)
	require.Equal(t, http.StatusOK, code, string(content))
	require.Equal(t, "worker output", string(content))

	code, respBody = doBearerJSON(t, env, scopedToken, http.MethodPost, metaEndpoint, fmt.Sprintf(`{"patch":{"attachment.%s":null}}`, uploaded.ID), nil)
	require.Equal(t, http.StatusOK, code, string(respBody))
	code, respBody = doBearerJSON(t, env, scopedToken, http.MethodGet, uploadEndpoint+"/"+uploaded.ID+"/content", "", nil)
	daemontest.AssertAPIError(t, code, respBody, http.StatusNotFound, "attachment_not_found")
}

func TestTeamRestrictedCallerCannotLinkOrForgeDocbankAttachments(t *testing.T) {
	env, f := authAttachmentEnv(t)
	ctx := t.Context()

	openProj, err := env.DB.CreateProject(ctx, "open")
	require.NoError(t, err)
	hrProj, err := env.DB.CreateProject(ctx, "hr")
	require.NoError(t, err)

	hrTeam, _, err := env.DB.CreateTeam(ctx, "hr-team", db.BootstrapActor)
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(ctx, hrTeam.UID, "bob", true, db.BootstrapActor)
	require.NoError(t, err)
	policy, err := env.DB.ProjectAccessPolicy(ctx, hrProj.UID)
	require.NoError(t, err)
	policy.Visibility = "teams"
	policy.TeamUIDs = []string{hrTeam.UID}
	_, _, err = env.DB.SetProjectAccessPolicy(ctx, policy, db.BootstrapActor)
	require.NoError(t, err)

	openTask, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: openProj.ID, Title: "Open task", Author: "admin"})
	require.NoError(t, err)

	privateVersion := uuid.MustParse(daemontest.LinkVersion)
	f.Seed("/private/b.txt", docbank.Node{ID: 99, Name: "b.txt", Kind: "file", CurrentVersionID: privateVersion}, map[uuid.UUID][]byte{
		privateVersion: []byte("private vault bytes"),
	})

	//nolint:gosec // G101: synthetic fixture tokens for isolated test.
	const aliceToken, bobToken = "alice-identity-token", "bob-identity-token"
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: aliceToken, Actor: "alice", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: bobToken, Actor: "bob", AdminActor: db.BootstrapActor})
	require.NoError(t, err)

	linkEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/links", openProj.ID, openTask.ShortID)
	metaEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/metadata", openProj.ID, openTask.ShortID)
	createEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues", openProj.ID)
	forgedMeta := fmt.Sprintf(`{"name":"b.txt","media_type":"text/plain","size":19,"docbank_version":%q}`, privateVersion.String())

	// Alice cannot see hr, so linking or forging raw attachment metadata is refused.
	for _, body := range []string{`{"node_id":99}`, `{"path":"/private/b.txt"}`} {
		code, respBody := doBearerJSON(t, env, aliceToken, http.MethodPost, linkEndpoint, body, nil)
		daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")
	}
	require.Empty(t, f.Requests(), "refused link must not contact Docbank")

	code, respBody := doBearerJSON(t, env, aliceToken, http.MethodPost, metaEndpoint, fmt.Sprintf(`{"patch":{"attachment.forged":%s}}`, forgedMeta), nil)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")

	code, respBody = doBearerJSON(t, env, aliceToken, http.MethodPost, createEndpoint,
		fmt.Sprintf(`{"title":"Forged","metadata":{"attachment.forged":%s}}`, forgedMeta), nil)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")

	// Alice can still upload, download, and unlink attachments on accessible projects.
	uploadEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", openProj.ID, openTask.ShortID)
	code, respBody = doBearerUpload(t, env, aliceToken, uploadEndpoint, "alice.txt", "alice upload")
	require.Equal(t, http.StatusOK, code, string(respBody))
	var aliceUploaded api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal(respBody, &aliceUploaded))

	code, content := doBearerJSON(t, env, aliceToken, http.MethodGet, uploadEndpoint+"/"+aliceUploaded.ID+"/content", "", nil)
	require.Equal(t, http.StatusOK, code, string(content))
	require.Equal(t, "alice upload", string(content))

	code, respBody = doBearerJSON(t, env, aliceToken, http.MethodPost, metaEndpoint, fmt.Sprintf(`{"patch":{"attachment.%s":null}}`, aliceUploaded.ID), nil)
	require.Equal(t, http.StatusOK, code, string(respBody))
	code, respBody = doBearerJSON(t, env, aliceToken, http.MethodGet, uploadEndpoint+"/"+aliceUploaded.ID+"/content", "", nil)
	daemontest.AssertAPIError(t, code, respBody, http.StatusNotFound, "attachment_not_found")

	// Bob sees every project on the daemon, so linking still works.
	code, respBody = doBearerJSON(t, env, bobToken, http.MethodPost, linkEndpoint, `{"node_id":99}`, nil)
	require.Equal(t, http.StatusOK, code, string(respBody))
	var linked api.AddAttachmentResponseBody
	require.NoError(t, json.Unmarshal(respBody, &linked))

	code, content = doBearerJSON(t, env, bobToken, http.MethodGet, uploadEndpoint+"/"+linked.ID+"/content", "", nil)
	require.Equal(t, http.StatusOK, code, string(content))
	require.Equal(t, "private vault bytes", string(content))
}

func TestProjectScopeHeaderCannotLinkOrForgeDocbankAttachments(t *testing.T) {
	env, f := authAttachmentEnv(t)
	ctx := t.Context()

	openProj, err := env.DB.CreateProject(ctx, "open")
	require.NoError(t, err)
	openTask, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: openProj.ID, Title: "Open task", Author: "admin"})
	require.NoError(t, err)
	privateVersion := uuid.MustParse(daemontest.LinkVersion)
	f.Seed("/private/b.txt", docbank.Node{ID: 99, Name: "b.txt", Kind: "file", CurrentVersionID: privateVersion}, map[uuid.UUID][]byte{
		privateVersion: []byte("private vault bytes"),
	})

	//nolint:gosec // G101: synthetic fixture token for isolated test.
	const operatorToken = "operator-scope-test-token"
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: operatorToken, Actor: "operator", AdminActor: db.BootstrapActor})
	require.NoError(t, err)

	scopeHeaders := map[string]string{daemontest.RequestProjectScopeHeader: fmt.Sprintf(`[%q]`, openProj.UID)}
	linkEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/links", openProj.ID, openTask.ShortID)
	code, respBody := doBearerJSON(t, env, operatorToken, http.MethodPost, linkEndpoint, `{"node_id":99}`, scopeHeaders)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")
	require.Empty(t, f.Requests(), "scoped header must refuse before contacting Docbank")

	metaEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/metadata", openProj.ID, openTask.ShortID)
	forgedMeta := fmt.Sprintf(`{"name":"b.txt","media_type":"text/plain","size":19,"docbank_version":%q}`, privateVersion.String())
	code, respBody = doBearerJSON(t, env, operatorToken, http.MethodPost, metaEndpoint, fmt.Sprintf(`{"patch":{"attachment.forged":%s}}`, forgedMeta), scopeHeaders)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")

	// Unlinking via null stays permitted under X-Kata-Project-Scope.
	code, respBody = doBearerJSON(t, env, operatorToken, http.MethodPost, metaEndpoint, `{"patch":{"attachment.missing":null}}`, scopeHeaders)
	require.Equal(t, http.StatusOK, code, string(respBody))
}

func TestAttachmentLinkRechecksAllProjectsVisibilityInTransaction(t *testing.T) {
	env, f := authAttachmentEnv(t)
	ctx := t.Context()

	openProj, err := env.DB.CreateProject(ctx, "open")
	require.NoError(t, err)
	hrProj, err := env.DB.CreateProject(ctx, "hr")
	require.NoError(t, err)
	hrTeam, _, err := env.DB.CreateTeam(ctx, "hr-team", db.BootstrapActor)
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(ctx, hrTeam.UID, "bob", true, db.BootstrapActor)
	require.NoError(t, err)
	policy, err := env.DB.ProjectAccessPolicy(ctx, hrProj.UID)
	require.NoError(t, err)
	policy.Visibility = "teams"
	policy.TeamUIDs = []string{hrTeam.UID}
	_, _, err = env.DB.SetProjectAccessPolicy(ctx, policy, db.BootstrapActor)
	require.NoError(t, err)

	openTask, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: openProj.ID, Title: "Open task", Author: "admin"})
	require.NoError(t, err)
	privateVersion := uuid.MustParse(daemontest.LinkVersion)
	f.Seed("/private/b.txt", docbank.Node{ID: 99, Name: "b.txt", Kind: "file", CurrentVersionID: privateVersion}, map[uuid.UUID][]byte{
		privateVersion: []byte("private vault bytes"),
	})

	//nolint:gosec // G101: synthetic fixture token for isolated test.
	const bobToken = "bob-race-token"
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: bobToken, Actor: "bob", AdminActor: db.BootstrapActor})
	require.NoError(t, err)

	lookupStarted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	f.BeforeResponse = func(method, path string) {
		if method == http.MethodGet && path == "/api/v1/nodes/99" {
			close(lookupStarted)
			<-release
		}
	}
	defer releaseOnce.Do(func() { close(release) })

	type result struct {
		status int
		body   []byte
		err    error
	}
	done := make(chan result, 1)
	linkEndpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments/links", openProj.ID, openTask.ShortID)
	go func() {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, env.URL+linkEndpoint, strings.NewReader(`{"node_id":99}`))
		if reqErr != nil {
			done <- result{err: reqErr}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bobToken)
		resp, doErr := env.HTTP.Do(req)
		if doErr != nil {
			done <- result{err: doErr}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, readErr := io.ReadAll(resp.Body)
		done <- result{status: resp.StatusCode, body: body, err: readErr}
	}()

	select {
	case <-lookupStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("link request did not reach Docbank lookup")
	}

	// Remove bob from hr-team while his Docbank lookup is in flight.
	_, err = env.DB.SetTeamMembership(ctx, hrTeam.UID, "bob", false, db.BootstrapActor)
	require.NoError(t, err)
	releaseOnce.Do(func() { close(release) })

	got := <-done
	require.NoError(t, got.err)
	require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, got.status, string(got.body))

	stored, err := env.DB.IssueByUID(ctx, openTask.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotContains(t, string(stored.Metadata), "attachment.", "revoked team member must not commit an attachment reference")
}

func TestFederatedDocbankLinkRefusesEnrollmentActorHiddenFromProject(t *testing.T) {
	env, f := authAttachmentEnv(t)
	ctx := t.Context()

	openProj, err := env.DB.CreateProject(ctx, "open")
	require.NoError(t, err)
	_, err = env.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: openProj.ID, Role: db.FederationRoleHub, HubProjectUID: openProj.UID, Enabled: true, PushEnabled: true,
	})
	require.NoError(t, err)
	publicKey, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, env.DB.PinRootAuthority(ctx, db.RootKeyPin{
		ProjectUID: openProj.UID, AuthorityUID: env.DB.InstanceUID(), KeyID: db.RootPublicKeyID(publicKey), PublicKey: publicKey,
	}))
	hrProj, err := env.DB.CreateProject(ctx, "hr")
	require.NoError(t, err)
	hrTeam, _, err := env.DB.CreateTeam(ctx, "hr-team", db.BootstrapActor)
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(ctx, hrTeam.UID, "bob", true, db.BootstrapActor)
	require.NoError(t, err)
	policy, err := env.DB.ProjectAccessPolicy(ctx, hrProj.UID)
	require.NoError(t, err)
	policy.Visibility = "teams"
	policy.TeamUIDs = []string{hrTeam.UID}
	_, _, err = env.DB.SetProjectAccessPolicy(ctx, policy, db.BootstrapActor)
	require.NoError(t, err)

	openTask, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: openProj.ID, Title: "Open task", Author: "admin"})
	require.NoError(t, err)

	secretVersion := uuid.MustParse(daemontest.LinkVersion)
	f.Seed("/kata/"+hrProj.UID+"/secret.txt", docbank.Node{ID: 77, Name: "secret.txt", Kind: "file", CurrentVersionID: secretVersion}, map[uuid.UUID][]byte{
		secretVersion: []byte("hr secret bytes"),
	})

	createRelayGrant := func(actor, parentSecret, relaySecret string) string {
		parent, _, err := env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
			PlaintextToken: parentSecret, Actor: actor, AdminActor: db.BootstrapActor,
		})
		require.NoError(t, err)
		spokeUID, err := uid.New()
		require.NoError(t, err)
		grant, err := env.DB.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
			ProjectID: openProj.ID, ParentTokenID: parent.ID, SpokeInstanceUID: spokeUID,
			ProtocolVersion: db.RelayProtocolVersion, Token: relaySecret,
		})
		require.NoError(t, err)
		return grant.Token
	}

	//nolint:gosec // G101: synthetic fixture credentials for isolated test.
	aliceRelayToken := createRelayGrant("alice", "alice-relay-parent-token", "alice-relay-transport-token")
	//nolint:gosec // G101: synthetic fixture credentials for isolated test.
	bobRelayToken := createRelayGrant("bob", "bob-relay-parent-token", "bob-relay-transport-token")

	endpoint := fmt.Sprintf("/api/v1/projects/%d/federation/docbank/issues/%s/links?project_uid=%s&origin=%s",
		openProj.ID, openTask.UID, openProj.UID, env.DB.InstanceUID())
	fedHeaders := map[string]string{db.EventFeaturesHeader: db.SupportedEventFeatures}

	// Alice cannot see hr, so her relay enrollment cannot link hub Docbank files.
	code, respBody := doBearerJSON(t, env, aliceRelayToken, http.MethodPost, endpoint, `{"node_id":77}`, fedHeaders)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")
	require.Empty(t, f.Requests(), "refused federated link must not contact Docbank")

	// A forwarded X-Kata-Project-Scope that hides a hub project is also refused,
	// even when the enrollment actor itself sees every project.
	narrowScopeHeaders := map[string]string{
		db.EventFeaturesHeader:               db.SupportedEventFeatures,
		daemontest.RequestProjectScopeHeader: fmt.Sprintf(`[%q]`, openProj.UID),
	}
	code, respBody = doBearerJSON(t, env, bobRelayToken, http.MethodPost, endpoint, `{"node_id":77}`, narrowScopeHeaders)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")
	require.Empty(t, f.Requests(), "narrow forwarded project scope must refuse before contacting Docbank")

	// A forwarded X-Kata-Project-Scope covering every hub project (as
	// AddClaimForwardProjectScope tags ordinary non-owner spoke callers) stays allowed.
	fullScopeHeaders := map[string]string{
		db.EventFeaturesHeader:               db.SupportedEventFeatures,
		daemontest.RequestProjectScopeHeader: fmt.Sprintf(`[%q,%q]`, openProj.UID, hrProj.UID),
	}
	code, respBody = doBearerJSON(t, env, bobRelayToken, http.MethodPost, endpoint, `{"node_id":77}`, fullScopeHeaders)
	require.Equal(t, http.StatusOK, code, string(respBody))

	// Bob sees every project without a narrowing header, so his relay enrollment can link files under the exposed folder.
	code, respBody = doBearerJSON(t, env, bobRelayToken, http.MethodPost, endpoint, `{"node_id":77}`, fedHeaders)
	require.Equal(t, http.StatusOK, code, string(respBody))

	// Concurrent revocation of Bob's hr-team membership during the Docbank lookup
	// must be caught before returning the descriptor.
	lookupStarted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	f.BeforeResponse = func(method, path string) {
		if method == http.MethodGet && path == "/api/v1/nodes/77" {
			close(lookupStarted)
			<-release
		}
	}
	defer releaseOnce.Do(func() { close(release) })

	type result struct {
		status int
		body   []byte
		err    error
	}
	done := make(chan result, 1)
	go func() {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, env.URL+endpoint, strings.NewReader(`{"node_id":77}`))
		if reqErr != nil {
			done <- result{err: reqErr}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bobRelayToken)
		req.Header.Set(db.EventFeaturesHeader, db.SupportedEventFeatures)
		resp, doErr := env.HTTP.Do(req)
		if doErr != nil {
			done <- result{err: doErr}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, readErr := io.ReadAll(resp.Body)
		done <- result{status: resp.StatusCode, body: body, err: readErr}
	}()

	select {
	case <-lookupStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("federated link request did not reach Docbank lookup")
	}

	_, err = env.DB.SetTeamMembership(ctx, hrTeam.UID, "bob", false, db.BootstrapActor)
	require.NoError(t, err)
	releaseOnce.Do(func() { close(release) })

	got := <-done
	require.NoError(t, got.err)
	daemontest.AssertAPIError(t, got.status, got.body, http.StatusForbidden, "docbank_link_forbidden")
}

func TestRestrictedCallerCannotForgeAttachmentViaRecurrence(t *testing.T) {
	env, _ := authAttachmentEnv(t)
	ctx := t.Context()

	openProj, err := env.DB.CreateProject(ctx, "open")
	require.NoError(t, err)
	hrProj, err := env.DB.CreateProject(ctx, "hr")
	require.NoError(t, err)

	hrTeam, _, err := env.DB.CreateTeam(ctx, "hr-team", db.BootstrapActor)
	require.NoError(t, err)
	_, err = env.DB.SetTeamMembership(ctx, hrTeam.UID, "bob", true, db.BootstrapActor)
	require.NoError(t, err)
	policy, err := env.DB.ProjectAccessPolicy(ctx, hrProj.UID)
	require.NoError(t, err)
	policy.Visibility = "teams"
	policy.TeamUIDs = []string{hrTeam.UID}
	_, _, err = env.DB.SetProjectAccessPolicy(ctx, policy, db.BootstrapActor)
	require.NoError(t, err)

	//nolint:gosec // G101: synthetic fixture tokens for isolated test.
	const aliceToken, bobToken = "alice-recurrence-token", "bob-recurrence-token"
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: aliceToken, Actor: "alice", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: bobToken, Actor: "bob", AdminActor: db.BootstrapActor})
	require.NoError(t, err)

	forgedAttachment := fmt.Sprintf(`{"attachment.forged":{"name":"secret.txt","media_type":"text/plain","size":9,"docbank_version":%q}}`, daemontest.LinkVersion)
	recurrencesEndpoint := fmt.Sprintf("/api/v1/projects/%d/recurrences", openProj.ID)

	createBody := func(meta string) string {
		return fmt.Sprintf(`{"rrule":"FREQ=DAILY","dtstart":"2026-01-01","timezone":"UTC","template":{"title":"Repeating","metadata":%s}}`, meta)
	}

	// Alice cannot create a recurrence carrying a non-null attachment.* template key.
	code, respBody := doBearerJSON(t, env, aliceToken, http.MethodPost, recurrencesEndpoint, createBody(forgedAttachment), nil)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")

	// Alice can still create a recurrence with ordinary metadata.
	code, respBody = doBearerJSON(t, env, aliceToken, http.MethodPost, recurrencesEndpoint, createBody(`{"work.tag":"daily"}`), nil)
	require.Equal(t, http.StatusCreated, code, string(respBody))
	var created struct {
		Recurrence struct {
			UID      string `json:"uid"`
			Revision int64  `json:"revision"`
		} `json:"recurrence"`
	}
	require.NoError(t, json.Unmarshal(respBody, &created))
	patchEndpoint := recurrencesEndpoint + "/" + created.Recurrence.UID
	ifMatch := map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, created.Recurrence.Revision)}

	// Alice cannot patch a recurrence template to add an attachment.* reference.
	code, respBody = doBearerJSON(t, env, aliceToken, http.MethodPatch, patchEndpoint,
		fmt.Sprintf(`{"template":{"metadata":%s}}`, forgedAttachment), ifMatch)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")

	// Bob narrowed by X-Kata-Project-Scope is also refused on create and patch.
	scopeHeaders := map[string]string{
		daemontest.RequestProjectScopeHeader: fmt.Sprintf(`[%q]`, openProj.UID),
	}
	code, respBody = doBearerJSON(t, env, bobToken, http.MethodPost, recurrencesEndpoint, createBody(forgedAttachment), scopeHeaders)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")

	scopePatchHeaders := map[string]string{
		"If-Match":                           fmt.Sprintf(`"rev-%d"`, created.Recurrence.Revision),
		daemontest.RequestProjectScopeHeader: fmt.Sprintf(`[%q]`, openProj.UID),
	}
	code, respBody = doBearerJSON(t, env, bobToken, http.MethodPatch, patchEndpoint,
		fmt.Sprintf(`{"template":{"metadata":%s}}`, forgedAttachment), scopePatchHeaders)
	daemontest.AssertAPIError(t, code, respBody, http.StatusForbidden, "docbank_link_forbidden")

	// Full-access Bob can create and patch recurrence templates with attachment.* metadata.
	code, respBody = doBearerJSON(t, env, bobToken, http.MethodPatch, patchEndpoint,
		fmt.Sprintf(`{"template":{"metadata":%s}}`, forgedAttachment), ifMatch)
	require.Equal(t, http.StatusOK, code, string(respBody))
}
