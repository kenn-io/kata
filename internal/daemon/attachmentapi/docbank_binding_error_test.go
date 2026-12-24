package attachmentapi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/testenv"
)

type failingDocbankBindingStore struct {
	db.Storage
	injected atomic.Bool
}

func (s *failingDocbankBindingStore) FederationBindingByProject(ctx context.Context, projectID int64) (db.FederationBinding, error) {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".docbankUpstream") {
			s.injected.Store(true)
			return db.FederationBinding{}, errors.New("synthetic binding read failure")
		}
		if !more {
			break
		}
	}
	return s.Storage.FederationBindingByProject(ctx, projectID)
}

// A transient binding failure must never turn a federated root write into an
// unmarked legacy attachment or bypass its configured exposure subtree.
func TestDocbankUpstreamBindingLookupFailsClosed(t *testing.T) {
	for _, operation := range []string{"upload", "link"} {
		t.Run(operation, func(t *testing.T) {
			vault := docbanktest.New(t)
			var fault *failingDocbankBindingStore
			env := testenv.New(t, func(cfg *httpd.Config) {
				fault = &failingDocbankBindingStore{Storage: cfg.DB}
				cfg.DB = fault
				cfg.Docbank = docbank.NewClient(vault.Server.URL, func() (string, error) { return "test-key", nil })
				cfg.DocbankFolder = "/kata"
			})
			project, issue := daemontest.SeedProjectAndIssue(t, env)
			_, err := env.DB.EnableProjectFederation(t.Context(), project.ID, "operator")
			require.NoError(t, err)
			endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/attachments", project.ID, issue.UID)
			var status int
			var body []byte
			if operation == "upload" {
				status, body = daemontest.AttachmentUpload(t, env, endpoint, "file.pdf", strings.NewReader("fixture"))
			} else {
				version := uuid.MustParse(daemontest.LinkVersion)
				vault.Seed("/private/file.pdf", docbank.Node{ID: 42, Name: "file.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("fixture")})
				// The claim gate succeeds; the upstream binding lookup fails.
				status, body, err = postAttachmentLink(t, env, endpoint+"/links", `{"path":"/private/file.pdf","actor":"operator"}`)
				require.NoError(t, err)
			}
			require.True(t, fault.injected.Load(), "fixture must exercise the binding failure")
			require.Equal(t, http.StatusInternalServerError, status, string(body))
			stored, err := env.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.NotContains(t, stored.Metadata, "attachment.", "failed origin decision must not persist a reference")
		})
	}
}
