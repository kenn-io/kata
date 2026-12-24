package storetest

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/testenv"
)

type attachmentCloseRaceStore struct {
	db.Storage
	patch map[string]jsontext.Value
}

func (s *attachmentCloseRaceStore) CloseIssueGuarded(ctx context.Context, p db.CloseIssueParams) (db.Issue, []db.Event, bool, error) {
	if s.patch != nil {
		patch := s.patch
		s.patch = nil
		if _, err := s.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: p.IssueID, Actor: "operator", Patch: patch}); err != nil {
			return db.Issue{}, nil, false, err
		}
	}
	return s.Storage.CloseIssueGuarded(ctx, p)
}

func TestCloseAttachmentChecksCurrentTransactionMetadata(t *testing.T) {
	var race *attachmentCloseRaceStore
	env := testenv.New(t, func(cfg *httpd.Config) { race = &attachmentCloseRaceStore{Storage: cfg.DB}; cfg.DB = race })
	checkCloseAttachmentCurrentMetadata(t, env, env.DB, race)
}
func TestCloseAttachmentChecksCurrentPostgresTransactionMetadata(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	dsn, cleanup := pgstoretest.NewDatabase(t, t.Context())
	t.Cleanup(cleanup)
	store, err := pgstore.Open(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	race := &attachmentCloseRaceStore{Storage: store}
	d := daemon.NewServer(httpd.Config{DB: race, StartedAt: time.Now().UTC(), Broadcaster: httpd.NewEventBroadcaster()})
	t.Cleanup(func() { _ = d.Close() })
	server := httptest.NewServer(d.Handler())
	t.Cleanup(server.Close)
	checkCloseAttachmentCurrentMetadata(t, &testenv.Env{URL: server.URL, HTTP: server.Client()}, store, race)
}
func checkCloseAttachmentCurrentMetadata(t *testing.T, env *testenv.Env, store db.Storage, race *attachmentCloseRaceStore) {
	t.Helper()
	p, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	for _, removed := range []bool{true, false} {
		t.Run(fmt.Sprint(removed), func(t *testing.T) {
			iss, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Deliver report", Author: "operator"})
			require.NoError(t, err)
			encoded, err := json.Marshal(daemontest.CloseAttachmentEntry())
			require.NoError(t, err)
			key := metadata.AttachmentPrefix + daemontest.CloseAttachmentID
			_, err = store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: iss.ID, Actor: "operator", Patch: map[string]jsontext.Value{key: encoded}})
			require.NoError(t, err)
			next := daemontest.CloseAttachmentEntry()
			next.Name = "new-report.pdf"
			next.DocbankVersion = uuid.MustParse("6f1c2e8a-3333-4333-8333-333333333333")
			replacement, err := json.Marshal(next)
			require.NoError(t, err)
			if removed {
				replacement = nil
			}
			race.patch = map[string]jsontext.Value{key: replacement}
			input := map[string]any{"actor": "operator", "reason": "done", "message": daemontest.AttachmentCloseTestMessage, "evidence": []any{map[string]any{"type": "attachment", "attachment_id": daemontest.CloseAttachmentID}}}
			resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", p.ID, iss.ShortID), input, nil)
			if removed {
				daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")
				stored, err := store.IssueByID(t.Context(), iss.ID)
				require.NoError(t, err)
				require.Equal(t, "open", stored.Status)
			} else {
				require.Equal(t, 200, resp.StatusCode, string(raw))
				result := api.MutationResponse{}.Body
				require.NoError(t, json.Unmarshal(raw, &result))
				var payload struct {
					Evidence []db.Evidence `json:"evidence"`
				}
				require.NoError(t, json.Unmarshal([]byte(result.Event.Payload), &payload))
				require.Equal(t, &next, payload.Evidence[0].Attachment)
			}
		})
	}
}
