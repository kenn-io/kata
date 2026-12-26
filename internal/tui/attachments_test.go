package tui

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

const (
	attachmentRevision = 5
	attachmentVersion  = "6f1c2e8a-2222-4222-8222-222222222222"
)

// attachmentIssue is an issue with two valid attachment references and one
// broken one, which the section must not list.
func listedAttachmentsIssue(t *testing.T, size int64) tuiclient.Issue {
	t.Helper()
	raw := `{"project_id":7,"uid":"01HZNQ7VFPK1XGD8R5MABCD5YZ","short_id":"abc4","title":"ship it","status":"open","revision":` +
		strconv.Itoa(attachmentRevision) + `,"metadata":{
		"attachment.` + reportAttachmentID + `":{"name":"report.pdf","media_type":"application/pdf","size":` + strconv.FormatInt(size, 10) + `,"docbank_version":"` + attachmentVersion + `"},
		"attachment.` + logAttachmentID + `":{"name":"run.log","media_type":"text/plain","size":12,"docbank_version":"` + attachmentVersion + `"},
		"attachment.01KBROKEN":{"name":"no-size.txt"}}}`
	var issue tuiclient.Issue
	require.NoError(t, json.Unmarshal([]byte(raw), &issue))
	return issue
}

// attachmentModel opens the detail of an issue with attachments against client
// api, after the daemon reported its capabilities.
func attachmentModel(t *testing.T, apiClient KataAPI, size int64, attachments bool, auth tuiclient.AuthInfo) Model {
	t.Helper()
	m := initialModel(Options{})
	m.api = newUndoClient(apiClient)
	m.view = viewDetail
	issue := listedAttachmentsIssue(t, size)
	m.detail.issue = &issue
	m.detail.scopePID = 7
	m.detail.actor = "tester"
	m.detail.gen = 1
	next, _ := updateModel(m, authCapabilitiesMsg{connGen: m.connGen, auth: auth, attachments: attachments})
	return next
}

func typePath(t *testing.T, m Model, path string) Model {
	t.Helper()
	f := m.input.activeField()
	require.NotNil(t, f)
	f.setValue(path)
	m.input.fields[m.input.active] = *f
	return m
}

// settle feeds a command's message back into the model, as the runtime would.
func runTransfer(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	require.NotNil(t, cmd)
	msg := cmd()
	_, isBatch := msg.(tea.BatchMsg)
	require.False(t, isBatch, "transfer commands must not batch")
	next, _ := updateModel(m, msg)
	return next
}

type recordedRequest struct {
	method, path, query, ifMatch, contentType string
	contentLength                             int64
	body                                      []byte
}

type recorder struct {
	mu   sync.Mutex
	reqs []recordedRequest
}

func (r *recorder) record(req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, recordedRequest{
		method: req.Method, path: req.URL.Path, query: req.URL.RawQuery,
		ifMatch: req.Header.Get("If-Match"), contentType: req.Header.Get("Content-Type"),
		contentLength: req.ContentLength, body: body,
	})
}

func (r *recorder) all() []recordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedRequest(nil), r.reqs...)
}

func TestAttachmentsSectionHiddenWithoutCapability(t *testing.T) {
	m := attachmentModel(t, nil, 2048, false, tuiclient.AuthInfo{})

	assert.NotContains(t, stripANSI(m.detail.View(100, 30, m.chrome())), "Attachments")
	for _, key := range []tea.KeyPressMsg{keyRune('U'), {Code: tea.KeyDelete}, keyRune('w')} {
		next, _ := updateModel(m, key)
		assert.Equal(t, inputNone, next.input.kind)
		assert.Equal(t, modalNone, next.modal)
	}
	next, _ := updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	assert.NotEqual(t, focusAttachments, next.detail.detailFocus)
}

