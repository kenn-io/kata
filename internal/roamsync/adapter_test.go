package roamsync

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

const testTokenEnv = "TEST_ROAM_TOKEN"

func testPin(t *testing.T, endpoint, transport string) (*Adapter, db.IssueSyncBinding) {
	t.Helper()
	t.Setenv(testTokenEnv, "test-bearer")
	pin := config.RoamResearchSyncConfig{Graph: "notes", Transport: transport, Endpoint: endpoint, TokenEnv: testTokenEnv}
	b := db.IssueSyncBinding{Provider: "roam-research", SourceKey: "roam-research:notes", RemoteID: "notes",
		Config: []byte(fmt.Sprintf(`{"graph":"notes","transport":%q,"endpoint":%q,"status_sync":"outbound"}`, transport, endpoint))}
	return NewAdapter(pin), b
}

func testRun(t *testing.T, endpoint, transport string) issuesync.StatusRun {
	t.Helper()
	a, b := testPin(t, endpoint, transport)
	run, err := a.OpenStatus(t.Context(), b, time.Now())
	require.NoError(t, err)
	return run
}

func testMapping() db.IssueStatusMapping {
	return db.IssueStatusMapping{Mapping: db.ImportMapping{Source: "roam-research:notes", ExternalID: "ab_C-12"}}
}

func TestDestinationPinAndEmptyBatch(t *testing.T) {
	fail := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected contact with Desktop") })
	s, other := httptest.NewServer(fail), httptest.NewServer(fail)
	t.Cleanup(s.Close)
	t.Cleanup(other.Close)
	a, b := testPin(t, s.URL, "local")
	p, err := a.Prepare(t.Context(), b, time.Now())
	require.NoError(t, err)
	require.Empty(t, p.Batch.Items)
	p.Batch.Source = b.SourceKey
	require.NoError(t, db.ValidateImportBatch(p.Batch))
	_, err = a.OpenStatus(t.Context(), b, time.Now())
	require.NoError(t, err)
	t.Setenv(testTokenEnv, "")
	for _, mutate := range []func(*db.IssueSyncBinding){
		func(b *db.IssueSyncBinding) { b.Provider = "other" },
		func(b *db.IssueSyncBinding) { b.SourceKey = "roam-research:other" },
		func(b *db.IssueSyncBinding) { b.RemoteID = "other" },
		func(b *db.IssueSyncBinding) {
			b.Config = []byte(strings.Replace(string(b.Config), "notes", "other", 1))
		},
		func(b *db.IssueSyncBinding) { b.Config = []byte(strings.Replace(string(b.Config), "local", "mcp", 1)) },
		func(b *db.IssueSyncBinding) {
			b.Config = []byte(strings.Replace(string(b.Config), s.URL, other.URL, 1))
		},
	} {
		bad := b
		mutate(&bad)
		_, err := a.OpenStatus(t.Context(), bad, time.Now())
		require.True(t, issuesync.IsBlockedStatusWarning(err), "%v", err)
	}
}

func TestLocalWriteStatus(t *testing.T) {
	const suffix = "  [[note]] ((ref)) — café\t\n"
	for _, tc := range []struct{ marker, desired, want string }{
		{"{{[[TODO]]}}", "closed", "{{[[DONE]]}}"}, {"{{[[DONE]]}}", "open", "{{[[TODO]]}}"},
		{"{{TODO}}", "closed", "{{DONE}}"}, {"{{DONE}}", "open", "{{TODO}}"},
		{"{{DONE}}", "closed", "{{DONE}}"}, {"{{[[TODO]]}}", "open", "{{[[TODO]]}}"},
	} {
		t.Run(tc.marker+tc.desired, func(t *testing.T) {
			var reads, writes atomic.Int32
			var admitted atomic.Bool
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "POST", r.Method)
				assert.Equal(t, "/api/notes", r.URL.RequestURI())
				assert.Equal(t, "Bearer test-bearer", r.Header.Get("Authorization"))
				var body struct {
					Action, ExpectedAPIVersion string
					Args                       []any
				}
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, "1.1.5", body.ExpectedAPIVersion)
				switch body.Action {
				case "q":
					reads.Add(1)
					if assert.Len(t, body.Args, 2) {
						assert.Equal(t, "ab_C-12", body.Args[1])
						assert.NotContains(t, body.Args[0], "ab_C-12")
						assert.Contains(t, body.Args[0], ":in $ ?uid")
						assert.Contains(t, body.Args[0], ":block/string")
						assert.Contains(t, body.Args[0], ":edit/time")
					}
					marker := tc.marker
					if writes.Load() > 0 {
						marker = tc.want
					}
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"success": true, "result": [][]any{{marker + suffix, 123}}}))
				case "data.block.update":
					assert.True(t, admitted.Load())
					writes.Add(1)
					assert.Equal(t, []any{map[string]any{"block": map[string]any{"uid": "ab_C-12", "string": tc.want + suffix}}}, body.Args)
					_, _ = fmt.Fprint(w, `{"success":true}`)
				default:
					t.Errorf("unexpected action %q", body.Action)
				}
			}))
			t.Cleanup(s.Close)
			m := testMapping()
			m.State.Observed = &db.IssueStatusObservation{Version: time.UnixMilli(124)}
			obs, err := testRun(t, s.URL, "local").WriteStatus(t.Context(), m, tc.desired, func() error {
				require.EqualValues(t, 1, reads.Load())
				admitted.Store(true)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, tc.desired, obs.Status)
			require.True(t, obs.Version.After(m.State.Observed.Version))
			if tc.marker == tc.want {
				require.False(t, admitted.Load())
				require.Zero(t, writes.Load())
				require.EqualValues(t, 1, reads.Load())
			} else {
				require.EqualValues(t, 1, writes.Load())
				require.EqualValues(t, 2, reads.Load())
			}
		})
	}
}

