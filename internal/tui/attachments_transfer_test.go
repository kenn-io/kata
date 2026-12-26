package tui

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

const newAttachmentID = "01KATTACH0000000000000AAAA"

func enterPath(t *testing.T, m Model, key rune, path string) (Model, tea.Cmd) {
	t.Helper()
	m, _ = updateModel(m, keyRune(key))
	m = typePath(t, m, path)
	return updateModel(m, tea.KeyPressMsg{Code: tea.KeyEnter})
}

func uploadServer(t *testing.T, rec *recorder) *tuiclient.Client {
	t.Helper()
	return newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		respondJSON(t, w, map[string]any{"attachment_id": newAttachmentID})
	})
}

func TestAttachmentActionsReachTheDaemonThroughTheUndoClient(t *testing.T) {
	rec := &recorder{}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		if strings.HasSuffix(r.URL.Path, "/content") {
			_, _ = w.Write([]byte("twelve bytes"))
			return
		}
		respondJSON(t, w, map[string]any{"attachment_id": newAttachmentID, "changed": true})
	})
	seed := func(m Model) Model {
		m.undoHistory.entries = []undoEntry{{id: 1, uid: "01TEST-abc4"}}
		return m
	}
	src := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(src, []byte("hello"), 0o600))

	t.Run("upload clears undo history", func(t *testing.T) {
		m := seed(attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{}))
		_, isUndo := m.api.(*undoClient)
		require.True(t, isUndo, "tests run the production client chain")
		m, cmd := enterPath(t, m, 'U', src)
		m = runTransfer(t, m, cmd)
		assert.Equal(t, inputNone, m.input.kind, m.input.err)
		assert.Empty(t, m.undoHistory.entries)
		assert.Empty(t, m.api.(*undoClient).pending, "the write's attempt is completed")
	})
	t.Run("unlink clears undo history", func(t *testing.T) {
		m := seed(attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{}))
		m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
		m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyDelete})
		m, cmd := updateModel(m, keyRune('y'))
		m = runTransfer(t, m, cmd)
		assert.Contains(t, stripANSI(m.detail.status), "unlinked attachment from #abc4")
		assert.Empty(t, m.undoHistory.entries)
	})
	t.Run("save keeps undo history", func(t *testing.T) {
		m := seed(attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{}))
		m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
		m, cmd := enterPath(t, m, 'w', filepath.Join(t.TempDir(), "saved"))
		m = runTransfer(t, m, cmd)
		assert.Contains(t, stripANSI(m.detail.status), "saved attachment of #abc4")
		assert.Len(t, m.undoHistory.entries, 1)
	})
}

// stallingSaveServer streams a few bytes of a larger attachment, then holds the
// response open until the client gives up.
func stallingSaveServer(t *testing.T, started chan<- struct{}) *tuiclient.Client {
	t.Helper()
	return newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("part"))
		w.(http.Flusher).Flush()
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})
}

func startStalledSave(t *testing.T) (m Model, dir string, finished <-chan tea.Msg) {
	t.Helper()
	started := make(chan struct{}, 1)
	m = attachmentModel(t, stallingSaveServer(t, started), 2048, true, tuiclient.AuthInfo{})
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	dir = t.TempDir()
	m, cmd := enterPath(t, m, 'w', filepath.Join(dir, "saved"))
	require.NotNil(t, cmd)
	require.True(t, m.input.saving)
	transfer := m.transfer
	out := make(chan tea.Msg, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		out <- cmd()
	}()
	t.Cleanup(func() {
		if transfer != nil {
			transfer.cancel()
		}
		<-done
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the save never reached the daemon")
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "the temp file exists mid-transfer")
	return m, dir, out
}

func TestEscCancelsARunningSaveAndRemovesItsTempFile(t *testing.T) {
	m, dir, finished := startStalledSave(t)

	m, cmd := updateModel(m, tea.KeyPressMsg{Code: tea.KeyEscape})
	assert.Nil(t, cmd)
	var msg tea.Msg
	select {
	case msg = <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("esc did not stop the transfer")
	}
	m, _ = updateModel(m, msg)

	assert.Equal(t, inputNone, m.input.kind)
	assert.Contains(t, stripANSI(m.detail.status), "cancelled")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "the temp file is removed")
}

func TestQuitKeysStayReachableDuringARunningTransfer(t *testing.T) {
	tests := []struct {
		name string
		keys []tea.KeyPressMsg
	}{
		{"ctrl+c", []tea.KeyPressMsg{{Code: 'c', Mod: tea.ModCtrl}}},
		{"q then y", []tea.KeyPressMsg{keyRune('q'), keyRune('y')}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _, _ := startStalledSave(t)

			var cmd tea.Cmd
			for _, key := range tt.keys {
				m, cmd = updateModel(m, key)
			}
			require.NotNil(t, cmd, "the key quits")
			_, quit := cmd().(tea.QuitMsg)
			assert.True(t, quit)
		})
	}
}

