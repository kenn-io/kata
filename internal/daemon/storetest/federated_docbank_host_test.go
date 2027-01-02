package storetest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/testfix"
)

type sameDBDocbankHost struct {
	backend         string
	hostDB          *sql.DB
	store           db.Storage
	mu              sync.Mutex
	onOtherAuth     func(context.Context, int)
	otherAuthCount  int
	inTxCalls       atomic.Int32
	inTx            atomic.Bool
	blockInTxCalled bool
}

func (h *sameDBDocbankHost) AuthorizeFederation(ctx context.Context, req httpd.HostFederationAccessRequest) (httpd.HostFederationAccessDecision, error) {
	if h.inTx.Load() {
		h.inTxCalls.Add(1)
		if h.blockInTxCalled {
			return httpd.HostFederationAccessDecision{}, fmt.Errorf("AuthorizeFederation called while transaction is open for %s", req.Project.UID)
		}
	}
	// Prove no Kata write transaction or project-access lock is held on the same
	// database while AuthorizeFederation executes:
	// - On SQLite, writing with busy_timeout=0 fails immediately with SQLITE_BUSY
	//   if a Kata write transaction is open.
	// - On PostgreSQL, FOR UPDATE NOWAIT on kata.meta(project_access_revision)
	//   fails immediately with 55P03 if lockProjectAccess (FOR SHARE) is held.
	tx, err := h.hostDB.BeginTx(ctx, nil)
	if err != nil {
		return httpd.HostFederationAccessDecision{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if h.backend == "postgres" {
		var rev string
		if err := tx.QueryRowContext(ctx, `SELECT value FROM kata.meta WHERE key='project_access_revision' FOR UPDATE NOWAIT`).Scan(&rev); err != nil {
			return httpd.HostFederationAccessDecision{}, fmt.Errorf("project access lock held during AuthorizeFederation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO kata.host_docbank_approvals (project_uid, stage) VALUES ($1, $2)`, req.Project.UID, "authorize"); err != nil {
			return httpd.HostFederationAccessDecision{}, err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `INSERT INTO host_docbank_approvals (project_uid, stage) VALUES (?, ?)`, req.Project.UID, "authorize"); err != nil {
			return httpd.HostFederationAccessDecision{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return httpd.HostFederationAccessDecision{}, err
	}

	if req.Project.UID != req.EnrollmentProjectUID {
		h.mu.Lock()
		h.otherAuthCount++
		count := h.otherAuthCount
		hook := h.onOtherAuth
		h.mu.Unlock()
		if hook != nil {
			hook(ctx, count)
		}
	}

	projectUID := req.Project.UID
	return httpd.HostFederationAccessDecision{
		TransactionFence: func(fenceCtx context.Context, kataTx db.Transaction) error {
			h.inTx.Store(true)
			defer h.inTx.Store(false)
			if h.backend == "postgres" {
				_, err := kataTx.ExecContext(fenceCtx, `INSERT INTO kata.host_docbank_approvals (project_uid, stage) VALUES ($1, $2)`, projectUID, "fence")
				return err
			}
			_, err := kataTx.ExecContext(fenceCtx, `INSERT INTO host_docbank_approvals (project_uid, stage) VALUES (?, ?)`, projectUID, "fence")
			return err
		},
	}, nil
}

func TestFederatedDocbankLinkHostApprovalsRunOutsideTransaction(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var (
				store  db.Storage
				hostDB *sql.DB
			)
			if backend == "sqlite" {
				dbPath := filepath.Join(t.TempDir(), "kata.db")
				s, err := testfix.OpenSQLite(ctx, dbPath)
				require.NoError(t, err)
				store = s
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				// busy_timeout=0 makes any overlap with an open Kata write
				// transaction fail immediately instead of waiting.
				hostDB, err = sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(0)")
				require.NoError(t, err)
				hostDB.SetMaxOpenConns(1)
				t.Cleanup(func() { require.NoError(t, hostDB.Close()) })
			} else {
				dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
				t.Cleanup(cleanup)
				s, err := pgstore.Open(ctx, dsn)
				require.NoError(t, err)
				store = s
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				hostDB, err = sql.Open("pgx", dsn)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, hostDB.Close()) })
			}

			createApprovalsTable := `CREATE TABLE host_docbank_approvals (project_uid TEXT NOT NULL, stage TEXT NOT NULL)`
			if backend == "postgres" {
				createApprovalsTable = `CREATE TABLE kata.host_docbank_approvals (project_uid TEXT NOT NULL, stage TEXT NOT NULL)`
			}
			_, err := hostDB.ExecContext(ctx, createApprovalsTable)
			require.NoError(t, err)

			vault := docbanktest.New(t)
			version := uuid.MustParse(daemontest.LinkVersion)
			vault.Seed("/kata/file.pdf", docbank.Node{ID: 42, Name: "file.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("fixture")})

			host := &sameDBDocbankHost{
				backend:         backend,
				hostDB:          hostDB,
				store:           store,
				blockInTxCalled: true,
			}
			server := daemon.NewServer(httpd.Config{
				DB:                   store,
				Docbank:              docbank.NewClient(vault.Server.URL, func() (string, error) { return "test-key", nil }),
				DocbankFolder:        "/kata",
				HostFederationAccess: host,
				Auth:                 config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true},
			})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			endpoint := httptest.NewServer(server.Handler())
			t.Cleanup(endpoint.Close)

			openProj, err := store.CreateProject(ctx, "open-host-tx")
			require.NoError(t, err)
			otherProj, err := store.CreateProject(ctx, "other-host-tx")
			require.NoError(t, err)
			archivedProj, err := store.CreateProject(ctx, "archived-host-tx")
			require.NoError(t, err)
			_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: archivedProj.ID, Actor: "operator", Force: true})
			require.NoError(t, err)

			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: openProj.ID, Title: "link target", Author: "operator",
			})
			require.NoError(t, err)
			_, err = store.EnableProjectFederation(ctx, openProj.ID, "operator")
			require.NoError(t, err)
			//nolint:gosec // G101: synthetic fixture credential for isolated test.
			grant, err := store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				ProjectID: &openProj.ID, SpokeInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
				Token: "host-same-db-token", Capabilities: "pull,push", Actor: "operator",
			})
			require.NoError(t, err)

			query := url.Values{"project_uid": {openProj.UID}, "origin": {store.InstanceUID()}}
			linkURL := fmt.Sprintf("%s/api/v1/projects/%d/federation/docbank/issues/%s/links?%s",
				endpoint.URL, openProj.ID, issue.UID, query.Encode())

			doLink := func() (int, []byte) {
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, linkURL, strings.NewReader(`{"path":"/kata/file.pdf"}`))
				require.NoError(t, reqErr)
				req.Header.Set("Authorization", "Bearer "+grant.Token)
				req.Header.Set("Content-Type", "application/json")
				resp, doErr := endpoint.Client().Do(req)
				require.NoError(t, doErr)
				defer func() { _ = resp.Body.Close() }()
				raw, readErr := io.ReadAll(resp.Body)
				require.NoError(t, readErr)
				return resp.StatusCode, raw
			}

			// 1. Legitimate link with host writing to the same DB succeeds on both
			// SQLite and PostgreSQL, with every project authorized outside tx and
			// fenced inside tx.
			status, raw := doLink()
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Zero(t, host.inTxCalls.Load(), "AuthorizeFederation must never run while a transaction is open")

			for _, uid := range []string{openProj.UID, otherProj.UID, archivedProj.UID} {
				for _, stage := range []string{"authorize", "fence"} {
					var count int
					q := `SELECT count(*) FROM host_docbank_approvals WHERE project_uid = ? AND stage = ?`
					if backend == "postgres" {
						q = `SELECT count(*) FROM kata.host_docbank_approvals WHERE project_uid = $1 AND stage = $2`
					}
					require.NoError(t, hostDB.QueryRowContext(ctx, q, uid, stage).Scan(&count))
					require.GreaterOrEqual(t, count, 1, "expected %s record for project %s", stage, uid)
				}
			}

			// 2. If a new project is created after the post-I/O host approvals
			// finish and before the final transaction commits, the transaction
			// fence returns a retryable 409 without calling AuthorizeFederation
			// inside the tx.
			host.mu.Lock()
			host.otherAuthCount = 0
			// Two other projects (otherProj, archivedProj) are checked pre-IO
			// (calls 1..2) and post-IO (calls 3..4). Inject a new project on the
			// last post-IO approval (call 4), right before the final tx opens.
			var injected atomic.Bool
			host.onOtherAuth = func(authCtx context.Context, call int) {
				if call == 4 && injected.CompareAndSwap(false, true) {
					_, createErr := store.CreateProject(authCtx, "raced-after-approvals")
					require.NoError(t, createErr)
				}
			}
			host.mu.Unlock()

			status, raw = doLink()
			daemontest.AssertAPIError(t, status, raw, http.StatusConflict, "docbank_link_projects_changed")
			require.True(t, injected.Load(), "expected raced project creation right before final tx")
			require.Zero(t, host.inTxCalls.Load(), "AuthorizeFederation must not run inside the final tx on project drift")
			host.mu.Lock()
			require.Equal(t, 4, host.otherAuthCount, "final tx must reject project drift without re-calling AuthorizeFederation")
			host.mu.Unlock()

			// 3. If another approved project is renamed after post-I/O host
			// approvals finish and before the final transaction commits, the
			// fence returns a retryable 409 without calling AuthorizeFederation
			// inside the tx. (There are now 3 other projects: 6 calls total.)
			host.mu.Lock()
			host.otherAuthCount = 0
			var renamed atomic.Bool
			host.onOtherAuth = func(authCtx context.Context, call int) {
				if call == 6 && renamed.CompareAndSwap(false, true) {
					_, renameErr := store.RenameProject(authCtx, otherProj.ID, "other-host-tx-renamed")
					require.NoError(t, renameErr)
				}
			}
			host.mu.Unlock()

			status, raw = doLink()
			daemontest.AssertAPIError(t, status, raw, http.StatusConflict, "docbank_link_projects_changed")
			require.True(t, renamed.Load(), "expected raced project rename right before final tx")
			require.Zero(t, host.inTxCalls.Load(), "AuthorizeFederation must not run inside the final tx on project rename")
			host.mu.Lock()
			require.Equal(t, 6, host.otherAuthCount, "final tx must reject project rename without re-calling AuthorizeFederation")
			host.mu.Unlock()

			// 4. If the target project itself is renamed while other projects are
			// being approved, the lock check also rejects with a retryable 409
			// instead of returning a descriptor, and a retry succeeds.
			host.mu.Lock()
			host.otherAuthCount = 0
			var targetRenamed atomic.Bool
			host.onOtherAuth = func(authCtx context.Context, call int) {
				if call == 6 && targetRenamed.CompareAndSwap(false, true) {
					_, renameErr := store.RenameProject(authCtx, openProj.ID, "open-host-tx-renamed")
					require.NoError(t, renameErr)
				}
			}
			host.mu.Unlock()

			status, raw = doLink()
			daemontest.AssertAPIError(t, status, raw, http.StatusConflict, "docbank_link_projects_changed")
			require.True(t, targetRenamed.Load(), "expected raced target project rename right before final tx")
			require.Zero(t, host.inTxCalls.Load(), "AuthorizeFederation must not run inside the final tx on target rename")
			host.mu.Lock()
			require.Equal(t, 6, host.otherAuthCount, "final tx must reject target rename without re-calling AuthorizeFederation")
			host.onOtherAuth = nil
			host.mu.Unlock()

			status, raw = doLink()
			require.Equal(t, http.StatusOK, status, "retry after target rename should succeed: %s", string(raw))

			// 5. A routine metadata edit on another project does not change any
			// host-visible project field, so the link still succeeds.
			host.mu.Lock()
			host.otherAuthCount = 0
			var metadataEdited atomic.Bool
			host.onOtherAuth = func(authCtx context.Context, call int) {
				if call == 6 && metadataEdited.CompareAndSwap(false, true) {
					_, patchErr := store.PatchProjectMetadata(authCtx, db.PatchProjectMetadataIn{
						ProjectID: otherProj.ID,
						Actor:     "operator",
						Patch:     map[string]jsontext.Value{"note": jsontext.Value(`"updated"`)},
					})
					require.NoError(t, patchErr)
				}
			}
			host.mu.Unlock()

			status, raw = doLink()
			require.Equal(t, http.StatusOK, status, "metadata edit on another project must not refuse Docbank link: %s", string(raw))
			require.True(t, metadataEdited.Load(), "expected metadata edit right before final tx")
			require.Zero(t, host.inTxCalls.Load(), "AuthorizeFederation must not run inside the final tx on metadata edit")

			// 6. If an approved archived project is purged after post-I/O host
			// approvals finish and before the final transaction commits, the
			// set-size check rejects with a retryable 409 instead of running
			// stale peer fences, and a subsequent retry succeeds.
			host.mu.Lock()
			host.otherAuthCount = 0
			var purged atomic.Bool
			host.onOtherAuth = func(authCtx context.Context, call int) {
				if call == 6 && purged.CompareAndSwap(false, true) {
					_, purgeErr := store.PurgeProject(authCtx, db.PurgeProjectParams{
						ProjectID: archivedProj.ID,
						Actor:     "operator",
					})
					require.NoError(t, purgeErr)
				}
			}
			host.mu.Unlock()

			status, raw = doLink()
			daemontest.AssertAPIError(t, status, raw, http.StatusConflict, "docbank_link_projects_changed")
			require.True(t, purged.Load(), "expected raced archived-project purge right before final tx")
			require.Zero(t, host.inTxCalls.Load(), "AuthorizeFederation must not run inside the final tx on project purge")
			host.mu.Lock()
			require.Equal(t, 6, host.otherAuthCount, "final tx must reject project purge without re-calling AuthorizeFederation")
			host.onOtherAuth = nil
			host.mu.Unlock()

			status, raw = doLink()
			require.Equal(t, http.StatusOK, status, "retry after archived-project purge should succeed: %s", string(raw))
		})
	}
}
