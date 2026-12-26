package tui

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/tui/tuiclient"
)

// attachmentRows lists the issue's valid attachment references for the
// Attachments section. It is empty while the daemon does not offer
// attachments, so every consumer treats the section as absent.
func (dm detailModel) attachmentRows() []tuiclient.CloseAttachment {
	if !dm.attachmentsEnabled || dm.issue == nil {
		return nil
	}
	return dm.issue.Attachments()
}

// HasAttachments reports whether the section has a row, stopping at the first
// valid reference instead of building and sorting the whole list.
func (dm detailModel) HasAttachments() bool {
	if !dm.attachmentsEnabled || dm.issue == nil {
		return false
	}
	return dm.issue.HasAttachments()
}

// selectedAttachmentID is the ID of the row under the cursor, "" when the
// section has none.
func (dm detailModel) selectedAttachmentID() string {
	rows := dm.attachmentRows()
	if len(rows) == 0 {
		return ""
	}
	return rows[clampInt(dm.attachmentCursor, 0, len(rows)-1)].ID
}

// keepAttachmentCursor moves the cursor to the row with the given ID, as the
// comments tab keeps its selection by UID across a refetch. When the row is
// gone the cursor keeps its index, clamped to the remaining rows.
func (dm detailModel) keepAttachmentCursor(id string) detailModel {
	if id != "" {
		if i := slices.IndexFunc(dm.attachmentRows(), func(r tuiclient.CloseAttachment) bool { return r.ID == id }); i >= 0 {
			dm.attachmentCursor = i
		}
	}
	return dm.clampAttachmentFocus()
}

// withAttachmentsEnabled applies the daemon capability and drops focus that
// would otherwise rest on a section that no longer exists.
func (dm detailModel) withAttachmentsEnabled(on bool) detailModel {
	dm.attachmentsEnabled = on
	return dm.clampAttachmentFocus()
}

// clampAttachmentFocus keeps the cursor on a row after a refetch, and moves
// focus off the section when its last row is gone.
func (dm detailModel) clampAttachmentFocus() detailModel {
	rows := dm.attachmentRows()
	if len(rows) == 0 {
		dm.attachmentCursor = 0
		if dm.detailFocus == focusAttachments {
			dm.detailFocus = focusActivity
		}
		return dm
	}
	dm.attachmentCursor = clampInt(dm.attachmentCursor, 0, len(rows)-1)
	return dm
}

// focusedAttachment is the row under the cursor while the section has focus.
func (dm detailModel) focusedAttachment() (tuiclient.CloseAttachment, bool) {
	if dm.detailFocus != focusAttachments {
		return tuiclient.CloseAttachment{}, false
	}
	rows := dm.attachmentRows()
	if len(rows) == 0 {
		return tuiclient.CloseAttachment{}, false
	}
	return rows[clampInt(dm.attachmentCursor, 0, len(rows)-1)], true
}

