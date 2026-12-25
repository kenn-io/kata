package federation

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
)

func TestFederationClientPollProjectEvents(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		assert.Equal(t, "/api/v1/projects/42/federation/events", r.URL.Path)
		assert.Equal(t, "1251852", r.URL.Query().Get("after_id"))
		assert.Equal(t, "2", r.URL.Query().Get("limit"))
		require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
			Events: []api.EventEnvelope{
				{EventID: 1251853, EventUID: "01HZNQ7VFPK1XGD8R5MABCD4EX", Type: "issue.snapshot"},
			},
			NextAfterID: 1251853,
		}))
	}))
	t.Cleanup(srv.Close)

	client, err := NewClient(t.Context(), srv.URL, "hub-token", clientpkg.Opts{})
	require.NoError(t, err)
	body, err := client.PollProjectEvents(t.Context(), 42, 1251852, 2)
	require.NoError(t, err)

	assert.Equal(t, "Bearer hub-token", gotAuth)
	require.Len(t, body.Events, 1)
	assert.Equal(t, int64(1251853), body.Events[0].EventID)
	assert.Equal(t, int64(1251853), body.NextAfterID)
}

func TestFederationClientSignsRelayBatchAbovePreviousBodyLimit(t *testing.T) {
	t.Setenv("TEST_RELAY_BATCH_SIGNING_KEY", strings.Repeat("k", 64))
	var receivedBodyBytes int64
	var receivedSignature bool
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedBodyBytes = r.ContentLength
		receivedSignature = r.Header.Get("Signature") != "" && r.Header.Get("Signature-Input") != ""
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/api/v1/projects/42/federation/relay:accept", r.URL.Path)
		_, _ = io.Copy(io.Discard, r.Body)
		require.NoError(t, json.NewEncoder(w).Encode(db.RelayAcceptance{
			Through: 1, Digest: strings.Repeat("a", 64),
		}))
	}))
	t.Cleanup(hub.Close)
	previousTransport := http.DefaultTransport
	http.DefaultTransport = hub.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	source := signingpolicy.Source{
		KeyID: "relay-batch-key", KeyEnv: "TEST_RELAY_BATCH_SIGNING_KEY", HubURL: hub.URL,
	}
	client, err := NewClient(t.Context(), hub.URL, "relay-enrollment-token", clientpkg.Opts{
		FederationSigning: &source,
	})
	require.NoError(t, err)
	// The feature preflight reads an authentic retained source event. Its
	// payload is base64-encoded once in the source and again in the envelope.
	issueUID := "01HZNQ7VFPK1XGD8R5MABCD4EG"
	payload, err := json.Marshal(map[string]any{"uid": issueUID, "short_id": "abcd", "title": "large fixture", "body": strings.Repeat("x", 37<<20), "status": "open", "metadata": map[string]any{}})
	require.NoError(t, err)
	event := db.RemoteEvent{EventUID: "01HZNQ7VFPK1XGD8R5MABCD4EF", OriginInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4ED", ProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4EB", ProjectName: "shared-project", IssueUID: &issueUID, Type: "issue.created", Actor: "member", HLCPhysicalMS: 1000, CreatedAt: time.Unix(1, 0).UTC(), Payload: payload}
	event.ContentHash, err = db.RemoteEventContentHash(event)
	require.NoError(t, err)
	body, err := feddb.EncodeRelaySourceEvent(event)
	require.NoError(t, err)
	require.LessOrEqual(t, len(body), db.MaxRelayEnvelopeBytes)
	envelope, err := feddb.SealRelayEnvelope(db.RelayEnvelope{
		Version: 1, BindingUID: "01HZNQ7VFPK1XGD8R5MABCD4EA",
		ProjectUID: event.ProjectUID, AuthorityUID: "01HZNQ7VFPK1XGD8R5MABCD4EC",
		SenderInstanceUID: event.OriginInstanceUID, ReceiverInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EE",
		Epoch: 1, Sequence: 1, Stream: db.RelayStreamEvent,
		Path: []string{event.OriginInstanceUID}, SourceUID: event.EventUID,
		SourceHash: event.ContentHash, Body: body,
	})
	require.NoError(t, err)
	_, err = client.AcceptRelayDeliveries(t.Context(), 42, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: []db.RelayEnvelope{envelope}})
	require.NoError(t, err)
	require.Greater(t, receivedBodyBytes, int64(64<<20), "base64 JSON metadata pushes this valid raw envelope over the previous request cap")
	require.LessOrEqual(t, receivedBodyBytes, int64(federationsigning.MaxBodyBytes))
	require.True(t, receivedSignature, "the oversized relay request still carries its exact-body signature")
}