// stallingUploadServer reads the whole upload body, then holds the response
// open until the client gives up, as a daemon still finishing its write does.
func stallingUploadServer(t *testing.T, started chan<- struct{}) *tuiclient.Client {
	t.Helper()
	return newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})
}

// startStalledUpload opens the upload prompt on a model with seeded undo
// history and runs the committed upload until the daemon holds it.
func startStalledUpload(t *testing.T) (m Model, finished <-chan tea.Msg) {
	t.Helper()
	started := make(chan struct{}, 1)
	m = attachmentModel(t, stallingUploadServer(t, started), 2048, true, tuiclient.AuthInfo{})
	m.undoHistory.entries = []undoEntry{{id: 1, uid: "01TEST-abc4"}}
	src := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(src, []byte("hello"), 0o600))
	m, cmd := enterPath(t, m, 'U', src)
	require.NotNil(t, cmd)
	transfer := m.transfer
	out := make(chan tea.Msg, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		out <- cmd()
	}()
	t.Cleanup(func() {
		if transfer != nil {
			transfer.cancel()
		}
		<-done
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the upload never reached the daemon")
	}
	return m, out
}

func awaitMsg(t *testing.T, ch <-chan tea.Msg, what string) tea.Msg {
	t.Helper()
	select {
	case msg := <-ch:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal(what)
		return nil
	}
}

func TestCapabilityErrorMidTransferCancelsIt(t *testing.T) {
	closePrompt := authCapabilitiesMsg{err: errors.New("daemon unavailable")}

	t.Run("save is cancelled and removes its temp file", func(t *testing.T) {
		m, dir, finished := startStalledSave(t)
		closePrompt.connGen = m.connGen
		m, _ = updateModel(m, closePrompt)
		require.Equal(t, inputNone, m.input.kind)

		msg := awaitMsg(t, finished, "closing the prompt did not stop the transfer")
		m, _ = updateModel(m, msg)

		assert.Nil(t, m.transfer)
		assert.Contains(t, stripANSI(m.detail.status), "cancelled")
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries, "the temp file is removed")
	})
	t.Run("upload is cancelled, frees the undo slot and refetches", func(t *testing.T) {
		m, finished := startStalledUpload(t)
		closePrompt.connGen = m.connGen
		m, _ = updateModel(m, closePrompt)
		require.Equal(t, inputNone, m.input.kind)

		msg := awaitMsg(t, finished, "closing the prompt did not stop the transfer")
		m, refetch := updateModel(m, msg)

		assert.Nil(t, m.transfer)
		assert.Contains(t, stripANSI(m.detail.status), "the file may already be attached")
		assert.NotNil(t, refetch, "the unknown outcome is refetched")
		assert.Empty(t, m.undoHistory.entries, "an upload cancelled after sending is an unknown outcome")
		undo := m.api.(*undoClient)
		assert.Empty(t, undo.pending, "the cancelled upload gave up its slot")
		attempt, err := undo.begin(t.Context(), true)
		require.NoError(t, err, "the next edit does not wait on the cancelled upload")
		attempt.complete()
	})
	t.Run("capability disabled cancels save and removes its temp file", func(t *testing.T) {
		m, dir, finished := startStalledSave(t)
		m, _ = updateModel(m, authCapabilitiesMsg{connGen: m.connGen, attachments: false})
		require.Equal(t, inputNone, m.input.kind)

		msg := awaitMsg(t, finished, "disabling the capability did not stop the save")
		m, _ = updateModel(m, msg)

		assert.Nil(t, m.transfer)
		assert.Contains(t, stripANSI(m.detail.status), "cancelled")
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries, "the temp file is removed")
	})
	t.Run("capability disabled cancels upload, frees the undo slot and refetches", func(t *testing.T) {
		m, finished := startStalledUpload(t)
		m, _ = updateModel(m, authCapabilitiesMsg{connGen: m.connGen, attachments: false})
		require.Equal(t, inputNone, m.input.kind)

		msg := awaitMsg(t, finished, "disabling the capability did not stop the upload")
		m, refetch := updateModel(m, msg)

		assert.Nil(t, m.transfer)
		assert.Contains(t, stripANSI(m.detail.status), "the file may already be attached")
		assert.NotNil(t, refetch, "the unknown outcome is refetched")
		assert.Empty(t, m.undoHistory.entries, "an upload cancelled after sending is an unknown outcome")
		undo := m.api.(*undoClient)
		assert.Empty(t, undo.pending, "the cancelled upload gave up its slot")
	})
}

