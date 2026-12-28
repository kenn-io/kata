package tui

import (
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/tui/tuiclient"
	"go.kenn.io/kit/tui/helplayout"
)

func TestCredentialsViewCapabilityGateDoesNotFetchWhenUnavailable(t *testing.T) {
	var requests atomic.Int32
	srv := mockDaemon(t, map[string]http.HandlerFunc{
		"/api/v1/tokens": func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			respondJSON(t, w, map[string]any{"tokens": []any{}, "observed_at": time.Now()})
		},
	})
	m := newTestModel()
	m.api = tuiclient.NewClient(srv.URL, srv.Client())
	m, _ = m.handleAuthCapabilities(authCapabilitiesMsg{auth: tuiclient.AuthInfo{TokenAuditRead: false}})

	out, cmd := updateModel(m, keyRune('C'))

	assert.Equal(t, viewCredentials, out.view)
	assert.Nil(t, cmd)
	assert.Zero(t, requests.Load())
	assert.Contains(t, stripANSI(out.viewContent()), "0 credentials\n\nthis connection cannot view credentials")
}

func TestCredentialsViewLoadsThroughUndoClient(t *testing.T) {
	var requests atomic.Int32
	srv := mockDaemon(t, map[string]http.HandlerFunc{
		"/api/v1/tokens": func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			respondJSON(t, w, map[string]any{"tokens": []any{}, "observed_at": time.Now()})
		},
	})
	m := newTestModel()
	m.api = newUndoClient(tuiclient.NewClient(srv.URL, srv.Client()))
	m, _ = m.handleAuthCapabilities(authCapabilitiesMsg{auth: tuiclient.AuthInfo{TokenAuditRead: true}})
	_, cmd := updateModel(m, keyRune('C'))
	require.NotNil(t, cmd)
	loaded, ok := cmd().(credentialsLoadedMsg)
	require.True(t, ok)
	require.NoError(t, loaded.err)
	require.EqualValues(t, 1, requests.Load())
}

func TestCredentialsViewStartsLoadingWhenCapabilityDiscoveryCompletes(t *testing.T) {
	var requests atomic.Int32
	srv := mockDaemon(t, map[string]http.HandlerFunc{
		"/api/v1/tokens": func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			respondJSON(t, w, map[string]any{"tokens": []any{}, "observed_at": time.Now()})
		},
	})
	m := newTestModel()
	m.api = tuiclient.NewClient(srv.URL, srv.Client())
	m.authCapabilitiesRequired = true
	m.authCapabilitiesReady = false

	opened, cmd := updateModel(m, keyRune('C'))

	assert.Equal(t, viewCredentials, opened.view)
	require.NotNil(t, cmd, "entering during discovery must ensure a capability request is in flight")
	assert.Contains(t, stripANSI(opened.viewContent()), "loading credential inventory")
	assert.NotContains(t, stripANSI(opened.viewContent()), "credentials unavailable")

	ready, fetchCmd := updateModel(opened, authCapabilitiesMsg{
		connGen: opened.connGen,
		auth:    tuiclient.AuthInfo{TokenAuditRead: true},
	})

	assert.True(t, ready.credentials.available)
	assert.True(t, ready.credentials.loading)
	require.NotNil(t, fetchCmd)
	loaded, ok := fetchCmd().(credentialsLoadedMsg)
	require.True(t, ok)
	assert.Equal(t, ready.credentials.gen, loaded.gen)
	assert.Equal(t, int32(1), requests.Load())
}

func TestCredentialsViewReportsCapabilityDiscoveryErrorAndRetries(t *testing.T) {
	m := newTestModel()
	m.authCapabilitiesRequired = true
	m.authCapabilitiesReady = false
	m, _ = updateModel(m, keyRune('C'))

	failed, cmd := updateModel(m, authCapabilitiesMsg{
		connGen: m.connGen,
		err:     errors.New("temporary capability failure"),
	})

	assert.Nil(t, cmd)
	rendered := stripANSI(failed.viewContent())
	assert.Contains(t, rendered, "couldn't check whether this connection can view credentials")
	assert.Contains(t, rendered, "temporary capability failure")
	assert.NotContains(t, rendered, "does not have token audit read capability")

	retrying, retryCmd := updateModel(failed, keyRune('r'))

	assert.True(t, retrying.credentials.capabilityPending)
	assert.True(t, retrying.credentials.loading)
	assert.NoError(t, retrying.credentials.err)
	require.NotNil(t, retryCmd)
}

