package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"go.kenn.io/kit/tui/screen"
)

// modalKind names which centered confirm/info modal is active.
// modalNone is the quiescent state. The current cases confirm quitting
// and discarding dirty form drafts; future confirmations
// extend the enum.
type modalKind int

const (
	modalNone modalKind = iota
	modalQuitConfirm
	modalDiscardComment
	modalDiscardNewIssue
	modalDiscardEdit // a changed description or closing form
	modalDiscardCronJob
	modalReopenBacklog
	modalMoveIssue
	modalCronAction
	modalUnlinkAttachment
	modalReplaceParent
)

// renderQuitConfirmModal returns the centered "Are you sure?" panel.
// Mirrors msgvault's modalQuitConfirm: bordered box with the prompt
// text and `[Y] Yes  [N] No` action hint. Width is fixed (~40 cells)
// so the panel stays compact regardless of terminal width.
func renderQuitConfirmModal() string {
	body := strings.Join([]string{
		"Quit kata?",
		"",
		"Are you sure you want to quit?",
		"",
		"[Y] Yes    [N] No",
	}, "\n")
	return modalBoxStyle.Render(body)
}

func renderDiscardCommentModal() string {
	return renderDiscardDraftModal("Discard comment draft?", "Your unsaved comment will be lost.")
}

func renderDiscardDraftModal(prompt, warning string) string {
	body := strings.Join([]string{
		prompt,
		"",
		warning,
		"",
		"[Y] Discard    [N] Keep editing",
	}, "\n")
	return modalBoxStyle.Render(body)
}

func renderDiscardNewIssueModal() string {
	return renderDiscardDraftModal("Discard new issue draft?", "Your unsaved issue will be lost.")
}

func renderConfirmModal(kind modalKind, reopen *reopenPrompt) string {
	switch kind {
	case modalReopenBacklog:
		return renderReopenBacklogModal(reopen)
	case modalQuitConfirm:
		return renderQuitConfirmModal()
	case modalDiscardComment:
		return renderDiscardCommentModal()
	case modalDiscardNewIssue:
		return renderDiscardNewIssueModal()
	case modalDiscardEdit, modalDiscardCronJob:
		return renderDiscardDraftModal("Discard draft?", "Your unsaved changes will be lost.")
	}
	return ""
}

// overlayModal centers a modal panel over the rendered background
// view. Mirrors msgvault's view.go::overlayModal: split the bg into
// lines, compute centering, splice the modal into the right offset.
//
// ANSI handling: the bg lines may carry escape sequences (lipgloss
// styled chrome), so screen.Splice measures and cuts them by cell
// width. Without ANSI awareness the splice would either count escape
// bytes toward visible width (modal misalignment) or cut a sequence
// mid-escape (terminal control mangling) — see roborev #111 finding 2.
//
// width / height come from Model.width / Model.height. background
// is the already-rendered sub-view (list, detail, help, empty).
//
// Non-fullscreen backgrounds (help, empty) don't pad to height, so
// bgLines is extended with blank rows up to `height` before splicing.
// Without this the modal could land past the last bg line and
// disappear or render only partially on taller terminals — roborev
// #119 finding 1.
func overlayModal(background, modal string, width, height int) string {
	if modal == "" {
		return background
	}
	bgLines := strings.Split(background, "\n")
	for len(bgLines) < height {
		bgLines = append(bgLines, "")
	}
	modalLines := strings.Split(modal, "\n")
	modalH := len(modalLines)
	startLine := max((height-modalH)/2, 0)
	modalW := lipgloss.Width(modal)
	leftPad := max((width-modalW)/2, 0)
	for i, mLine := range modalLines {
		idx := startLine + i
		if idx >= len(bgLines) {
			break
		}
		bgLines[idx] = screen.Splice(bgLines[idx], mLine, leftPad, modalW)
	}
	return strings.Join(bgLines, "\n")
}

func (m Model) renderActiveConfirmModal() string {
	if m.modal == modalCronAction {
		return renderCronActionModal(m.cron.action)
	}
	if m.modal == modalReplaceParent {
		return renderReplaceParentModal(m.input.replaceParent, m.input.fieldValue(fieldPrompt))
	}
	return renderConfirmModal(m.modal, m.reopenPrompt)
}

// closeReplaceParentConfirm drops the confirmation along with the parent
// prompt under it, as a permission change does.
func (m Model) closeReplaceParentConfirm() Model {
	if m.modal == modalReplaceParent {
		m.modal = modalNone
	}
	return m
}

// renderReplaceParentModal asks before the parent prompt swaps a parent.
func renderReplaceParentModal(current, typed string) string {
	next, _ := normalizeParentRef(typed)
	label := func(ref string) string {
		if !strings.Contains(ref, "#") {
			ref = "#" + ref
		}
		return sanitizeForLine(ref)
	}
	return modalBoxStyle.Render(fmt.Sprintf("Replace parent %s with %s?", label(current), label(next)))
}