func TestEscAfterAnUploadBodyWasSentReportsAnUnknownOutcome(t *testing.T) {
	m, finished := startStalledUpload(t)

	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEscape})
	m, refetch := updateModel(m, awaitMsg(t, finished, "esc did not stop the upload"))

	assert.Equal(t, inputNone, m.input.kind)
	assert.Equal(t, "upload cancelled; the file may already be attached", stripANSI(m.detail.status))
	assert.NotNil(t, refetch)
}

func TestTransferResultThatBeatsTheCancelStillReports(t *testing.T) {
	t.Run("upload success shows status and refetches", func(t *testing.T) {
		rec := &recorder{}
		m := attachmentModel(t, uploadServer(t, rec), 2048, true, tuiclient.AuthInfo{})
		src := filepath.Join(t.TempDir(), "notes.txt")
		require.NoError(t, os.WriteFile(src, []byte("hello"), 0o600))
		m, cmd := enterPath(t, m, 'U', src)
		msg := cmd()
		m, _ = updateModel(m, authCapabilitiesMsg{connGen: m.connGen, err: errors.New("daemon unavailable")})
		require.Equal(t, inputNone, m.input.kind)

		m, refetch := updateModel(m, msg)
		assert.Contains(t, stripANSI(m.detail.status), "attached file to #abc4")
		assert.NotNil(t, refetch, "the detail refetches")
	})
	t.Run("failure shows status", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			respondJSON(t, w, map[string]any{"status": 413, "error": map[string]any{"code": "attachment_too_large", "message": "too big"}})
		})
		m := attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{})
		src := filepath.Join(t.TempDir(), "notes.txt")
		require.NoError(t, os.WriteFile(src, []byte("hello"), 0o600))
		m, cmd := enterPath(t, m, 'U', src)
		msg := cmd()
		m, _ = updateModel(m, authCapabilitiesMsg{connGen: m.connGen, err: errors.New("daemon unavailable")})
		require.Equal(t, inputNone, m.input.kind)

		m, _ = updateModel(m, msg)
		assert.Contains(t, stripANSI(m.detail.status), "attachment.add failed")
		assert.Contains(t, stripANSI(m.detail.status), "attachment_too_large")
	})
}

func TestUploadUndoHistoryByWhereItFailed(t *testing.T) {
	seed := func(m Model) Model {
		m.undoHistory.entries = []undoEntry{{id: 1, uid: "01TEST-abc4"}}
		return m
	}
	t.Run("a missing file sends nothing and keeps the history", func(t *testing.T) {
		rec := &recorder{}
		m := seed(attachmentModel(t, uploadServer(t, rec), 2048, true, tuiclient.AuthInfo{}))
		m, cmd := enterPath(t, m, 'U', filepath.Join(t.TempDir(), "missing.txt"))
		m = runTransfer(t, m, cmd)

		assert.Equal(t, inputAttachmentUploadPrompt, m.input.kind, "the prompt stays open for another path")
		assert.Contains(t, m.input.err, "attachment.add failed")
		assert.Empty(t, rec.all(), "nothing reached the daemon")
		assert.Len(t, m.undoHistory.entries, 1)
		assert.Empty(t, m.api.(*undoClient).pending)
	})
	t.Run("a daemon failure after sending clears the history as unknown", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			respondJSON(t, w, map[string]any{"status": 500, "error": map[string]any{"code": "internal", "message": "boom"}})
		})
		m := seed(attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{}))
		src := filepath.Join(t.TempDir(), "notes.txt")
		require.NoError(t, os.WriteFile(src, []byte("hello"), 0o600))
		m, cmd := enterPath(t, m, 'U', src)
		m = runTransfer(t, m, cmd)

		assert.Empty(t, m.undoHistory.entries)
		assert.Equal(t, "previous action's outcome is unknown", m.undoHistory.boundary)
	})
}

func TestSavePromptShrinksALongNameBeforeTheTypedPath(t *testing.T) {
	m := attachmentModel(t, nil, 2048, true, tuiclient.AuthInfo{})
	issue := listedAttachmentsIssue(t, 2048)
	long := strings.Repeat("n", 200) + ".pdf"
	issue.Metadata.Attachments["attachment."+logAttachmentID] = []byte(
		`{"name":"` + long + `","media_type":"application/pdf","size":2048,"docbank_version":"` + attachmentVersion + `"}`)
	m.detail.issue = &issue
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	m, _ = updateModel(m, keyRune('w'))
	require.Equal(t, inputAttachmentSavePrompt, m.input.kind)
	m = typePath(t, m, "/tmp/out.pdf")

	row := renderInfoPrompt(m.input, titleBarInnerWidth(80))

	assert.LessOrEqual(t, ansi.StringWidth(row), titleBarInnerWidth(80))
	assert.Contains(t, stripANSI(row), ": /tmp/out.pdf", "the typed path stays visible")
	assert.Contains(t, stripANSI(row), "…", "the title carries the cut")
}