func TestLocalFailures(t *testing.T) {
	for _, tc := range []struct {
		name                string
		code                int
		body                string
		blocked, auth, stop bool
	}{
		{"missing", 200, `{"success":true,"result":[]}`, true, false, false},
		{"markerless", 200, `{"success":true,"result":[[" {{TODO}} private",1]]}`, true, false, false},
		{"missing row data", 200, `{"success":true,"result":[[null,1]]}`, false, false, false},
		{"malformed", 200, `{"success":true,"result":null}`, false, false, false},
		{"version", 200, `{"success":false,"error":{"code":"VERSION_MISMATCH"}}`, false, false, true},
		{"locked", 500, `{"success":false,"error":"promise error private"}`, false, false, true},
		{"unauthorized", 401, "test-bearer private", false, true, true},
		{"denied", 403, "private", false, true, true},
		{"refused", 0, "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.code); _, _ = fmt.Fprint(w, tc.body) }))
			t.Cleanup(s.Close)
			if tc.code == 0 {
				s.Close()
			}
			_, err := testRun(t, s.URL, "local").WriteStatus(t.Context(), testMapping(), "closed", func() error { t.Fatal("failed read must not write"); return nil })
			var e *issuesync.StatusError
			require.ErrorAs(t, err, &e)
			require.Equal(t, tc.blocked, e.Blocked)
			require.Equal(t, tc.auth, e.AuthFailure)
			require.Equal(t, tc.stop, e.RetryAfter > 0)
			require.NotContains(t, err.Error(), "test-bearer")
			require.NotContains(t, err.Error(), "private")
		})
	}
}

func TestLocalAdmissionAndReadback(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1, 2:
			_, _ = fmt.Fprint(w, `{"success":true,"result":[["{{TODO}} text",0]]}`)
		case 3:
			_, _ = fmt.Fprint(w, `{"success":true}`)
		case 4:
			_, _ = fmt.Fprint(w, `{"success":true,"result":[["{{DONE}} edited",1]]}`)
		default:
			t.Error("unexpected retry")
		}
	}))
	t.Cleanup(s.Close)
	run := testRun(t, s.URL, "local")
	denied := errors.New("intent superseded")
	_, err := run.WriteStatus(t.Context(), testMapping(), "closed", func() error { return denied })
	require.ErrorIs(t, err, denied)
	require.EqualValues(t, 1, calls.Load())
	_, err = run.WriteStatus(t.Context(), testMapping(), "closed", func() error { return nil })
	var e *issuesync.StatusError
	require.ErrorAs(t, err, &e)
	require.True(t, e.Ambiguous)
	require.Zero(t, e.RetryAfter)
	require.EqualValues(t, 4, calls.Load())
}

func TestRefusesRedirects(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("redirect escaped the pinned destination")
	}))
	t.Cleanup(other.Close)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(s.Close)
	for _, transport := range []string{"local", "mcp"} {
		endpoint := s.URL
		if transport == "mcp" {
			endpoint += "/mcp"
		}
		run := testRun(t, endpoint, transport)
		_, err := run.ReadStatus(t.Context(), testMapping())
		require.Error(t, err)
	}
}

func TestCustomBlockUID(t *testing.T) {
	require.NoError(t, ValidateUID("task.01"))
	for _, uid := range []string{"((task.01))", "../uid", "task\n", "task\x00", "task\x1b[0m"} {
		require.Error(t, ValidateUID(uid))
	}
}

func TestRefusedLocalUpdateDoesNotHoldClaim(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Force a fresh dial for the update instead of racing a pooled socket.
		w.Header().Set("Connection", "close")
		_, _ = fmt.Fprint(w, `{"success":true,"result":[["{{TODO}} example",123]]}`)
	}))
	t.Cleanup(s.Close)
	_, err := testRun(t, s.URL, "local").WriteStatus(t.Context(), testMapping(), "closed", func() error { s.Close(); return nil })
	var failure *issuesync.StatusError
	require.ErrorAs(t, err, &failure)
	require.False(t, failure.Ambiguous)
	require.Positive(t, failure.RetryAfter)
}

func TestLocalAPIVersionRefused(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"success":false,"error":{"code":"VERSION_MISMATCH","message":"private"}}`)
	}))
	t.Cleanup(s.Close)
	_, err := testRun(t, s.URL, "local").ReadStatus(t.Context(), testMapping())
	require.ErrorContains(t, err, "version mismatch")
	require.NotContains(t, err.Error(), "private")
}
