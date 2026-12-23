package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// withFederationReadProbe installs a probe around the test daemon's store.
func withFederationReadProbe(probe **federationReadProbe) testenv.Option {
	return func(cfg *daemon.ServerConfig) {
		*probe = newFederationReadProbe(cfg.DB)
		cfg.DB = (*probe).HubStore()
	}
}

type longPollFixture struct {
	env        *testenv.Env
	reads      *federationReadProbe
	project    db.Project
	enrollment db.CreatedFederationEnrollment
}

func newLongPollFixture(t *testing.T) longPollFixture {
	t.Helper()
	var reads *federationReadProbe
	env := testenv.New(t, withFederationReadProbe(&reads))
	project := createFederatedHubProject(t, env, "hub-project")
	enrollment, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "long-poll-token",
		SpokeInstanceUID: federationTestSpokeUID,
		ProjectID:        &project.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	return longPollFixture{env: env, reads: reads, project: project, enrollment: enrollment}
}

func (f longPollFixture) poll(t *testing.T, afterID int64, wait string) longPollResult {
	t.Helper()
	path := fmt.Sprintf("%s/federation/events?after_id=%d", projectPath(f.project.ID), afterID)
	if wait != "" {
		path += "&wait=" + wait
	}
	resp, raw := envDoRaw(t, f.env, http.MethodGet, path, nil, bearer("long-poll-token"))
	return longPollResultFrom(t, resp, raw)
}

func longPollResultFrom(t testing.TB, resp *http.Response, raw []byte) longPollResult {
	t.Helper()
	out := longPollResult{Status: resp.StatusCode, Header: resp.Header, Raw: raw}
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(raw, &out.Body), "%s", raw)
	}
	return out
}

func (f longPollFixture) cursor(t *testing.T) int64 {
	t.Helper()
	result := f.poll(t, 0, "")
	require.Equal(t, http.StatusOK, result.Status, "%s", result.Raw)
	return result.Body.NextAfterID
}

// The tests that depend on how long a poll is held run on synctest's clock,
// which advances only while every goroutine is blocked, so the durations are
// exact on a host of any speed and a lost wake fails without waiting.
func TestFederationPollWithoutWaitAnswersAtOnce(t *testing.T) {
	f := newSignedPollFixture(t)
	synctest.Test(t, func(t *testing.T) {
		h := f.serve(t, 0)
		cursor := h.cursor(t)
		started := time.Now()
		response := h.send(h.request(t, cursor, ""))
		assert.Zero(t, time.Since(started))
		result := longPollResultFrom(t, response.Result(), response.Body.Bytes())
		require.Equal(t, http.StatusOK, result.Status, "%s", result.Raw)
		assert.Empty(t, result.Body.Events)
		assert.Equal(t, "45", result.Header.Get("X-Kata-Federation-Poll-Wait-Max"))
	})
}

func TestFederationPollWaitHoldsUntilProjectEventCommits(t *testing.T) {
	f := newSignedPollFixture(t)
	synctest.Test(t, func(t *testing.T) {
		h := f.serve(t, 0)
		cursor := h.cursor(t)
		done := h.startHeldPoll(t, cursor, "30")
		h.commit(t, "Wakes the held poll", true)
		response := <-done
		result := longPollResultFrom(t, response.Result(), response.Body.Bytes())
		require.Equal(t, http.StatusOK, result.Status, "%s", result.Raw)
		require.NotEmpty(t, result.Body.Events)
		assert.Equal(t, "issue.created", result.Body.Events[0].Type)
		assert.Greater(t, result.Body.NextAfterID, cursor)
	})
}

func TestFederationPollWaitReturnsEmptyWhenWaitExpires(t *testing.T) {
	f := newSignedPollFixture(t)
	synctest.Test(t, func(t *testing.T) {
		h := f.serve(t, 0)
		cursor := h.cursor(t)
		started := time.Now()
		response := h.send(h.request(t, cursor, "1"))
		assert.Equal(t, time.Second, time.Since(started))
		result := longPollResultFrom(t, response.Result(), response.Body.Bytes())
		require.Equal(t, http.StatusOK, result.Status, "%s", result.Raw)
		assert.Empty(t, result.Body.Events)
	})
}

func TestFederationPollWaitAnswersAtOnceWhenEventsArePending(t *testing.T) {
	f := newSignedPollFixture(t)
	synctest.Test(t, func(t *testing.T) {
		h := f.serve(t, 0)
		_, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Already committed", Author: "admin"})
		require.NoError(t, err)
		started := time.Now()
		response := h.send(h.request(t, 0, "30"))
		assert.Zero(t, time.Since(started))
		result := longPollResultFrom(t, response.Result(), response.Body.Bytes())
		require.Equal(t, http.StatusOK, result.Status, "%s", result.Raw)
		assert.NotEmpty(t, result.Body.Events)
	})
}

func TestFederationPollWaitReauthorizesAfterWake(t *testing.T) {
	f := newSignedPollFixture(t)
	synctest.Test(t, func(t *testing.T) {
		h := f.serve(t, 0)
		cursor := h.cursor(t)
		started := time.Now()
		done := h.startHeldPoll(t, cursor, "30")
		reads := h.reads.ReadsReturned()
		require.NoError(t, h.revokeEnrollment(t))
		h.commit(t, "Committed after revocation", true)
		response := <-done
		assert.Zero(t, time.Since(started), "the commit did not wake the poll")
		assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		assert.NotContains(t, response.Body.String(), "Committed after revocation")
		assert.Equal(t, reads, h.reads.ReadsReturned())
	})
}