func TestSavingPromptHintsAtEscAndShowsCancelling(t *testing.T) {
	m, _, finished := startStalledSave(t)
	width := titleBarInnerWidth(80)
	assert.Contains(t, stripANSI(renderInfoPrompt(m.input, width)), "esc cancels")

	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyEscape})
	assert.Contains(t, stripANSI(renderInfoPrompt(m.input, width)), "cancelling")
	awaitMsg(t, finished, "esc did not stop the transfer")
}

// heldCleanupAPI is a client whose save writes a temp file beside dest, then
// on cancellation holds its cleanup until the test releases it.
type heldCleanupAPI struct {
	*tuiclient.Client
	started chan struct{}
	release chan struct{}
}

func (a heldCleanupAPI) SaveAttachment(ctx context.Context, _ int64, _, _ string, _ int64, dest string) error {
	part := dest + ".part"
	if err := os.WriteFile(part, []byte("part"), 0o600); err != nil {
		return err
	}
	close(a.started)
	<-ctx.Done()
	<-a.release
	return errors.Join(ctx.Err(), os.Remove(part))
}

func TestTransferTrackerShutdownWaitsForCleanup(t *testing.T) {
	// Everything runs in a synctest bubble: the clock never advances while
	// goroutines can still run, so shutdown's two-second bound cannot be what
	// lets it return, and synctest.Wait settles every goroutine without a sleep.
	synctest.Test(t, func(t *testing.T) {
		lifeCtx, cancelLife := context.WithCancel(t.Context())
		defer cancelLife()
		tracker := newTransferTracker(lifeCtx)
		api := heldCleanupAPI{started: make(chan struct{}), release: make(chan struct{})}
		m := attachmentModel(t, api, 2048, true, tuiclient.AuthInfo{})
		m.transfers = tracker
		m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
		dir := t.TempDir()
		m, transfer := enterPath(t, m, 'w', filepath.Join(dir, "saved"))
		require.NotNil(t, transfer)
		go transfer()
		<-api.started

		start := time.Now()
		_, quit := updateModel(m, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		assert.Zero(t, time.Since(start), "Update returned without waiting for the transfer")
		require.NotNil(t, quit)
		_, isQuit := quit().(tea.QuitMsg)
		assert.True(t, isQuit)

		// runProgram cancels lifeCtx and waits on tracker.shutdown after Run returns.
		cancelLife()
		shutDone := make(chan struct{})
		go func() {
			tracker.shutdown(transferQuitWait)
			close(shutDone)
		}()
		synctest.Wait()
		select {
		case <-shutDone:
			t.Fatal("shutdown returned while the transfer's cleanup was still held")
		default:
		}
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "the temp file is still there while cleanup is held")

		close(api.release)
		<-shutDone
		entries, err = os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries, "shutdown waited for the temp file's removal")
		assert.Zero(t, time.Since(start), "shutdown returned through its timeout, not the transfer finishing")
	})
}

func TestAttachmentRowStaysOnOneLineWhenMediaTypeHasNewline(t *testing.T) {
	m := attachmentModel(t, nil, 2048, true, tuiclient.AuthInfo{})
	issue := listedAttachmentsIssue(t, 2048)
	issue.Metadata.Attachments["attachment."+logAttachmentID] = []byte(
		`{"name":"run.log","media_type":"text/\nplain","size":12,"docbank_version":"` + attachmentVersion + `"}`)
	m.detail.issue = &issue

	lines, anchors := m.detail.detailDocumentLines(100, m.chrome())
	first, second := lines[anchors.attachments], lines[anchors.attachments+1]
	assert.Contains(t, first, "run.log")
	assert.Contains(t, first, "plain", "the row is one physical line")
	assert.Contains(t, second, "report.pdf", "the next row follows at the next line")
}

func TestAttachmentCursorFollowsTheAttachmentAcrossRefetch(t *testing.T) {
	m := attachmentModel(t, nil, 2048, true, tuiclient.AuthInfo{})
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	m, _ = updateModel(m, keyRune('j'))
	require.Equal(t, "report.pdf", func() string { r, _ := m.detail.focusedAttachment(); return r.Ref.Name }())

	grown := listedAttachmentsIssue(t, 2048)
	grown.Metadata.Attachments["attachment."+newAttachmentID] = []byte(
		`{"name":"new.txt","media_type":"text/plain","size":1,"docbank_version":"` + attachmentVersion + `"}`)
	m.detail = m.detail.applyFetched(detailFetchedMsg{gen: m.detail.gen, issue: &grown})

	row, ok := m.detail.focusedAttachment()
	require.True(t, ok)
	assert.Equal(t, "report.pdf", row.Ref.Name, "an earlier row appearing does not move the selection")

	m, _ = updateModel(m, keyRune('w'))
	assert.Contains(t, m.input.title, "report.pdf", "the save prompt names the file")
}