func TestFederationClientIngestProjectEvents(t *testing.T) {
	var gotAuth string
	var gotBody api.FederationIngestEventsRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/projects/42/federation/events:ingest", r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
			Accepted:          1,
			Duplicates:        0,
			PushCursorEventID: 8,
		}))
	}))
	t.Cleanup(srv.Close)
	issueUID := "01HZNQ7VFPK1XGD8R5MABCD4EY"
	events := []api.FederationIngestEventEnvelope{{
		EventID:           8,
		EventUID:          "01HZNQ7VFPK1XGD8R5MABCD4EX",
		OriginInstanceUID: "01HZNQ7VFPK1XGD8R5MABCD4EA",
		ProjectUID:        "01HZNQ7VFPK1XGD8R5MABCD4EP",
		ProjectName:       "kata",
		IssueUID:          &issueUID,
		Type:              "issue.created",
		Actor:             "spoke",
		HLCPhysicalMS:     1,
		HLCCounter:        0,
		ContentHash:       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Payload:           jsontext.Value(`{"title":"pushed"}`),
	}}

	client, err := NewClient(t.Context(), srv.URL, "hub-token", clientpkg.Opts{})
	require.NoError(t, err)
	got, err := client.IngestProjectEventsWithOptions(t.Context(), 42, events, IngestProjectEventsOptions{
		AdoptionBaseline:           api.FederationAdoptionBaselineOpen,
		AdoptionBaselineEndEventID: 8,
	})
	require.NoError(t, err)

	assert.Equal(t, "Bearer hub-token", gotAuth)
	assert.Equal(t, 30, gotBody.SchemaVersion, "legacy event contents retain schema30 wire compatibility")
	assert.Equal(t, api.FederationAdoptionBaselineOpen, gotBody.AdoptionBaseline)
	assert.Equal(t, int64(8), gotBody.AdoptionBaselineEndEventID)
	require.Len(t, gotBody.Events, 1)
	assert.Equal(t, events[0].EventID, gotBody.Events[0].EventID)
	assert.Equal(t, events[0].EventUID, gotBody.Events[0].EventUID)
	assert.Equal(t, events[0].OriginInstanceUID, gotBody.Events[0].OriginInstanceUID)
	assert.Equal(t, events[0].ProjectUID, gotBody.Events[0].ProjectUID)
	assert.Equal(t, events[0].IssueUID, gotBody.Events[0].IssueUID)
	assert.Equal(t, events[0].Payload, gotBody.Events[0].Payload)
	assert.Equal(t, 1, got.Accepted)
	assert.Equal(t, 0, got.Duplicates)
	assert.Equal(t, int64(8), got.PushCursorEventID)
}

func TestFederationClientIngestProjectEventsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad batch", http.StatusConflict)
	}))
	t.Cleanup(srv.Close)

	client, err := NewClient(t.Context(), srv.URL, "hub-token", clientpkg.Opts{})
	require.NoError(t, err)
	_, err = client.IngestProjectEvents(t.Context(), 42, []api.FederationIngestEventEnvelope{{
		EventID: 1, Type: "issue.created",
	}})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "returned 409")
}