func TestAttachmentsSectionListsValidReferencesAndTakesFocus(t *testing.T) {
	m := attachmentModel(t, nil, 2048, true, tuiclient.AuthInfo{})

	view := stripANSI(m.detail.View(100, 30, m.chrome()))
	assert.Contains(t, view, "Attachments")
	assert.Contains(t, view, "report.pdf")
	assert.Contains(t, view, "application/pdf")
	assert.Contains(t, view, "2.0 KiB")
	assert.Contains(t, view, "run.log")
	assert.NotContains(t, view, "no-size.txt")

	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, focusAttachments, m.detail.detailFocus)
	m, _ = updateModel(m, keyRune('j'))
	assert.Equal(t, 1, m.detail.attachmentCursor)
	m, _ = updateModel(m, keyRune('j'))
	assert.Equal(t, 1, m.detail.attachmentCursor, "the cursor stops on the last row")

	// A refetch that drops a row keeps the cursor on a row.
	shrunk := listedAttachmentsIssue(t, 2048)
	delete(shrunk.Metadata.Attachments, "attachment."+logAttachmentID)
	m.detail = m.detail.applyFetched(detailFetchedMsg{gen: m.detail.gen, issue: &shrunk})
	assert.Equal(t, 0, m.detail.attachmentCursor)
}

func TestAttachmentsWithoutReferencesStillOffersUpload(t *testing.T) {
	m := attachmentModel(t, nil, 2048, true, tuiclient.AuthInfo{})
	bare := tuiclient.Issue{ProjectID: 7, ShortID: "abc4", Status: "open"}
	m.detail.issue = &bare

	assert.NotContains(t, stripANSI(m.detail.View(100, 30, m.chrome())), "Attachments")
	m, _ = updateModel(m, keyRune('w'))
	assert.Equal(t, inputNone, m.input.kind, "save needs a focused attachment")
	m, _ = updateModel(m, keyRune('U'))
	assert.Equal(t, inputAttachmentUploadPrompt, m.input.kind)
}

func TestAttachmentUploadPromptSendsNamedFileBytes(t *testing.T) {
	rec := &recorder{}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		respondJSON(t, w, map[string]any{"attachment_id": "01KNEWATTACH0000000000000A"})
	})
	m := attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{})
	src := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(src, []byte("hello attachment"), 0o600))

	m, _ = updateModel(m, keyRune('U'))
	require.Equal(t, inputAttachmentUploadPrompt, m.input.kind)
	m = typePath(t, m, src)
	m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = runTransfer(t, m, cmd)

	reqs := rec.all()
	require.Len(t, reqs, 1)
	assert.Equal(t, http.MethodPost, reqs[0].method)
	assert.Equal(t, "/api/v1/projects/7/issues/abc4/attachments", reqs[0].path)
	assert.Contains(t, reqs[0].query, "name=notes.txt")
	assert.Contains(t, reqs[0].query, "actor=tester")
	assert.Equal(t, int64(len("hello attachment")), reqs[0].contentLength)
	assert.Equal(t, "application/octet-stream", reqs[0].contentType)
	assert.Equal(t, "hello attachment", string(reqs[0].body))
	assert.Equal(t, inputNone, m.input.kind)
	assert.Contains(t, stripANSI(m.detail.status), "attached file to #abc4")
}

func TestAttachmentUploadShowsDaemonError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		respondJSON(t, w, map[string]any{"status": 413, "error": map[string]any{"code": "attachment_too_large", "message": "attachment exceeds the size limit"}})
	})
	m := attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{})
	src := filepath.Join(t.TempDir(), "big.bin")
	require.NoError(t, os.WriteFile(src, []byte("x"), 0o600))

	m, _ = updateModel(m, keyRune('U'))
	m = typePath(t, m, src)
	m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = runTransfer(t, m, cmd)

	assert.Equal(t, inputAttachmentUploadPrompt, m.input.kind, "the prompt stays open for another path")
	assert.Contains(t, m.input.err, "attachment_too_large")
}