func TestSearchCancelRestoresTheAttachmentCursor(t *testing.T) {
	m := attachmentModel(t, tuiclient.NewClient("http://daemon.example", nil), 2048, true, tuiclient.AuthInfo{})
	m.scope = scope{projectID: 7, projectName: "kata"}
	m.list.issues = []tuiclient.Issue{*m.detail.issue}
	m.list.cursor = 0
	m.list.selectedUID = m.detail.issue.UID
	m.list.selectedProjectID = 7
	m.detail.detailFocus = focusAttachments
	m.detail.attachmentCursor = 1
	snapshot := cloneDetailModel(m.detail)
	m.detail.attachmentCursor = 0
	m.detail.detailFocus = focusActivity

	m, _ = m.restoreSearchDetailIfNeeded(&snapshot, nil)

	assert.Equal(t, focusAttachments, m.detail.detailFocus)
	assert.Equal(t, 1, m.detail.attachmentCursor)
}

func TestTabVisitsAttachmentsBeforeChildrenWithoutActivity(t *testing.T) {
	m := attachmentModel(t, nil, 2048, true, tuiclient.AuthInfo{})
	m.detail.children = []tuiclient.Issue{{ProjectID: 7, UID: "01TEST-ccc3", ShortID: "ccc3", Title: "child", Status: "open"}}
	require.False(t, m.detail.hasActivity())

	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	assert.Equal(t, focusAttachments, m.detail.detailFocus)
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	assert.Equal(t, focusChildren, m.detail.detailFocus)
}

func TestUnlinkConfirmClosesWhenPermissionIsLost(t *testing.T) {
	readOnlyScoped := tuiclient.AuthInfo{
		Kind:           "db_token",
		Scope:          &api.TokenScopeOut{Kind: "issue_subtree", ProjectUID: "01HZNQ7VFPK1XGD8R5MABCD4EX", RootIssueUID: "01HZNQ7VFPK1XGD8R5MABCD5YZ"},
		AllowedActions: []string{"issue.read"},
	}
	open := func(t *testing.T, rec *recorder) Model {
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			rec.record(r)
			respondJSON(t, w, map[string]any{"changed": true})
		})
		m := attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{})
		m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
		m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyDelete})
		require.Equal(t, modalUnlinkAttachment, m.modal)
		return m
	}

	t.Run("read-only scoped credentials", func(t *testing.T) {
		m := open(t, &recorder{})
		m, _ = updateModel(m, authCapabilitiesMsg{connGen: m.connGen, auth: readOnlyScoped, attachments: true})
		assert.Equal(t, modalNone, m.modal)
		assert.Nil(t, m.unlinkPrompt)
	})
	t.Run("capability error", func(t *testing.T) {
		m := open(t, &recorder{})
		m, _ = updateModel(m, authCapabilitiesMsg{connGen: m.connGen, err: errors.New("daemon unavailable")})
		assert.Equal(t, modalNone, m.modal)
		assert.Nil(t, m.unlinkPrompt)
	})
	t.Run("confirm rechecks permission", func(t *testing.T) {
		rec := &recorder{}
		m := open(t, rec)
		m.issueScoped = true
		m, cmd := updateModel(m, keyRune('y'))
		assert.Nil(t, cmd)
		assert.Empty(t, rec.all())
		assert.Contains(t, stripANSI(m.detail.status), "attachment.unlink failed")
	})
	t.Run("daemon switch", func(t *testing.T) {
		m := open(t, &recorder{})
		m, _ = m.installDaemonConnection(daemonConnection{api: tuiclient.NewClient("http://other.example", nil)})
		assert.Nil(t, m.unlinkPrompt)
		assert.Equal(t, modalNone, m.modal)
	})
}

func TestAttachmentsSectionDisappearsWhenCapabilityTurnsOff(t *testing.T) {
	t.Run("daemon switch", func(t *testing.T) {
		m := attachmentModel(t, nil, 2048, true, tuiclient.AuthInfo{})
		require.Contains(t, stripANSI(m.detail.View(100, 30, m.chrome())), "Attachments")
		issue := listedAttachmentsIssue(t, 2048)
		m, _ = m.installDaemonConnection(daemonConnection{api: tuiclient.NewClient("http://other.example", nil)})
		m.detail.issue = &issue
		m, _ = updateModel(m, tea.WindowSizeMsg{Width: 100, Height: 30})
		assert.False(t, m.detail.attachmentsEnabled)
		assert.NotContains(t, stripANSI(m.detail.View(100, 30, m.chrome())), "Attachments")
	})
	t.Run("capability error", func(t *testing.T) {
		m := attachmentModel(t, nil, 2048, true, tuiclient.AuthInfo{})
		m, _ = updateModel(m, authCapabilitiesMsg{connGen: m.connGen, err: errors.New("daemon unavailable")})
		assert.False(t, m.detail.attachmentsEnabled)
		assert.NotContains(t, stripANSI(m.detail.View(100, 30, m.chrome())), "Attachments")
	})
}