func TestCredentialsViewLoadsNewestFirstAndUsesServerState(t *testing.T) {
	older := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	newer := older.Add(24 * time.Hour)
	observed := newer.Add(time.Hour)
	expiresLater := observed.Add(24 * time.Hour)
	m := newTestModel()
	m.width, m.height = 180, 32
	m, _ = m.handleAuthCapabilities(authCapabilitiesMsg{auth: tuiclient.AuthInfo{TokenAuditRead: true}})
	m, _ = updateModel(m, keyRune('C'))
	gen := m.credentials.gen

	out, tick := updateModel(m, credentialsLoadedMsg{
		connGen:    m.connGen,
		gen:        gen,
		observedAt: observed,
		tokens: []tuiclient.TokenInfo{
			{ID: 1, Actor: "older-actor", CreatedAt: older, State: "live"},
			{ID: 2, Actor: "newer-actor", CreatedAt: newer, ExpiresAt: &expiresLater, State: "expired"},
		},
	})

	require.Len(t, out.credentials.tokens, 2)
	assert.Equal(t, int64(2), out.credentials.tokens[0].ID)
	assert.Equal(t, int64(1), out.credentials.tokens[1].ID)
	assert.Equal(t, observed, out.credentials.observedAt)
	require.NotNil(t, tick, "accepted load should arm periodic refresh")
	rendered := stripANSI(out.viewContent())
	assert.Less(t, credentialIndexOf(t, rendered, "newer-actor"), credentialIndexOf(t, rendered, "older-actor"))
	assert.Contains(t, rendered, "expired", "server state is authoritative even before expires_at")
}

func TestCredentialsViewManualAndPeriodicRefreshStayViewScoped(t *testing.T) {
	m := newTestModel()
	m, _ = m.handleAuthCapabilities(authCapabilitiesMsg{auth: tuiclient.AuthInfo{TokenAuditRead: true}})
	m, enterCmd := updateModel(m, keyRune('C'))
	require.NotNil(t, enterCmd)
	gen := m.credentials.gen

	_, manualCmd := updateModel(m, keyRune('r'))
	require.NotNil(t, manualCmd)
	manualMsg, ok := manualCmd().(credentialsLoadedMsg)
	require.True(t, ok)
	assert.Equal(t, gen, manualMsg.gen)

	_, periodicCmd := updateModel(m, credentialsRefreshTickMsg{connGen: m.connGen, gen: gen})
	require.NotNil(t, periodicCmd)
	periodicMsg, ok := periodicCmd().(credentialsLoadedMsg)
	require.True(t, ok)
	assert.Equal(t, gen, periodicMsg.gen)

	exited, _ := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEscape})
	assert.NotEqual(t, viewCredentials, exited.view)
	assert.Greater(t, exited.credentials.gen, gen)
	_, staleTickCmd := updateModel(exited, credentialsRefreshTickMsg{connGen: exited.connGen, gen: gen})
	assert.Nil(t, staleTickCmd)
}

func TestCredentialsViewDropsResponsesAfterExitOrDaemonSwitch(t *testing.T) {
	m := newTestModel()
	m, _ = m.handleAuthCapabilities(authCapabilitiesMsg{auth: tuiclient.AuthInfo{TokenAuditRead: true}})
	m, _ = updateModel(m, keyRune('C'))
	gen := m.credentials.gen
	m.credentials.tokens = []tuiclient.TokenInfo{{ID: 7, Actor: "current"}}

	exited, _ := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEscape})
	afterExit, _ := updateModel(exited, credentialsLoadedMsg{
		connGen: exited.connGen, gen: gen,
		tokens: []tuiclient.TokenInfo{{ID: 8, Actor: "stale-exit"}},
	})
	require.Len(t, afterExit.credentials.tokens, 1)
	assert.Equal(t, int64(7), afterExit.credentials.tokens[0].ID)

	afterSwitch, _ := updateModel(m, credentialsLoadedMsg{
		connGen: m.connGen + 1, gen: gen,
		tokens: []tuiclient.TokenInfo{{ID: 9, Actor: "stale-daemon"}},
	})
	require.Len(t, afterSwitch.credentials.tokens, 1)
	assert.Equal(t, int64(7), afterSwitch.credentials.tokens[0].ID)
}

func TestCredentialsViewGlobalExitPreservesUnderlyingReturnView(t *testing.T) {
	m := newTestModel()
	m.daemonTargets = []daemonTarget{{Name: "local", Local: true}}
	m, _ = m.handleAuthCapabilities(authCapabilitiesMsg{auth: tuiclient.AuthInfo{TokenAuditRead: true}})
	m, _ = updateModel(m, keyRune('C'))
	gen := m.credentials.gen

	out, cmd := updateModel(m, keyRune('D'))

	require.Nil(t, cmd)
	assert.Equal(t, viewDaemons, out.view)
	assert.Equal(t, viewList, out.prevView)
	assert.Greater(t, out.credentials.gen, gen)
}