func TestFederationClientProjectFederation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/projects/42/federation/metadata", r.URL.Path)
		require.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
			ProjectID:              42,
			ProjectUID:             "01HZNQ7VFPK1XGD8R5MABCD4EX",
			ProjectName:            "kata",
			ReplayHorizonEventID:   9,
			BaselineThroughEventID: 11,
		}))
	}))
	t.Cleanup(srv.Close)

	client, err := NewClient(t.Context(), srv.URL, "", clientpkg.Opts{})
	require.NoError(t, err)
	body, err := client.ProjectFederation(t.Context(), 42)
	require.NoError(t, err)

	assert.Equal(t, int64(42), body.ProjectID)
	assert.Equal(t, "01HZNQ7VFPK1XGD8R5MABCD4EX", body.ProjectUID)
	assert.Equal(t, int64(9), body.ReplayHorizonEventID)
	assert.Equal(t, int64(11), body.BaselineThroughEventID)
}

func TestFederationClientPreservesConfiguredPathPrefix(t *testing.T) {
	var requestURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestURI = r.RequestURI
		require.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
			ProjectID:  42,
			ProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4EX",
		}))
	}))
	t.Cleanup(srv.Close)

	client, err := NewClient(
		t.Context(), srv.URL+"/proxy//segment/../mount", "hub-token", clientpkg.Opts{},
	)
	require.NoError(t, err)
	_, err = client.ProjectFederation(t.Context(), 42)
	require.NoError(t, err)

	assert.Equal(
		t,
		"/proxy//segment/../mount/api/v1/projects/42/federation/metadata",
		requestURI,
	)
}

func TestFederationClientPostJSONRejectsNonJSONResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 1))
	}))
	t.Cleanup(srv.Close)

	client, err := NewClient(t.Context(), srv.URL, "hub-token", clientpkg.Opts{})
	require.NoError(t, err)
	_, err = client.IngestProjectEvents(t.Context(), 42, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode hub")
}

func TestFederationClientIngestDeclaresCommentReplyWireVersion(t *testing.T) {
	const target = "01HZNQ7VFPK1XGD8R5MABCD4EZ"
	cases := []struct {
		name      string
		eventType string
		payload   string
		want      int
	}{
		{name: "plain comment", eventType: "issue.commented", payload: `{"comment_uid":"01HZNQ7VFPK1XGD8R5MABCD4EC","body":"note"}`, want: 30},
		{name: "reply comment", eventType: "issue.commented", payload: `{"comment_uid":"01HZNQ7VFPK1XGD8R5MABCD4EC","body":"note","reply_to_uid":"` + target + `","reply_kind":"reply"}`, want: 32},
		{name: "snapshot without replies", eventType: "issue.snapshot", payload: `{"title":"t","comments":[{"comment_uid":"01HZNQ7VFPK1XGD8R5MABCD4EC","body":"note"}]}`, want: 30},
		{name: "snapshot with reply", eventType: "issue.snapshot", payload: `{"title":"t","comments":[{"comment_uid":"01HZNQ7VFPK1XGD8R5MABCD4EC","body":"note","reply_to_uid":"` + target + `","reply_kind":"confirm"}]}`, want: 32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody api.FederationIngestEventsRequestBody
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
				require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{Accepted: 1, PushCursorEventID: 8}))
			}))
			t.Cleanup(srv.Close)
			issueUID := "01HZNQ7VFPK1XGD8R5MABCD4EY"
			client, err := NewClient(t.Context(), srv.URL, "hub-token", clientpkg.Opts{})
			require.NoError(t, err)
			_, err = client.IngestProjectEvents(t.Context(), 42, []api.FederationIngestEventEnvelope{{
				EventID: 8, EventUID: "01HZNQ7VFPK1XGD8R5MABCD4EX", IssueUID: &issueUID,
				Type: tc.eventType, Actor: "spoke", Payload: jsontext.Value(tc.payload),
			}})
			require.NoError(t, err)
			assert.Equal(t, tc.want, gotBody.SchemaVersion)
		})
	}
}

func TestLongNonEnglishHubErrorStaysReadable(t *testing.T) {
	// The body limit lands inside a character.
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, strings.Repeat("界", 2000))
	}))
	t.Cleanup(hub.Close)
	client, err := NewClient(t.Context(), hub.URL, "hub-token", clientpkg.Opts{})
	require.NoError(t, err)

	_, err = client.PollProjectEvents(t.Context(), 1, 0, 1)

	require.Error(t, err)
	assert.True(t, utf8.ValidString(err.Error()))
}
