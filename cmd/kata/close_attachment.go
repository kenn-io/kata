package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/client/generated"
)

const apiVersionDocbankLinkReuse = "0.39.0"

// prepareCloseAttachments validates the entire local request before any link.
// Full IDs bypass current metadata lookup so saved close receipts can replay.
func prepareCloseAttachments(cmd *cobra.Command, raw, reason, message string, evidence []api.Evidence, files, overrule []string, dry bool) ([]api.Evidence, error) {
	hasAttachment := false
	hasFile := false
	hasVerdict := len(overrule) > 0
	for _, e := range evidence {
		hasAttachment = hasAttachment || e.Type == api.EvidenceAttachment
		hasFile = hasFile || e.Type == api.EvidenceFile
		hasVerdict = hasVerdict || e.Type == api.EvidenceConfirmed || e.Type == api.EvidenceRefuted
	}
	if !hasAttachment && !hasFile && !hasVerdict && len(files) == 0 {
		return evidence, nil
	}
	if !hasAttachment && !hasFile && len(files) == 0 {
		return evidence, checkCloseVerificationDaemon(cmd, raw)
	}
	if len(files) > 0 && (reason != "done" || dry || cmd.Flags().Changed("if-match") || cmd.Flags().Changed("idempotency-key")) {
		return nil, externalCLIValidation("--docbank requires done and cannot combine with --dry, --if-match or --idempotency-key; link first, then close with attachment:<full-id>")
	}
	inputs := make([]generated.LinkAttachmentBody, len(files))
	reuseExisting := true
	for i, file := range files {
		input, err := parseDocbankSelector(file)
		if err != nil {
			return nil, err
		}
		input.ReuseExisting = &reuseExisting
		inputs[i] = input
	}
	if err := validateCloseAttachments(reason, message, evidence, len(files) > 0); err != nil {
		return nil, err
	}
	if _, _, err := prepareFollowupComment(cmd); err != nil {
		return nil, err
	}
	ctx, base, pid, ref, err := resolveIssueRefForCommand(cmd, raw)
	if err != nil {
		return nil, err
	}
	hc, err := longRunningClientFor(ctx, base)
	if err != nil {
		return nil, err
	}
	minimum, feature := apiVersionDocbankLinkReuse, "attachment close evidence"
	if hasVerdict {
		minimum, feature = apiVersionFileEvidence, "close verification"
	}
	if hasFile {
		minimum, feature = apiVersionFileEvidence, "file evidence"
	}
	if err := requireDaemonAPIVersion(ctx, hc, base, minimum, feature); err != nil {
		return nil, err
	}
	out := append([]api.Evidence(nil), evidence...)
	var ids []string
	loaded := false
	for i, e := range out {
		if e.Type != api.EvidenceAttachment {
			continue
		}
		id := strings.TrimSpace(e.AttachmentID)
		if uid.Valid(strings.ToUpper(id)) {
			out[i].AttachmentID = id
			continue
		}
		if !loaded {
			issue, _, err := fetchMetaIssue(ctx, hc, base, pid, ref.RefForAPI)
			if err != nil {
				return nil, err
			}
			for key, value := range issue.Metadata {
				if id, ok := strings.CutPrefix(key, metadata.AttachmentPrefix); ok {
					if _, valid := metadata.Valid(value); valid {
						ids = append(ids, id)
					}
				}
			}
			loaded = true
		}
		id, err = resolveAttachmentSuffix(ids, id)
		if err != nil {
			return nil, err
		}
		out[i].AttachmentID = id
	}
	if duplicate := findDuplicateEvidence(out); duplicate != "" {
		return nil, externalCLIValidation("duplicate evidence item " + duplicate)
	}
	seen := map[string]bool{}
	for _, e := range out {
		if e.Type == api.EvidenceAttachment {
			seen[e.AttachmentID] = true
		}
	}
	actor, _ := resolveActor(ctx, flags.As, nil)
	var linked []string
	for i, input := range inputs {
		input.Actor = &actor
		result, err := linkAttachmentCLI(ctx, hc, base, pid, ref.RefForAPI, input)
		if err != nil {
			return nil, fmt.Errorf("docbank selector %q failed; already linked attachment IDs: [%s]; issue was not closed: %w", files[i], strings.Join(linked, ", "), err)
		}
		linked = append(linked, result.AttachmentID)
		if !seen[result.AttachmentID] {
			seen[result.AttachmentID] = true
			out = append(out, api.Evidence{Type: api.EvidenceAttachment, AttachmentID: result.AttachmentID})
		}
	}
	return out, nil
}

func checkCloseVerificationDaemon(cmd *cobra.Command, raw string) error {
	ctx, base, _, _, err := resolveIssueRefForCommand(cmd, raw)
	if err != nil {
		return err
	}
	hc, err := longRunningClientFor(ctx, base)
	if err != nil {
		return err
	}
	return requireDaemonAPIVersion(ctx, hc, base, apiVersionFileEvidence, "close verification")
}

func validateCloseAttachments(reason, message string, evidence []api.Evidence, hasFiles bool) error {
	validation := append([]api.Evidence(nil), evidence...)
	if hasFiles {
		validation = append(validation, api.Evidence{Type: api.EvidenceAttachment, AttachmentID: "pending-link"})
	}
	if err := daemon.ValidateCloseInput(reason, message, validation); err != nil {
		return externalCLIValidation(err.Error())
	}
	return nil
}