// Opening Inbox leaves the credentials ledger. An unfinished credential
// load must neither keep the next ledger visit loading nor populate it.
func TestCredentialsViewInboxKeyExitsLedgerWithInFlightLoad(t *testing.T) {
	inbox := tuiclient.ProjectSummary{ID: 2, Name: "example-project"}
	inbox.Metadata.Role = jsontext.Value(`"inbox"`)
	m := newTestModel()
	m.api = &inboxTestAPI{projects: []tuiclient.ProjectSummary{inbox}}
	m, _ = m.handleAuthCapabilities(authCapabilitiesMsg{auth: tuiclient.AuthInfo{TokenAuditRead: true}})
	m, _ = updateModel(m, keyRune('C'))
	gen := m.credentials.gen
	require.True(t, m.credentials.loading, "setup: the ledger's initial fetch is in flight")

	out, lookup := updateModel(m, keyRune('I'))
	require.NotNil(t, lookup)
	require.False(t, out.credentials.loading, "the global exit must clear the ledger's loading flag")
	require.Greater(t, out.credentials.gen, gen, "the global exit must advance the ledger generation")
	out, _ = updateModel(out, lookup())
	require.True(t, out.scope.inbox)

	// Esc returns to the view the ledger was opened over, matching the
	// D/F/P global exits — never to a ledger whose load never landed.
	back, _ := updateModel(out, tea.KeyPressMsg{Code: tea.KeyEsc})
	require.False(t, back.scope.inbox)
	require.Equal(t, viewList, back.view)
	require.False(t, back.credentials.loading)

	// The stale response from the abandoned load must not repopulate a
	// later ledger visit.
	reentered, _ := updateModel(back, keyRune('C'))
	newGen := reentered.credentials.gen
	afterStale, _ := updateModel(reentered, credentialsLoadedMsg{
		connGen: reentered.connGen, gen: gen,
		tokens: []tuiclient.TokenInfo{{ID: 5, Actor: "stale-actor", State: "live"}},
	})
	require.Empty(t, afterStale.credentials.tokens, "a pre-exit load must not repopulate the reopened ledger")
	require.Equal(t, newGen, afterStale.credentials.gen)
}

// Returning to credentials after an Inbox visit must resume periodic
// refresh, even when a previously scheduled tick fired inside Inbox.
func TestCredentialsViewInboxKeyDoesNotStrandScheduledRefresh(t *testing.T) {
	inbox := tuiclient.ProjectSummary{ID: 2, Name: "example-project"}
	inbox.Metadata.Role = jsontext.Value(`"inbox"`)
	m := newTestModel()
	m.api = &inboxTestAPI{projects: []tuiclient.ProjectSummary{inbox}}
	m, _ = m.handleAuthCapabilities(authCapabilitiesMsg{auth: tuiclient.AuthInfo{TokenAuditRead: true}})
	m.view, m.prevView = viewCredentials, viewList
	m.credentials = credentialAuditState{available: true, gen: 3}
	m, _ = m.handleCredentialsLoaded(credentialsLoadedMsg{connGen: m.connGen, gen: 3})
	require.True(t, m.credentials.refreshScheduled, "setup: a completed load arms periodic refresh")

	out, lookup := updateModel(m, keyRune('I'))
	require.NotNil(t, lookup)
	require.False(t, out.credentials.refreshScheduled, "the global exit must clear the armed refresh")
	require.Greater(t, out.credentials.gen, uint64(3))
	out, _ = updateModel(out, lookup())
	require.True(t, out.scope.inbox)

	// The already-scheduled tick fires while the Inbox is open; it must
	// not strand the flag on the model the round-trip will restore.
	stranded, _ := updateModel(out, credentialsRefreshTickMsg{connGen: out.connGen, gen: 3})
	require.False(t, stranded.credentials.refreshScheduled)
	require.False(t, stranded.credentials.loading)

	back, _ := updateModel(stranded, tea.KeyPressMsg{Code: tea.KeyEsc})
	require.Equal(t, viewList, back.view)
	require.False(t, back.credentials.refreshScheduled, "no flag may survive the round-trip without a tick pending")
	require.False(t, back.credentials.loading)

	// A fresh ledger visit rebuilds a live refresh chain.
	reentered, enterCmd := updateModel(back, keyRune('C'))
	require.NotNil(t, enterCmd)
	armed, loadCmd := updateModel(reentered, credentialsLoadedMsg{
		connGen: reentered.connGen, gen: reentered.credentials.gen,
	})
	require.NotNil(t, loadCmd, "a fresh load must re-arm periodic refresh")
	require.True(t, armed.credentials.refreshScheduled)
}

