package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/kata/internal/metadata"
)

// attachmentRows lists the issue's valid attachment references for the
// Attachments section. It is empty while the daemon does not offer
// attachments, so every consumer treats the section as absent.
func (dm detailModel) attachmentRows() []closeAttachment {
	if !dm.attachmentsEnabled || dm.issue == nil {
		return nil
	}
	return dm.issue.attachments()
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
func (dm detailModel) focusedAttachment() (closeAttachment, bool) {
	if dm.detailFocus != focusAttachments {
		return closeAttachment{}, false
	}
	rows := dm.attachmentRows()
	if len(rows) == 0 {
		return closeAttachment{}, false
	}
	return rows[clampInt(dm.attachmentCursor, 0, len(rows)-1)], true
}

// renderAttachmentsFull draws one row per attachment: name, media type, size.
func (dm detailModel) renderAttachmentsFull(rows []closeAttachment, width int) string {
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
			padToWidth(truncate(sanitizeForDisplay(row.ref.Name), nameW-1), nameW),
			padToWidth(truncate(sanitizeForDisplay(row.ref.MediaType), typeW-1), typeW),
			padToWidth(formatAttachmentSize(row.ref.Size), sizeW),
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

// expandPromptPath turns the text typed into a path prompt into a filesystem
// path: a leading ~/ is the home directory, and a relative path stays relative
// to the TUI's working directory.
func expandPromptPath(raw string) (string, error) {
	if raw != "~" && !strings.HasPrefix(raw, "~/") {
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
	api detailAPI, kind inputKind, target formTarget, buf string,
) tea.Cmd {
	if dm.issue == nil {
		return nil
	}
	pid, ref, actor, gen := dm.scopePID, dm.issue.ShortID, dm.actor, dm.gen
	done := func(kind string, resp *MutationResp, err error) tea.Msg {
		return mutationDoneMsg{origin: "detail", gen: gen, kind: kind, resp: resp, err: err}
	}
	transfer, ok := api.(attachmentAPI)
	path, pathErr := expandPromptPath(buf)
	switch kind {
	case inputAttachmentUploadPrompt:
		return func() tea.Msg {
			if !ok {
				return done("attachment.add", nil, errors.New("connected client cannot upload attachments"))
			}
			if pathErr != nil {
				return done("attachment.add", nil, pathErr)
			}
			ctx, cancel := context.WithTimeout(context.Background(), attachmentTransferTimeout)
			defer cancel()
			resp, err := transfer.UploadAttachment(ctx, pid, ref, actor, path)
			return done("attachment.add", resp, err)
		}
	case inputAttachmentSavePrompt:
		var entry metadata.Attachment
		var found bool
		if dm.issue != nil {
			entry, found = dm.issue.attachmentRefs()[target.attachmentID]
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
			ctx, cancel := context.WithTimeout(context.Background(), attachmentTransferTimeout)
			defer cancel()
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
		return m.openAttachmentPrompt(inputAttachmentUploadPrompt, ""), nil, true
	case m.keymap.SaveAttachment.matches(msg):
		entry, ok := m.detail.focusedAttachment()
		if !ok {
			return m, nil, false
		}
		m.detail.status = ""
		return m.openAttachmentPrompt(inputAttachmentSavePrompt, entry.id), nil, true
	case m.keymap.UnlinkAttachment.matches(msg):
		entry, ok := m.detail.focusedAttachment()
		if !ok {
			return m, nil, false
		}
		m.detail.status = ""
		target, _, _ := m.activeIssueTarget()
		m.unlinkPrompt = &unlinkPrompt{target: target, id: entry.id, name: entry.ref.Name, revision: m.detail.issue.Revision}
		m.modal = modalUnlinkAttachment
		return m, nil, true
	}
	return m, nil, false
}

func (m Model) openAttachmentPrompt(kind inputKind, attachmentID string) Model {
	target := m.panelPromptTarget()
	target.attachmentID = attachmentID
	m.input = newPanelPrompt(kind, target)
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
	apiClient, actor := m.api, m.detail.actor
	return m, withConnGen(func() tea.Msg {
		done := func(resp *MutationResp, err error) tea.Msg {
			return mutationDoneMsg{origin: prompt.target.origin, gen: prompt.target.detailGen, kind: "attachment.unlink", resp: resp, err: err}
		}
		writer, ok := apiClient.(attachmentAPI)
		if !ok {
			return done(nil, errors.New("connected client cannot unlink attachments"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := writer.UnlinkAttachment(ctx, prompt.target.projectID, prompt.target.issueShortID, prompt.id, actor, prompt.revision)
		return done(resp, err)
	}, m.connGen)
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