func TestAttachmentSaveWritesContentAndRefusesExistingFile(t *testing.T) {
	const content = "twelve bytes" // the size run.log records, the first row
	rec := &recorder{}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		_, _ = w.Write([]byte(content))
	})
	m := attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{})
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	require.Equal(t, focusAttachments, m.detail.detailFocus)

	dir := t.TempDir()
	dest := filepath.Join(dir, "saved.pdf")
	m, _ = updateModel(m, keyRune('w'))
	require.Equal(t, inputAttachmentSavePrompt, m.input.kind)
	m = typePath(t, m, dest)
	m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = runTransfer(t, m, cmd)

	got, err := os.ReadFile(dest) //nolint:gosec // The test reads its own temp file.
	require.NoError(t, err)
	assert.Equal(t, content, string(got))
	reqs := rec.all()
	require.Len(t, reqs, 1)
	assert.Equal(t, "/api/v1/projects/7/issues/abc4/attachments/"+logAttachmentID+"/content", reqs[0].path)
	assert.Contains(t, stripANSI(m.detail.status), "saved attachment of #abc4")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temp file is left behind")

	// Saving again onto the existing file changes nothing and asks nothing of the daemon.
	require.NoError(t, os.WriteFile(dest, []byte("mine"), 0o600))
	m, _ = updateModel(m, keyRune('w'))
	m = typePath(t, m, dest)
	m, cmd = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = runTransfer(t, m, cmd)
	got, err = os.ReadFile(dest) //nolint:gosec // The test reads its own temp file.
	require.NoError(t, err)
	assert.Equal(t, "mine", string(got))
	assert.Contains(t, m.input.err, "already exists")
	assert.Len(t, rec.all(), 1)
}

func TestAttachmentSaveRejectsContentOfWrongSize(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "too short", body: "short"},
		{name: "too long", body: "twelve bytes plus extra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.body)) })
			m := attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{})
			m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
			dir := t.TempDir()
			dest := filepath.Join(dir, "saved.pdf")

			m, _ = updateModel(m, keyRune('w'))
			m = typePath(t, m, dest)
			m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
			m = runTransfer(t, m, cmd)

			assert.Contains(t, m.input.err, "integrity")
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestAttachmentUnlinkAsksThenPatchesWithIfMatch(t *testing.T) {
	rec := &recorder{}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		respondJSON(t, w, map[string]any{"changed": true})
	})
	m := attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{})
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})

	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyDelete})
	require.Equal(t, modalUnlinkAttachment, m.modal)
	m, cmd := updateModel(m, keyRune('n'))
	assert.Equal(t, modalNone, m.modal)
	assert.Nil(t, cmd)
	assert.Empty(t, rec.all(), "declining sends nothing")

	// Backspace also opens unlink while an attachment row has focus (macOS delete key).
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	require.Equal(t, modalUnlinkAttachment, m.modal)
	m, cmd = updateModel(m, keyRune('y'))
	m = runTransfer(t, m, cmd)

	reqs := rec.all()
	require.Len(t, reqs, 1)
	assert.Equal(t, http.MethodPost, reqs[0].method)
	assert.Equal(t, "/api/v1/projects/7/issues/abc4/metadata", reqs[0].path)
	assert.Equal(t, `"rev-`+strconv.Itoa(attachmentRevision)+`"`, reqs[0].ifMatch)
	var body struct {
		Patch map[string]any `json:"patch"`
	}
	require.NoError(t, json.Unmarshal(reqs[0].body, &body))
	value, present := body.Patch["attachment."+logAttachmentID]
	assert.True(t, present, "the patch names the focused attachment")
	assert.Nil(t, value, "the reference is cleared")
	assert.Len(t, body.Patch, 1)
	assert.Contains(t, stripANSI(m.detail.status), "unlinked attachment from #abc4")
}

func TestBackspaceStillNavigatesBackOutsideAttachmentsFocus(t *testing.T) {
	m := attachmentModel(t, nil, 2048, true, tuiclient.AuthInfo{})
	require.NotEqual(t, focusAttachments, m.detail.detailFocus)

	next, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	assert.Equal(t, modalNone, next.modal)
	require.NotNil(t, cmd)
	next, _ = updateModel(next, cmd())
	assert.Equal(t, viewList, next.view)
}

