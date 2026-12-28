package tuiclient

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/testenv"
)

func TestClientCloseWithEvidenceSendsAuthenticatedCompletion(t *testing.T) {
	var got api.CloseActionRequestBody
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/projects/7/issues/abc4/actions/close", r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		respondJSON(t, w, MutationResp{Changed: true})
	})

	_, err := c.CloseWithEvidence(t.Context(), 7, "abc4", CloseInput{
		Actor:   "worker-a",
		Reason:  "superseded",
		Message: "Implemented the scoped worker flow and verified its behavior.",
		Evidence: []api.Evidence{{
			Type: api.EvidenceSupersededBy, IssueRef: "next1",
		}},
	})

	require.NoError(t, err)
	assert.Equal(t, "worker-a", got.Actor)
	assert.Equal(t, "superseded", got.Reason)
	assert.Equal(t, "tui", got.Source)
	assert.Equal(t, "Implemented the scoped worker flow and verified its behavior.", got.Message)
	require.Len(t, got.Evidence, 1)
	assert.Equal(t, api.EvidenceSupersededBy, got.Evidence[0].Type)
	assert.Equal(t, "next1", got.Evidence[0].IssueRef)
}

func TestGetInstanceRejectsPartialScopedCapabilities(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		respondJSON(t, w, InstanceInfo{Auth: AuthInfo{
			Kind:  "db_token",
			Scope: &api.TokenScopeOut{Kind: "issue_subtree", ProjectUID: "01PROJECT", RootIssueUID: "01ROOT"},
		}})
	})

	_, err := c.GetInstance(t.Context())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "incomplete issue-scoped capabilities")
}

func TestGetInstanceRejectsExpiredScopedCapabilities(t *testing.T) {
	expired := time.Now().UTC().Add(-time.Minute)
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		respondJSON(t, w, InstanceInfo{Auth: AuthInfo{
			Kind: "db_token",
			Scope: &api.TokenScopeOut{
				Kind: "issue_subtree", ProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4EX",
				RootIssueUID: "01HZNQ7VFPK1XGD8R5MABCD5YZ",
			},
			ExpiresAt: &expired, AllowedActions: []string{"issue.read"}, CloseRequiresEvidence: true,
		}})
	})

	_, err := c.GetInstance(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "incomplete issue-scoped capabilities")
}

func TestScopedTUIClientCompletesIssueWithEvidence(t *testing.T) {
	ctx := t.Context()
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	root, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Delegated work", Author: "coordinator",
	})
	require.NoError(t, err)
	expiresAt := time.Now().UTC().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{ //nolint:gosec // Deterministic test credential.
		PlaintextToken: "scoped-tui-token",
		Actor:          "worker-a",
		AdminActor:     db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)

	transport := env.HTTP.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		clone := r.Clone(r.Context())
		clone.Header.Set("Authorization", "Bearer scoped-tui-token")
		return transport.RoundTrip(clone)
	})}
	c := NewClient(env.URL, hc)

	instance, err := c.GetInstance(ctx)
	require.NoError(t, err)
	require.True(t, instance.Auth.CloseRequiresEvidence)
	_, err = c.CloseWithEvidence(ctx, project.ID, root.ShortID, CloseInput{
		Actor:   "worker-a",
		Message: "Implemented the delegated change and verified the complete behavior.",
		Evidence: []api.Evidence{{
			Type: api.EvidenceTest, Command: "go test ./internal/tui",
		}},
	})
	require.NoError(t, err)

	closed, err := env.DB.IssueByShortID(ctx, project.ID, root.ShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "closed", closed.Status)
}

const (
	reportAttachmentID = "01KATTACH0000000000000REPT"
	logAttachmentID    = "01KATTACH0000000000000LOGS"
)

func TestIssueDecodesAttachmentReferencesFromMetadata(t *testing.T) {
	raw := `{"short_id":"abc4","metadata":{
		"scheduled_on":"2026-11-20",
		"attachment.` + reportAttachmentID + `":{"name":"report.pdf","media_type":"application/pdf","size":2048,"docbank_version":"6f1c2e8a-2222-4222-8222-222222222222"},
		"attachment.01KBROKEN":{"name":"no-size.txt"},
		"other.key":{"name":"ignored"}}}`
	var issue Issue
	require.NoError(t, json.Unmarshal([]byte(raw), &issue))

	assert.Equal(t, "2026-11-20", issue.ScheduledOn())
	assert.Equal(t, []CloseAttachment{{ID: reportAttachmentID, Ref: metadata.Attachment{
		Name: "report.pdf", MediaType: "application/pdf", Size: 2048,
		DocbankVersion: uuid.MustParse("6f1c2e8a-2222-4222-8222-222222222222"),
	}}}, issue.Attachments())
}