func TestUploadLongEscapedFilename(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Windows paths use backslashes as separators")
	}
	t.Chdir(t.TempDir())
	name := strings.Repeat("part ", 45) + "file"
	require.NoError(t, os.WriteFile(name, []byte("hello"), 0o600))
	rec := &recorder{}
	m := attachmentModel(t, uploadServer(t, rec), 2048, true, tuiclient.AuthInfo{})
	m, cmd := enterPath(t, m, 'U', strings.ReplaceAll(name, " ", `\ `))
	m = runTransfer(t, m, cmd)
	require.Len(t, rec.all(), 1, m.input.err)
	assert.Equal(t, "hello", string(rec.all()[0].body))
}

func TestUploadPreservesLiteralPathOnLookupError(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Windows paths use backslashes as separators")
	}
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("files", 0o700))
	require.NoError(t, os.WriteFile("files/notes.txt", []byte("wrong"), 0o600))
	require.NoError(t, os.WriteFile(`fi\les`, nil, 0o600))
	require.NoError(t, os.Symlink(`fil\es`, `fil\es`))
	for _, path := range []string{`fi\les/notes.txt`, `fil\es/notes.txt`} {
		rec := &recorder{}
		m := attachmentModel(t, uploadServer(t, rec), 2048, true, tuiclient.AuthInfo{})
		m, cmd := enterPath(t, m, 'U', path)
		m = runTransfer(t, m, cmd)
		assert.Empty(t, rec.all(), path)
		assert.Contains(t, m.input.err, "attachment.add failed", path)
	}
}