func TestIssueScopedCredentialsHonorWritablePermissionForAttachments(t *testing.T) {
	scope := &api.TokenScopeOut{Kind: "issue_subtree", ProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4EX", RootIssueUID: "01HZNQ7VFPK1XGD8R5MABCD5YZ"}

	t.Run("read-only scoped credential blocks add and unlink but allows save", func(t *testing.T) {
		readOnly := tuiclient.AuthInfo{Kind: "db_token", Scope: scope, AllowedActions: []string{"issue.read"}}
		m := attachmentModel(t, nil, 2048, true, readOnly)
		m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
		require.Equal(t, focusAttachments, m.detail.detailFocus)

		blocked, _ := updateModel(m, keyRune('U'))
		assert.Equal(t, inputNone, blocked.input.kind)
		blocked, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyDelete})
		assert.Equal(t, modalNone, blocked.modal)
		blocked, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyBackspace})
		assert.Equal(t, modalNone, blocked.modal)

		saving, _ := updateModel(m, keyRune('w'))
		assert.Equal(t, inputAttachmentSavePrompt, saving.input.kind)
	})

	t.Run("writable scoped credential allows add, unlink, and save", func(t *testing.T) {
		writable := tuiclient.AuthInfo{Kind: "db_token", Scope: scope, AllowedActions: []string{"issue.read", "issue.edit"}}
		m := attachmentModel(t, nil, 2048, true, writable)
		m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
		require.Equal(t, focusAttachments, m.detail.detailFocus)

		uploading, _ := updateModel(m, keyRune('U'))
		assert.Equal(t, inputAttachmentUploadPrompt, uploading.input.kind)
		unlinking, _ := updateModel(m, tea.KeyPressMsg{Code: tea.KeyDelete})
		assert.Equal(t, modalUnlinkAttachment, unlinking.modal)
		saving, _ := updateModel(m, keyRune('w'))
		assert.Equal(t, inputAttachmentSavePrompt, saving.input.kind)
	})
}

// setHome points os.UserHomeDir at a fresh directory on every platform: it
// reads HOME on Unix and USERPROFILE on Windows.
func setHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func TestExpandPromptPath(t *testing.T) {
	home := setHome(t)
	got, err := expandPromptPath("~")
	require.NoError(t, err)
	assert.Equal(t, filepath.Clean(home), got)
	got, err = expandPromptPath("~/files/a.txt")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "files", "a.txt"), got)
	got, err = expandPromptPath(filepath.Join("~", "files", "a.txt"))
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "files", "a.txt"), got)
	got, err = expandPromptPath("relative/a.txt")
	require.NoError(t, err)
	assert.Equal(t, "relative/a.txt", got)
	got, err = expandPromptPath("~other/a.txt")
	require.NoError(t, err)
	assert.Equal(t, "~other/a.txt", got)
	got, err = expandPromptPath(`"a\b.txt"`)
	require.NoError(t, err)
	assert.Equal(t, `a\b.txt`, got)
	if filepath.Separator != '\\' {
		got, err = expandPromptPath(`\~/a.txt`)
		require.NoError(t, err)
		assert.Equal(t, "~/a.txt", got)
	}
}

func TestSnapshot_Detail_AttachmentsFocus(t *testing.T) {
	defer snapshotInit(t)()
	dm := snapDetailFixture()
	issue := listedAttachmentsIssue(t, 2048)
	issue.Title, issue.Body, issue.Author = dm.issue.Title, dm.issue.Body, dm.issue.Author
	issue.UID, issue.ShortID = dm.issue.UID, dm.issue.ShortID
	dm.issue = &issue
	dm.attachmentsEnabled = true
	dm.detailFocus = focusAttachments
	dm.attachmentCursor = 1
	assertGolden(t, "detail-attachments-focus", dm.View(120, 32, viewChrome{}))
}