func TestCredentialsViewArmsOnlyOnePeriodicTimerAcrossManualLoads(t *testing.T) {
	m := newTestModel()
	m.view = viewCredentials
	m.credentials = credentialAuditState{available: true, gen: 3}

	first, firstTick := m.handleCredentialsLoaded(credentialsLoadedMsg{gen: 3})
	require.NotNil(t, firstTick)
	_, duplicateTick := first.handleCredentialsLoaded(credentialsLoadedMsg{gen: 3})

	assert.Nil(t, duplicateTick, "manual loads must not multiply periodic refresh loops")
}

func TestCredentialsViewRendersRedactedFieldsAndSanitizesTerminalContent(t *testing.T) {
	created := time.Date(2026, 9, 15, 10, 11, 12, 0, time.UTC)
	expires := created.Add(time.Hour)
	used := created.Add(10 * time.Minute)
	revoked := created.Add(20 * time.Minute)
	name := "deploy\x1b[31m\nnext"
	m := newTestModel()
	m.view = viewCredentials
	m.width, m.height = 180, 32
	m.credentials.available = true
	m.credentials.observedAt = created.Add(30 * time.Minute)
	m.credentials.tokens = []tuiclient.TokenInfo{{
		ID: 12, Name: &name, Actor: "agent\u202eactor", State: "revoked", Access: "read",
		Scope:     &tuiclient.TokenScopeInfo{Kind: "issue_subtree", ProjectUID: "01PROJECT", RootIssueUID: "01ROOT"},
		CreatedAt: created, ExpiresAt: &expires, LastUsedAt: &used, RevokedAt: &revoked,
	}}

	rendered := stripANSI(m.viewContent())

	assert.Contains(t, rendered, "state revoked  access read")
	assert.Contains(t, rendered, "ID 12")
	assert.Contains(t, rendered, "name deploy\\nnext")
	assert.Contains(t, rendered, "actor agentactor")
	assert.Contains(t, rendered, "scope issue_subtree")
	assert.Contains(t, rendered, "project 01PROJECT")
	assert.Contains(t, rendered, "root 01ROOT")
	assert.Contains(t, rendered, "created 2026-09-15 10:11:12Z")
	assert.Contains(t, rendered, "expires 2026-09-15 11:11:12Z")
	assert.Contains(t, rendered, "last observed use 2026-09-15 10:21:12Z")
	assert.Contains(t, rendered, "revoked 2026-09-15 10:31:12Z")
	assert.NotContains(t, rendered, "\x1b")
	assert.NotContains(t, rendered, "\u202e")
	assert.NotContains(t, rendered, "plaintext")
	assert.NotContains(t, rendered, "hash")
}

// The access level stays visible at the minimum width: the name and actor
// after it truncate first, and the scope line keeps its width.
func TestCredentialsViewShowsAccessAtMinimumWidth(t *testing.T) {
	name := "Build worker laptop"
	m := newTestModel()
	m.view = viewCredentials
	m.width, m.height = 80, 24
	m.credentials.available = true
	m.credentials.tokens = []tuiclient.TokenInfo{{
		ID: 12, Name: &name, Actor: "example-automation-bot", State: "live", Access: "read",
		Scope:     &tuiclient.TokenScopeInfo{Kind: "issue_subtree", ProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4EX", RootIssueUID: "01HZNQ7VFPK1XGD8R5MABCD5YZ"},
		CreatedAt: time.Date(2026, 9, 15, 10, 11, 12, 0, time.UTC),
	}}

	rendered := stripANSI(m.viewContent())
	assert.Contains(t, rendered, "state live  access read")
	assert.Contains(t, rendered, "  scope issue_subtree  project 01HZNQ7VFPK1XGD8R5MABCD4EX  root 01HZNQ7VFPK1")
}

func TestCredentialsViewPublishesContextualFooterBindings(t *testing.T) {
	m := Model{view: viewCredentials}

	items := flattenHelpRows(m.helpRows())

	assert.Contains(t, items, helplayout.HelpItem{Key: "r", Description: "refresh"})
	assert.Contains(t, items, helplayout.HelpItem{Key: "esc", Description: "back"})
	assert.Contains(t, items, helplayout.HelpItem{Key: "D", Description: "daemons"})
}

func credentialIndexOf(t *testing.T, s, needle string) int {
	t.Helper()
	i := len(s)
	if got := strings.Index(s, needle); got >= 0 {
		i = got
	}
	require.Less(t, i, len(s), "missing %q", needle)
	return i
}
