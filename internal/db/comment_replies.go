package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Finding severities, in the order open findings are listed.
const (
	FindingSeverityBlocker = "blocker"
	FindingSeverityMajor   = "major"
	FindingSeverityNit     = "nit"
)

// FindingDispositionAcceptedRisk marks a reply that accepts a finding's risk
// without a fix.
const FindingDispositionAcceptedRisk = "accepted_risk"

const (
	maxFindingScopeRunes = 512
	maxFindingKeyRunes   = 256
)

// ResolvesFinding reports whether a reply of this kind and disposition
// answers the finding it targets: confirm, refute and supersede do, as does a
// plain reply that accepts the risk. Any other reply leaves it open.
func ResolvesFinding(replyKind, disposition string) bool {
	switch replyKind {
	case "confirm", "refute", "supersede":
		return true
	case "reply":
		return disposition == FindingDispositionAcceptedRisk
	default:
		return false
	}
}

// FindingSeverityRank orders severities from most to least severe. Unknown
// severities rank last.
func FindingSeverityRank(severity string) int {
	switch severity {
	case FindingSeverityBlocker:
		return 0
	case FindingSeverityMajor:
		return 1
	case FindingSeverityNit:
		return 2
	default:
		return 3
	}
}

// ValidateCommentFinding checks the persisted finding shape. Only a root
// comment carries a severity, scope and key; only a plain reply carries a
// disposition. Native writes, JSONL import and federation ingest share it.
func ValidateCommentFinding(replyTo, replyKind string, f CommentFinding) error {
	severity, scope, key, disposition := f.FindingSeverity, f.FindingScope, f.FindingKey, f.FindingDisposition
	if severity == "" {
		if scope != "" || key != "" {
			return fmt.Errorf("finding_scope and finding_key require finding_severity")
		}
	} else {
		if FindingSeverityRank(severity) > 2 {
			return fmt.Errorf("invalid finding_severity %q: use blocker, major or nit", severity)
		}
		if replyTo != "" {
			return fmt.Errorf("a finding must be a root comment, not a reply")
		}
		if err := validateFindingScope(scope); err != nil {
			return err
		}
		if utf8.RuneCountInString(key) > maxFindingKeyRunes || strings.IndexFunc(key, findingKeyInvalidRune) >= 0 {
			return fmt.Errorf("invalid finding_key: use at most %d characters without spaces", maxFindingKeyRunes)
		}
	}
	switch disposition {
	case "":
	case FindingDispositionAcceptedRisk:
		if replyTo == "" || replyKind != "reply" {
			return fmt.Errorf("finding_disposition requires a plain reply to a finding")
		}
	default:
		return fmt.Errorf("invalid finding_disposition %q", disposition)
	}
	return nil
}

// validateFindingScope accepts the scope as opaque text: a path, a path with a
// line range, or a section. Nothing parses it later.
func validateFindingScope(scope string) error {
	if strings.TrimSpace(scope) != scope || utf8.RuneCountInString(scope) > maxFindingScopeRunes ||
		strings.IndexFunc(scope, unicode.IsControl) >= 0 {
		return fmt.Errorf("invalid finding_scope: use a trimmed path or section of at most %d characters", maxFindingScopeRunes)
	}
	return nil
}

func findingKeyInvalidRune(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }

// ValidateCommentReply checks the persisted link shape without resolving its
// target. Federation and restores may deliver the target later.
func ValidateCommentReply(uid, target, kind string) error {
	if (target == "") != (kind == "") {
		return fmt.Errorf("reply_to_uid and reply_kind must be paired")
	}
	if target == "" {
		return nil
	}
	if utf8.RuneCountInString(target) != 26 || target == uid {
		return fmt.Errorf("reply_to_uid must name another 26-character comment UID")
	}
	if !ValidCommentReplyKind(kind) {
		return fmt.Errorf("invalid reply_kind %q", kind)
	}
	return nil
}

// ValidCommentReplyKind reports whether kind is an accepted persisted reply
// kind. Projections use the same contract to avoid exposing stale or invalid
// reply metadata.
func ValidCommentReplyKind(kind string) bool {
	switch kind {
	case "reply", "confirm", "refute", "supersede":
		return true
	default:
		return false
	}
}

func validateCommentEntry(entry map[string]jsontext.Value) error {
	values := map[string]string{}
	present := map[string]bool{}
	for _, field := range []string{"comment_uid", "reply_to_uid", "reply_kind", "edited_at", "finding_severity", "finding_scope", "finding_key", "finding_disposition", "body"} {
		raw := entry[field]
		if len(raw) == 0 {
			continue
		}
		var value *string
		if err := json.Unmarshal(raw, &value); err != nil {
			return fmt.Errorf("%s must be a string", field)
		}
		if value != nil {
			values[field] = *value
			present[field] = true
		}
	}
	if present["reply_to_uid"] != present["reply_kind"] {
		return fmt.Errorf("reply_to_uid and reply_kind must be paired")
	}
	if present["reply_to_uid"] && (values["reply_to_uid"] == "" || values["reply_kind"] == "") {
		return fmt.Errorf("reply fields must be nonempty when present")
	}
	if err := ValidateCommentReply(values["comment_uid"], values["reply_to_uid"], values["reply_kind"]); err != nil {
		return err
	}
	if err := ValidateCommentFinding(values["reply_to_uid"], values["reply_kind"], CommentFinding{
		FindingSeverity: values["finding_severity"], FindingScope: values["finding_scope"],
		FindingKey: values["finding_key"], FindingDisposition: values["finding_disposition"],
	}); err != nil {
		return err
	}
	if err := ValidateFindingRationale(values["finding_disposition"], values["body"]); err != nil {
		return err
	}
	if present["edited_at"] {
		if _, err := time.Parse(time.RFC3339Nano, values["edited_at"]); err != nil {
			return fmt.Errorf("invalid edited_at: %w", err)
		}
	}
	return nil
}
