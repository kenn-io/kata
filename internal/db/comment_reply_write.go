package db

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

var (
	// ErrCommentReplyClosed reports a closed reply source issue.
	ErrCommentReplyClosed = errors.New("reply issue must be open")
	// ErrCommentReplyTarget reports an unavailable or cross-project target.
	ErrCommentReplyTarget = errors.New("reply target must be a visible comment in the same project")
	// ErrCommentReplyInvalid reports malformed reply fields or insufficient evidence.
	ErrCommentReplyInvalid = errors.New("invalid comment reply")
	// ErrAmbiguousFindingKey indicates multiple findings share the requested key.
	ErrAmbiguousFindingKey = errors.New("multiple findings have this key")
)

// DuplicateCommentReplyError identifies a prior assertion by the same actor
// and teammate. API callers must authorize its source before exposing it.
type DuplicateCommentReplyError struct{ Comment Comment }

func (e *DuplicateCommentReplyError) Error() string {
	return "a reply of this kind already exists for this actor and teammate"
}

// MinVerdictBodyRunes is the evidence minimum after whitespace normalization.
const MinVerdictBodyRunes = 40

// VerdictBodyQualifies applies the same evidence standard to new replies and
// the current text of a confirmation or refutation after edits.
func VerdictBodyQualifies(body string) bool {
	return utf8.RuneCountInString(strings.Join(strings.Fields(body), " ")) >= MinVerdictBodyRunes
}

// ValidateLocalCommentReply applies local write contracts to rows read inside
// the comment-create transaction. A nil target means it could not be found.
// Duplicate detection is project-wide and uses the effective attributed actor.
func ValidateLocalCommentReply(commentUID string, p CreateCommentParams, source Issue, target *Issue, duplicate *Comment) error {
	if !p.ValidateReply {
		return nil
	}
	if strings.TrimSpace(p.Body) == "" {
		return fmt.Errorf("%w: comment body is required", ErrCommentReplyInvalid)
	}
	if err := ValidateCommentReply(commentUID, p.ReplyToUID, p.ReplyKind); err != nil {
		return fmt.Errorf("%w: %v", ErrCommentReplyInvalid, err)
	}
	if p.ReplyToUID == "" {
		return nil
	}
	if source.Status != "open" {
		return ErrCommentReplyClosed
	}
	if target == nil || target.ProjectID != source.ProjectID || target.DeletedAt != nil {
		return ErrCommentReplyTarget
	}
	if (p.ReplyKind == "confirm" || p.ReplyKind == "refute") && !VerdictBodyQualifies(p.Body) {
		return fmt.Errorf("%w: %s body needs at least %d characters after whitespace normalization", ErrCommentReplyInvalid, p.ReplyKind, MinVerdictBodyRunes)
	}
	if duplicate != nil && !p.Force {
		return &DuplicateCommentReplyError{Comment: *duplicate}
	}
	return nil
}

// DuplicateFindingError reports a finding key the issue already holds. The
// existing finding is on the same issue, so the caller may return it.
type DuplicateFindingError struct{ Comment Comment }

func (e *DuplicateFindingError) Error() string {
	return "a finding with this key already exists on the issue"
}

// ValidateLocalCommentFinding applies local finding contracts to rows read
// inside the comment-create transaction. targetSeverity is the reply target's
// finding severity, and existing is the issue's finding with the same key.
func ValidateLocalCommentFinding(p CreateCommentParams, targetSeverity string, existing *Comment) error {
	if !p.ValidateReply {
		return nil
	}
	if p.ReplyKind == ReplyKindAcceptRisk {
		if targetSeverity == "" {
			return fmt.Errorf("%w: accepted risk must reply to a finding", ErrCommentReplyInvalid)
		}
		if err := ValidateFindingRationale(p.ReplyKind, p.Body); err != nil {
			return err
		}
	}
	if existing != nil {
		return &DuplicateFindingError{Comment: *existing}
	}
	return nil
}

// HasVerdictEvidence reports whether a verdict has the required normalized evidence.
func HasVerdictEvidence(body string) bool {
	return utf8.RuneCountInString(strings.Join(strings.Fields(body), " ")) >= 40
}

// ValidateFindingRationale keeps the same minimum on create and edit.
func ValidateFindingRationale(replyKind, body string) error {
	if replyKind == ReplyKindAcceptRisk && !HasVerdictEvidence(body) {
		return fmt.Errorf("%w: accepted risk needs at least 40 characters of rationale after whitespace normalization", ErrCommentReplyInvalid)
	}
	return nil
}