func TestAttachmentPromptPathForms(t *testing.T) {
	src := func(t *testing.T, dir, name string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("hello"), 0o600))
	}
	upload := func(t *testing.T, path string) (Model, *recorder) {
		t.Helper()
		rec := &recorder{}
		m := attachmentModel(t, uploadServer(t, rec), 2048, true, tuiclient.AuthInfo{})
		m, cmd := enterPath(t, m, 'U', path)
		if cmd == nil {
			return m, rec
		}
		return runTransfer(t, m, cmd), rec
	}

	t.Run("dropped file", func(t *testing.T) {
		dir := t.TempDir()
		src(t, dir, "Sam's Screen Shot.png")
		path := filepath.Join(dir, "Sam's Screen Shot.png")
		forms := []string{` "` + path + `"`, `"` + path + `" `, "'" + strings.ReplaceAll(path, "'", `'\''`) + "' "}
		if filepath.Separator != '\\' {
			forms = append(forms, strings.NewReplacer(" ", `\ `, "'", `\'`).Replace(path)+" ")
		}
		for _, form := range forms {
			m, rec := upload(t, form)
			require.Len(t, rec.all(), 1, "%q: %s", form, m.input.err)
			assert.Equal(t, "hello", string(rec.all()[0].body))
		}
	})
	for _, tc := range []struct{ name, input, want, other string }{
		{"terminal space", "notes.txt ", "notes.txt", "notes.txt "},
		{"leading em space", " \u2003notes.txt", "\u2003notes.txt", "notes.txt"},
		{"trailing em space", "notes.txt\u2003 ", "notes.txt\u2003", "notes.txt"},
		{"escaped backslash", `notes.txt\\ `, `notes.txt\\`, `notes.txt\`},
		{"quoted literal with terminal space", "'notes.txt' ", "'notes.txt'", "notes.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if filepath.Separator == '\\' && (tc.name == "terminal space" || tc.name == "escaped backslash") {
				t.Skip("Windows ignores trailing spaces and uses backslashes as separators")
			}
			t.Chdir(t.TempDir())
			src(t, ".", tc.want)
			require.NoError(t, os.WriteFile(tc.other, []byte("wrong"), 0o600))
			m, rec := upload(t, tc.input)
			require.Len(t, rec.all(), 1, m.input.err)
			assert.Equal(t, "hello", string(rec.all()[0].body))
		})
	}
	t.Run("pasted nonbreaking spaces", func(t *testing.T) {
		dir := t.TempDir()
		src(t, dir, "notes.txt")
		m, rec := upload(t, "\u00a0"+filepath.Join(dir, "notes.txt")+"\u00a0")
		require.Len(t, rec.all(), 1, m.input.err)
		assert.Equal(t, "hello", string(rec.all()[0].body))
	})
	t.Run("literal backslash in dropped directory", func(t *testing.T) {
		if filepath.Separator == '\\' {
			t.Skip("Windows paths use backslashes as separators")
		}
		dir := t.TempDir()
		literal, decoded := filepath.Join(dir, `w\x`), filepath.Join(dir, "wx")
		require.NoError(t, os.Mkdir(literal, 0o700))
		require.NoError(t, os.Mkdir(decoded, 0o700))
		src(t, literal, "notes.txt")
		require.NoError(t, os.WriteFile(filepath.Join(decoded, "notes.txt"), []byte("wrong"), 0o600))
		m, rec := upload(t, filepath.Join(literal, "notes.txt")+" ")
		require.Len(t, rec.all(), 1, m.input.err)
		assert.Equal(t, "hello", string(rec.all()[0].body))
	})
	t.Run("separate quoted paths", func(t *testing.T) {
		t.Chdir(t.TempDir())
		for _, form := range []string{`'a' 'b'`, `"a" "b"`} {
			if filepath.Separator == '\\' && form[0] == '"' {
				continue
			}
			src(t, ".", form[1:len(form)-1])
			m, rec := upload(t, form)
			assert.Empty(t, rec.all(), form)
			assert.Contains(t, m.input.err, "attachment.add failed", form)
		}
	})
	t.Run("escaped slash after tilde", func(t *testing.T) {
		if filepath.Separator == '\\' {
			t.Skip("Windows paths use backslashes as separators")
		}
		home := setHome(t)
		t.Chdir(t.TempDir())
		require.NoError(t, os.Mkdir("~", 0o700))
		src(t, "~", "notes.txt")
		require.NoError(t, os.WriteFile(filepath.Join(home, "notes.txt"), []byte("wrong"), 0o600))
		m, rec := upload(t, `~\/notes.txt`)
		require.Len(t, rec.all(), 1, m.input.err)
		assert.Equal(t, "hello", string(rec.all()[0].body))
	})
	t.Run("permission denied on literal path", func(t *testing.T) {
		if filepath.Separator == '\\' {
			t.Skip("Windows paths use backslashes as separators")
		}
		t.Chdir(t.TempDir())
		require.NoError(t, os.Mkdir("private files", 0o700))
		src(t, "private files", "notes.txt")
		dir := `private\ files`
		require.NoError(t, os.Mkdir(dir, 0o600))
		path := filepath.Join(dir, "notes.txt")
		if _, err := os.Stat(path); !errors.Is(err, os.ErrPermission) {
			t.Skip("directory search permissions aren't enforced")
		}
		m, rec := upload(t, path)
		assert.Empty(t, rec.all(), path)
		assert.Contains(t, m.input.err, "permission denied", path)
	})
	t.Run("escaped trailing space", func(t *testing.T) {
		if filepath.Separator == '\\' {
			t.Skip("Windows paths use backslashes as separators")
		}
		dir := t.TempDir()
		t.Chdir(dir)
		src(t, dir, "notes.txt ")
		require.NoError(t, os.WriteFile(`notes.txt\`, []byte("wrong"), 0o600))
		for _, form := range []string{`notes.txt\ `, `notes.txt\  `} {
			m, rec := upload(t, form)
			require.Len(t, rec.all(), 1, m.input.err)
			assert.Equal(t, "hello", string(rec.all()[0].body))
		}
	})
	t.Run("literal filename takes precedence", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		src(t, dir, "'notes.txt'")
		m, rec := upload(t, "'notes.txt'")
		require.Len(t, rec.all(), 1, m.input.err)
		assert.Equal(t, "hello", string(rec.all()[0].body))
	})
	t.Run("broken literal symlink", func(t *testing.T) {
		if filepath.Separator == '\\' {
			t.Skip("creating symlinks may require privileges on Windows")
		}
		t.Chdir(t.TempDir())
		src(t, ".", "notes.txt")
		path := "'notes.txt'"
		require.NoError(t, os.Symlink("missing", path))
		m, rec := upload(t, path)
		assert.Empty(t, rec.all(), path)
		assert.Contains(t, m.input.err, "attachment.add failed", path)
	})
	t.Run("backslash in home directory", func(t *testing.T) {
		if filepath.Separator == '\\' {
			t.Skip("Windows paths use backslashes as separators")
		}
		dir := t.TempDir()
		home := filepath.Join(dir, "a\\b")
		require.NoError(t, os.Mkdir(home, 0o700))
		t.Setenv("HOME", home)
		require.NoError(t, os.Mkdir(filepath.Join(dir, "ab"), 0o700))
		src(t, filepath.Join(dir, "ab"), "notes.txt")
		m, rec := upload(t, "~/notes.txt")
		assert.Empty(t, rec.all())
		assert.Contains(t, m.input.err, "attachment.add failed")
		src(t, home, "Screen Shot.png")
		m, rec = upload(t, "~/Screen\\ Shot.png")
		require.Len(t, rec.all(), 1, m.input.err)
		assert.Equal(t, "hello", string(rec.all()[0].body))
	})
	t.Run("home relative", func(t *testing.T) {
		home := setHome(t)
		src(t, home, "home.txt")
		m, rec := upload(t, "~/home.txt")
		require.Len(t, rec.all(), 1)
		assert.Contains(t, rec.all()[0].query, "name=home.txt")
		assert.Equal(t, inputNone, m.input.kind, m.input.err)
	})
	t.Run("relative to the working directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		src(t, dir, "rel.txt")
		m, rec := upload(t, "rel.txt")
		require.Len(t, rec.all(), 1)
		assert.Equal(t, "hello", string(rec.all()[0].body))
		assert.Equal(t, inputNone, m.input.kind, m.input.err)
	})
	t.Run("empty path", func(t *testing.T) {
		m, rec := upload(t, "   ")
		assert.Equal(t, inputNone, m.input.kind)
		assert.Empty(t, rec.all())
	})
	t.Run("missing file", func(t *testing.T) {
		m, rec := upload(t, filepath.Join(t.TempDir(), "absent.txt"))
		assert.Equal(t, inputAttachmentUploadPrompt, m.input.kind)
		assert.Contains(t, m.input.err, "attachment.add failed")
		assert.Empty(t, rec.all())
	})
	t.Run("directory", func(t *testing.T) {
		m, rec := upload(t, t.TempDir())
		assert.Equal(t, inputAttachmentUploadPrompt, m.input.kind)
		assert.Contains(t, m.input.err, "not a regular file")
		assert.Empty(t, rec.all())
	})
}

func TestUnlinkRevisionConflictShowsOnTheStatusLine(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPreconditionFailed)
		respondJSON(t, w, map[string]any{"status": 412, "error": map[string]any{"code": "revision_conflict", "message": "issue changed"}})
	})
	m := attachmentModel(t, c, 2048, true, tuiclient.AuthInfo{})
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyTab})
	m, _ = updateModel(m, tea.KeyPressMsg{Code: tea.KeyDelete})
	m, cmd := updateModel(m, keyRune('y'))
	m = runTransfer(t, m, cmd)

	assert.Equal(t, inputNone, m.input.kind)
	assert.Contains(t, stripANSI(m.detail.status), "attachment.unlink failed")
	assert.Contains(t, stripANSI(m.detail.status), "revision_conflict")
}

func TestUploadKeyRetriesCapabilityDiscoveryWhenUnknown(t *testing.T) {
	rec := &recorder{}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		respondJSON(t, w, map[string]any{
			"instance_uid":        "01INST00000000000000000001",
			"web_ui_capabilities": map[string]any{"attachments": true, "writable": true, "updates": "sse", "actor_policy": "x"},
		})
	})
	m := attachmentModel(t, c, 2048, false, tuiclient.AuthInfo{})
	// Simulate a timed-out startup capability probe: capabilities are required
	// but not yet known.
	m, _ = updateModel(m, authCapabilitiesMsg{connGen: m.connGen, err: errors.New("timeout")})
	require.True(t, m.authCapabilitiesRequired)
	require.False(t, m.authCapabilitiesReady)
	require.False(t, m.attachmentsEnabled)

	m, cmd := updateModel(m, keyRune('U'))
	require.NotNil(t, cmd, "pressing U while permissions are unknown should retry capability discovery")
	require.NotNil(t, m.toast)
	assert.Contains(t, m.toast.text, "Checking daemon permissions")

	// Run the batched fetch command and deliver the refreshed capabilities.
	batch, ok := cmd().(tea.BatchMsg)
	require.True(t, ok)
	var capMsg tea.Msg
	for _, sub := range batch {
		if sub == nil {
			continue
		}
		if msg, isCap := sub().(authCapabilitiesMsg); isCap {
			capMsg = msg
			break
		}
	}
	require.NotNil(t, capMsg, "capability retry should invoke GetInstance")
	require.Len(t, rec.all(), 1)
	assert.Equal(t, "/api/v1/instance", rec.all()[0].path)

	m, _ = updateModel(m, capMsg)
	assert.True(t, m.attachmentsEnabled)
	m, _ = updateModel(m, keyRune('U'))
	assert.Equal(t, inputAttachmentUploadPrompt, m.input.kind)

	// Once capabilities explicitly disable attachments, U stays inert and does
	// not trigger another capability probe.
	m, _ = updateModel(m, authCapabilitiesMsg{connGen: m.connGen, attachments: false})
	m.toast = nil
	m, cmd = updateModel(m, keyRune('U'))
	assert.Nil(t, cmd)
	assert.Nil(t, m.toast)
	assert.Equal(t, inputNone, m.input.kind)
}