// renderAttachmentsFull draws one row per attachment: name, media type, size.
func (dm detailModel) renderAttachmentsFull(rows []tuiclient.CloseAttachment, width int) string {
	const (
		markerW = 2
		typeW   = 28
		sizeW   = 10
	)
	nameW := max(width-markerW-typeW-sizeW, 12)
	cursor := clampInt(dm.attachmentCursor, 0, len(rows)-1)
	lines := make([]string, 0, len(rows))
	for i, row := range rows {
		selected := i == cursor && dm.detailFocus == focusAttachments
		marker := " "
		if selected {
			marker = ">"
		}
		line := strings.Join([]string{
			padToWidth(marker, markerW),
			padToWidth(truncate(sanitizeForLine(row.Ref.Name), nameW-1), nameW),
			padToWidth(truncate(sanitizeForLine(row.Ref.MediaType), typeW-1), typeW),
			padToWidth(formatAttachmentSize(row.Ref.Size), sizeW),
		}, "")
		switch {
		case selected:
			line = selectedStyle.Render(padToWidth(line, width))
		case i%2 == 1:
			line = altRowStyle.Render(padToWidth(line, width))
		default:
			line = normalRowStyle.Render(padToWidth(line, width))
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// formatAttachmentSize renders a byte count with binary units.
func formatAttachmentSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, suffix := float64(n), "KiB"
	value /= unit
	for _, next := range []string{"MiB", "GiB", "TiB"} {
		if value < unit {
			break
		}
		value /= unit
		suffix = next
	}
	return fmt.Sprintf("%.1f %s", value, suffix)
}

// Windows can report an invalid name for a quoted path instead of a missing file.
func keepLiteralUploadPath(path string) bool {
	_, err := os.Lstat(path)
	return err == nil || errors.Is(err, fs.ErrPermission) || (filepath.Separator != '\\' && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENAMETOOLONG))
}

func trimUploadPath(raw string) string {
	raw = strings.TrimLeft(raw, " ")
	path := strings.TrimRight(raw, " ")
	// On Unix, an odd run of backslashes protects the first trailing space.
	if filepath.Separator != '\\' && len(path) < len(raw) && (len(path)-len(strings.TrimRight(path, `\`)))%2 != 0 {
		return raw[:len(path)+1]
	}
	return path
}

// An existing file wins over terminal quoting and non-ASCII space trimming.
func expandPromptPath(raw string) (string, error) {
	trimmed := trimUploadPath(raw)
	switch path, err := expandHome(trimmed); {
	case err != nil || keepLiteralUploadPath(path):
		return path, err
	case strings.TrimFunc(trimmed, isNonASCIISpace) != trimmed:
		return expandPromptPath(strings.TrimFunc(trimmed, isNonASCIISpace))
	case path != trimmed:
		return expandHome(decodeUploadPath(trimmed))
	}
	return decodeUploadPath(trimmed), nil
}

func isNonASCIISpace(r rune) bool { return r != ' ' && unicode.IsSpace(r) }

func decodeUploadPath(path string) string {
	switch quoted := len(path) >= 2 && path[0] == path[len(path)-1] && strings.IndexByte(`'"`, path[0]) >= 0; {
	case quoted && path[0] == '\'' && !strings.Contains(strings.ReplaceAll(path[1:len(path)-1], `'\''`, ""), "'"):
		return strings.ReplaceAll(path[1:len(path)-1], `'\''`, "'")
	case quoted && path[0] == '"' && !strings.Contains(path[1:len(path)-1], `"`):
		return path[1 : len(path)-1]
	case filepath.Separator != '\\' && !quoted:
		var b strings.Builder
		for i := 0; i < len(path); i++ {
			if path[i] == '\\' && i+1 < len(path) {
				i++
			}
			b.WriteByte(path[i])
		}
		path = b.String()
	}
	return path
}

func expandHome(raw string) (string, error) {
	if raw != "~" && !strings.HasPrefix(raw, "~/") && !strings.HasPrefix(raw, "~"+string(filepath.Separator)) {
		return raw, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(raw, "~")), nil
}

// dispatchAttachmentPrompt runs the transfer a committed path prompt asks for.
// The result returns as a mutationDoneMsg so the prompt's response routing and
// the detail's status and refetch apply as for any other mutation.
func (dm detailModel) dispatchAttachmentPrompt(
	ctx context.Context, api detailAPI, kind inputKind, target formTarget, buf string,
) tea.Cmd {
	if dm.issue == nil {
		return nil
	}
	pid, ref, actor, gen := dm.scopePID, dm.issue.ShortID, dm.actor, dm.gen
	done := func(kind string, resp *tuiclient.MutationResp, err error) tea.Msg {
		if err != nil && errors.Is(ctx.Err(), context.Canceled) {
			err = context.Canceled
		}
		return mutationDoneMsg{origin: "detail", gen: gen, kind: kind, resp: resp, err: err}
	}
	transfer, ok := api.(attachmentAPI)
	switch kind {
	case inputAttachmentUploadPrompt:
		return func() tea.Msg {
			if !ok {
				return done("attachment.add", nil, errors.New("connected client cannot upload attachments"))
			}
			path, pathErr := expandPromptPath(buf)
			if pathErr != nil {
				return done("attachment.add", nil, pathErr)
			}
			resp, err := transfer.UploadAttachment(ctx, pid, ref, actor, path)
			return done("attachment.add", resp, err)
		}
	case inputAttachmentSavePrompt:
		path, pathErr := expandHome(buf)
		var entry metadata.Attachment
		var found bool
		if dm.issue != nil {
			entry, found = dm.issue.AttachmentRefs()[target.attachmentID]
		}
		return func() tea.Msg {
			switch {
			case !ok:
				return done("attachment.save", nil, errors.New("connected client cannot save attachments"))
			case pathErr != nil:
				return done("attachment.save", nil, pathErr)
			case !found:
				return done("attachment.save", nil, errors.New("attachment is no longer on this issue"))
			}
			return done("attachment.save", nil, transfer.SaveAttachment(ctx, pid, ref, target.attachmentID, entry.Size, path))
		}
	}
	return nil
}

// unlinkPrompt is the pending confirmation to clear an attachment reference.
type unlinkPrompt struct {
	target   formTarget
	id       string
	name     string
	revision int64
}

// routeAttachmentKey handles the three attachment keys. Upload works anywhere
// in the issue detail; save and unlink need the focused attachment row.
func (m Model) routeAttachmentKey(msg tea.KeyPressMsg) (Model, tea.Cmd, bool) {
	if !m.attachmentsEnabled || !m.detailIsActive() || m.detail.issue == nil {
		return m, nil, false
	}
	switch {
	case m.keymap.UploadAttachment.matches(msg):
		m.detail.status = ""
		return m.openAttachmentPrompt(inputAttachmentUploadPrompt, "", ""), nil, true
	case m.keymap.SaveAttachment.matches(msg):
		entry, ok := m.detail.focusedAttachment()
		if !ok {
			return m, nil, false
		}
		m.detail.status = ""
		return m.openAttachmentPrompt(inputAttachmentSavePrompt, entry.ID, entry.Ref.Name), nil, true
	case m.keymap.UnlinkAttachment.matches(msg):
		entry, ok := m.detail.focusedAttachment()
		if !ok {
			return m, nil, false
		}
		m.detail.status = ""
		target, _, _ := m.activeIssueTarget()
		m.unlinkPrompt = &unlinkPrompt{target: target, id: entry.ID, name: entry.Ref.Name, revision: m.detail.issue.Revision}
		m.modal = modalUnlinkAttachment
		return m, nil, true
	}
	return m, nil, false
}

func (m Model) openAttachmentPrompt(kind inputKind, attachmentID, name string) Model {
	target := m.panelPromptTarget()
	target.attachmentID = attachmentID
	m.input = newPanelPrompt(kind, target)
	if kind == inputAttachmentSavePrompt {
		m.input.title = fmt.Sprintf("save %s to (path)", sanitizeForLine(name))
	}
	m.nextFormGen++
	m.input.formGen = m.nextFormGen
	return m
}

// confirmUnlinkAttachment clears the reference the user confirmed.
func (m Model) confirmUnlinkAttachment() (Model, tea.Cmd) {
	prompt := m.unlinkPrompt
	m.modal, m.unlinkPrompt = modalNone, nil
	if prompt == nil {
		return m, nil
	}
	if !m.attachmentsEnabled || !m.mutationAllowed(true) {
		m.detail.status = errorStyle.Render("attachment.unlink failed: not permitted for this credential")
		return m, nil
	}
	apiClient, actor := m.api, m.detail.actor
	return m, withConnGen(func() tea.Msg {
		done := func(resp *tuiclient.MutationResp, err error) tea.Msg {
			return mutationDoneMsg{origin: prompt.target.origin, gen: prompt.target.detailGen, kind: "attachment.unlink", resp: resp, err: err}
		}
		writer, ok := apiClient.(attachmentAPI)
		if !ok {
			return done(nil, errors.New("connected client cannot unlink attachments"))
		}
		ctx, cancel := tuiclient.RequestContext(writer)
		defer cancel()
		resp, err := writer.UnlinkAttachment(ctx, prompt.target.projectID, prompt.target.issueShortID, prompt.id, actor, prompt.revision)
		return done(resp, err)
	}, m.connGen)
}

// closeUnlinkConfirm drops a pending unlink confirmation, as a permission or
// capability change drops the open prompt and the move form.
func (m Model) closeUnlinkConfirm() Model {
	if m.modal == modalUnlinkAttachment {
		m.modal = modalNone
	}
	m.unlinkPrompt = nil
	return m
}

func (m Model) cancelUnlinkAttachment() Model {
	m.modal, m.unlinkPrompt = modalNone, nil
	return m
}

// renderUnlinkAttachmentModal asks before an attachment reference is cleared.
func renderUnlinkAttachmentModal(prompt *unlinkPrompt) string {
	if prompt == nil {
		return ""
	}
	body := strings.Join([]string{
		fmt.Sprintf("Unlink %s?", sanitizeForLine(prompt.name)),
		"",
		"The issue stops listing this attachment.",
		"The stored file is kept.",
	}, "\n")
	return modalBoxStyle.Render(body)
}

// attachmentTransfer is the upload or save a path prompt started. The model
// keeps it until the result arrives, so esc and prompt closes can cancel it.
type attachmentTransfer struct {
	formGen int64
	cancel  context.CancelFunc
}

// transferQuitWait bounds how long quitting waits for a cancelled transfer to
// clean up.
const transferQuitWait = 2 * time.Second

// transferTracker ties attachment transfers to the program's lifetime. Run
// owns one and holds it by pointer, so every Model copy shares it. A nil
// tracker means no tracking: transfers then run under context.Background().
type transferTracker struct {
	ctx context.Context
	wg  sync.WaitGroup
}

// newTransferTracker returns a tracker whose transfers stop when parent ends,
// as SIGTERM ends the context Run was given.
func newTransferTracker(parent context.Context) *transferTracker {
	return &transferTracker{ctx: parent}
}

// begin derives a transfer context and registers the transfer; the returned
// func releases it once the transfer's cleanup has run. begin runs on the
// Update goroutine, which has stopped by the time shutdown waits.
func (t *transferTracker) begin() (context.Context, context.CancelFunc, func()) {
	if t == nil {
		ctx, cancel := context.WithCancel(context.Background())
		return ctx, cancel, func() {}
	}
	ctx, cancel := context.WithCancel(t.ctx)
	t.wg.Add(1)
	return ctx, cancel, t.wg.Done
}

// shutdown waits, for at most limit, for registered transfers to finish their
// cleanup. It does not cancel them: Run's context ending does.
func (t *transferTracker) shutdown(limit time.Duration) {
	if t == nil {
		return
	}
	idle := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(idle)
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-idle:
	case <-timer.C:
	}
}

func isAttachmentPrompt(kind inputKind) bool {
	return kind == inputAttachmentUploadPrompt || kind == inputAttachmentSavePrompt
}

// commitAttachmentPrompt starts the transfer a committed path prompt asks for.
// The prompt stays open and saving; esc cancels the transfer.
func (m Model) commitAttachmentPrompt(path string) (Model, tea.Cmd) {
	ctx, cancel, release := m.transfers.begin()
	cmd := m.detail.dispatchAttachmentPrompt(ctx, m.api, m.input.kind, m.input.target, path)
	if cmd == nil {
		cancel()
		release()
		m.input = inputState{}
		return m, nil
	}
	formGen := m.input.formGen
	transfer := &attachmentTransfer{formGen: formGen, cancel: cancel}
	m.transfer = transfer
	m.input.saving = true
	m.input.err = ""
	return m, withConnGen(func() tea.Msg {
		defer release()
		defer cancel()
		mut := cmd().(mutationDoneMsg)
		mut.origin = "form"
		mut.formGen = formGen
		return mut
	}, m.connGen)
}

// routeTransferKey handles a key while an attachment prompt waits on its
// transfer: esc cancels it, ctrl+c and the quit key leave the program.
func (m Model) routeTransferKey(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	switch {
	case msg.String() == "esc":
		if m.transfer != nil {
			m.transfer.cancel()
		}
		m.input.err = "cancelling…"
	case msg.String() == "ctrl+c":
		return m, m.quitCmd()
	case m.keymap.Quit.matches(msg):
		if m.opts.SkipQuitConfirm {
			return m, m.quitCmd()
		}
		m.modal = modalQuitConfirm
	}
	return m, nil
}

// quitCmd cancels detail reads and quits the program. When the program returns
// (by quit key or SIGTERM), runProgram cancels any running attachment transfer
// and waits, bounded, for its cleanup through the transferTracker.
func (m Model) quitCmd() tea.Cmd {
	m.detail.cancelReads()
	return tea.Quit
}

// cancelOrphanedTransfer ties a transfer to its prompt: whichever way the
// prompt closed (esc, credential expiry, capability change, scope change), the
// transfer stops.
func (m Model) cancelOrphanedTransfer() {
	t := m.transfer
	if t != nil && (!isAttachmentPrompt(m.input.kind) || m.input.formGen != t.formGen) {
		t.cancel()
	}
}

// routeAttachmentTransferResult delivers an upload or save result. A result
// still arrives after its prompt closed, because closing cancels the transfer
// and the command reports how it ended; a transfer that finished just before
// the cancel also arrives that way. Those reach the detail status line, and an
// upload still refetches.
func (m Model) routeAttachmentTransferResult(mut mutationDoneMsg) (tea.Model, tea.Cmd) {
	if m.transfer != nil && m.transfer.formGen == mut.formGen {
		m.transfer = nil
	}
	cancelled := errors.Is(mut.err, context.Canceled)
	promptOpen := isAttachmentPrompt(m.input.kind) && m.input.formGen == mut.formGen
	if promptOpen && !cancelled {
		return m.routeFormMutation(mut)
	}
	if promptOpen {
		m.input = inputState{}
	}
	if !cancelled {
		mut.origin = "detail"
		return m.routeMutation(mut)
	}
	if mut.gen != m.detail.gen {
		return m, nil
	}
	if mut.kind == "attachment.add" {
		// The body may have been fully sent before the cancel, so the daemon
		// may still have attached the file: the outcome is unknown.
		m.detail.status = "upload cancelled; the file may already be attached"
		return m, withConnGen(m.detail.refetch(m.api), m.connGen)
	}
	m.detail.status = "attachment transfer cancelled"
	return m, nil
}
