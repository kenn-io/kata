package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

const notificationMessageMaxBytes = notification.MessageMaxBytes

type notificationValue = notification.Value

func newNotifyCmd() *cobra.Command {
	var recipient, message, re, ifFrom, followUp string
	var broadcast, teammates, noReplace bool
	var clearRequest bool
	cmd := &cobra.Command{
		Use:   "notify <issue-ref>",
		Short: "ask an actor or teammate to look at an issue (or --clear)",
		Long: `Put a request in the recipient's inbox. --to takes an address: <actor> or
<actor>/<teammate>. --message is required unless --clear. One request per
issue and recipient; a new one replaces the old unless --no-replace, which
fails with a conflict naming the held request's sender and message and leaves
it in place. A retry can conflict if an earlier send succeeded.
Clear it after handling; --clear --if-from <actor> clears only
while the stored sender is that actor (a check of the request's from field,
not of who wrote it). Use the full stored sender, including any federation
suffix, shown in a conflict or in the issue metadata.
--re <comment> asks the recipient to answer that comment. Their answer with
comment --reply, --confirm, --refute, or --supersede clears the request and
tells you on this issue, so wait --until reply here wakes.
--broadcast replaces --to: it asks this issue's participants and those of
its open children (at most 50); --teammates adds their teammate inboxes.
--follow-up saves the request and shared follow-up date together.
It accepts the same dates as kata schedule, including past dates: YYYY-MM-DD,
local YYYY-MM-DDTHH:MM[:SS], or RFC 3339 UTC ending in Z. Relative words are
rejected. A future date hides the issue from ready/next until its gate opens.
The current owner (author if unowned) gets the due reminder. --clear removes
only the request; clear the date separately with kata schedule <ref> -.
Recipients may be outside handles; requests go to Kata inboxes, not email.`,
		Example: `  kata notify abc4 --to coordinator --message "Need a decision on the schema" --agent
  kata notify abc4 --to coordinator/teammate-1 --message "Please re-run the tests" --agent
  kata notify abc4 --to reviewer/teammate-2 --re c:abc123 --message "Please confirm or refute this finding" --agent
  kata notify abc4 --broadcast --message "Schema changed; re-check your branches" --agent
  kata notify abc4 --to coordinator/teammate-1 --clear --agent
  kata notify abc4 --to coordinator --message "Second ask" --no-replace --agent
  kata notify abc4 --to coordinator --clear --if-from worker --agent
  kata notify abc4 --to alex --message "Please decide" --follow-up 2026-11-10 --agent`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			hasFollowUp := cmd.Flags().Changed("follow-up")
			if hasFollowUp && clearRequest {
				return notificationValidationError("--follow-up and --clear are mutually exclusive")
			}
			if hasFollowUp && (followUp == "" || followUp == "-") {
				return notificationValidationError("--follow-up requires a date or time; use kata schedule <ref> - to clear the date")
			}
			var scheduledOn *string
			if hasFollowUp {
				scheduledOn = &followUp
			}
			to := ""
			if broadcast {
				if recipient != "" {
					return notificationValidationError("--broadcast and --to are mutually exclusive")
				}
			} else {
				var recipientErr error
				to, recipientErr = normalizeNotificationRecipient(recipient)
				if recipientErr != nil {
					return recipientErr
				}
			}
			if teammates && !broadcast {
				return notificationValidationError("--teammates requires --broadcast")
			}
			if clearRequest && (re != "" || broadcast || teammates) {
				return notificationValidationError("--clear cannot be combined with --re or --broadcast")
			}

			if ifFrom != "" && !clearRequest {
				return notificationValidationError("--if-from requires --clear")
			}
			if cmd.Flags().Changed("if-from") && strings.TrimSpace(ifFrom) == "" {
				return notificationValidationError("--if-from must be a nonblank actor")
			}
			if noReplace && (clearRequest || broadcast) {
				return notificationValidationError("--no-replace cannot be combined with --clear or --broadcast")
			}
			if clearRequest && cmd.Flags().Changed("message") {
				return notificationValidationError("--message and --clear are mutually exclusive")
			}
			if !clearRequest && strings.TrimSpace(message) == "" {
				return notificationValidationError("--message must not be blank")
			}
			if len(message) > notificationMessageMaxBytes {
				return notificationValidationError("--message must be at most 1024 bytes")
			}
			var senderTeammate string
			if !clearRequest {
				var err error
				senderTeammate, err = resolveTeammate(cmd)
				if err != nil {
					return err
				}
			}

			ctx, baseURL, pid, ref, err := resolveIssueRefForCommand(cmd, args[0])
			if err != nil {
				return err
			}
			client, err := httpClientFor(ctx, baseURL)
			if err != nil {
				return err
			}
			actor, _ := resolveActor(ctx, flags.As, nil)
			if noReplace {
				if err := requireDaemonAPIVersion(ctx, client, baseURL, apiVersionNotifyGuards, "notify --no-replace"); err != nil {
					return err
				}
			}
			if hasFollowUp {
				if err := requireDaemonAPIVersion(ctx, client, baseURL, apiVersionNotifyFollowUp, "notify --follow-up"); err != nil {
					return err
				}
			}
			if ifFrom != "" {
				return clearNotificationIfFromCLI(ctx, cmd, client, baseURL, pid, ref, actor, to, ifFrom)
			}
			if broadcast || re != "" || noReplace || hasFollowUp {
				body := &generated.NotifyIssueBody{Actor: &actor, Teammate: &senderTeammate, To: &to, Re: &re, Message: message, Broadcast: &broadcast, Teammates: &teammates, ScheduledOn: scheduledOn}
				if noReplace {
					replace := false
					body.Replace = &replace
				}
				apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
				if err != nil {
					return err
				}
				response, callErr := apiClient.NotifyIssueWithResponse(ctx, &generated.NotifyIssueRequestOptions{
					PathParams: &generated.NotifyIssuePath{ProjectID: fmt.Sprint(pid), Ref: ref.RefForAPI},
					Body:       body,
				})
				if response == nil {
					return callErr
				}
				if response.StatusCode >= 400 {
					return notificationAPIError(response.StatusCode, response.Body)
				}
				if callErr != nil {
					return callErr
				}
				raw := response.Body
				verb := "notified"
				if broadcast {
					verb = "broadcast"
					var resolved struct {
						Recipients []string `json:"recipients"`
					}
					if err := json.Unmarshal(raw, &resolved); err != nil {
						return err
					}
					to = strings.Join(resolved.Recipients, ",")
				}
				return printNotificationMutation(cmd, raw, verb, to, ref.ProjectName)
			}
			key := notificationMetadataKey(to)
			value := jsontext.Value("null")
			verb := "cleared"
			if !clearRequest {
				issue, _, err := fetchMetaIssue(ctx, client, baseURL, pid, ref.RefForAPI)
				if err != nil {
					return err
				}
				if issue.Status != "open" {
					return notificationValidationError("cannot notify on a closed issue")
				}
				var instance instanceStatusForCLI
				if err := getInstanceStatus(ctx, client, baseURL, &instance); err != nil {
					return err
				}
				if instance.Auth.Actor != "" {
					actor = instance.Auth.Actor
				}
				encoded, err := json.Marshal(notificationValue{From: actor, Teammate: senderTeammate, Message: message})
				if err != nil {
					return err
				}
				value = encoded
				verb = "notified"
			}
			apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
			if err != nil {
				return err
			}
			response, callErr := apiClient.PatchIssueMetadataWithResponse(ctx, &generated.PatchIssueMetadataRequestOptions{
				PathParams: &generated.PatchIssueMetadataPath{ProjectID: pid, Ref: ref.RefForAPI},
				Body:       &generated.PatchIssueMetadataBody{Actor: &actor, Patch: map[string]any{key: value}},
			})
			if response == nil {
				return callErr
			}
			if response.StatusCode >= 400 {
				return metaAPIError(response.StatusCode, response.Body)
			}
			if callErr != nil {
				return callErr
			}
			return printNotificationMutation(cmd, response.Body, verb, to, ref.ProjectName)
		},
	}
	cmd.Flags().StringVar(&followUp, "follow-up", "", "set the issue schedule with the request (same date formats as schedule; incompatible with --clear)")
	cmd.Flags().StringVar(&re, "re", "", "comment reference to open and reply to")
	cmd.Flags().BoolVar(&broadcast, "broadcast", false, "request attention from issue and open-child participants")
	cmd.Flags().BoolVar(&teammates, "teammates", false, "include exact teammate inboxes in a broadcast")
	cmd.Flags().StringVar(&recipient, "to", "", "recipient: <actor> or <actor>/<teammate> (required unless --broadcast)")
	cmd.Flags().StringVar(&message, "message", "", "why their attention is needed (required unless --clear; max 1024 bytes)")
	cmd.Flags().BoolVar(&clearRequest, "clear", false, "remove this teammate's request")
	cmd.Flags().BoolVar(&noReplace, "no-replace", false, "fail with a conflict instead of replacing the recipient's held request")
	cmd.Flags().StringVar(&ifFrom, "if-from", "", "with --clear: clear only while the request's stored sender is this actor")
	return cmd
}

// clearNotificationIfFromCLI clears the recipient's request only while its
// stored sender is ifFrom, and says so when it left the request alone. It
// reads the visible issue metadata, compares the sender exactly, then clears
// the slot with a write guarded on the value it just read. A slot the caller
// cannot see, a missing or malformed slot, a different sender, and a slot that
// changed since the read all leave the request in place.
func clearNotificationIfFromCLI(ctx context.Context, cmd *cobra.Command, client *http.Client, baseURL string, pid int64, ref resolvedIssueRef, actor, to, ifFrom string) error {
	issue, shown, err := fetchMetaIssue(ctx, client, baseURL, pid, ref.RefForAPI)
	if err != nil {
		return err
	}
	key := notificationMetadataKey(to)
	raw, ok := issue.Metadata[key]
	if !ok {
		return printNotificationUnchanged(cmd, shown, to, ref.ProjectName)
	}
	held, _, err := notification.DecodeValue(raw)
	if err != nil || held.From != ifFrom {
		return printNotificationUnchanged(cmd, shown, to, ref.ProjectName)
	}
	expected := string(raw)
	encoded, err := json.Marshal(metaPatchGuard{Key: key, IfValue: &expected})
	if err != nil {
		return err
	}
	guard := new(generated.MetadataPatchGuard)
	if err := json.Unmarshal(encoded, guard); err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return err
	}
	response, callErr := apiClient.PatchIssueMetadataWithResponse(ctx, &generated.PatchIssueMetadataRequestOptions{
		PathParams: &generated.PatchIssueMetadataPath{ProjectID: pid, Ref: ref.RefForAPI},
		Body: &generated.PatchIssueMetadataBody{
			Actor: &actor,
			Patch: map[string]any{key: jsontext.Value("null")},
			Guard: guard,
		},
	})
	if response == nil {
		return callErr
	}
	if response.StatusCode >= 400 {
		apiErr := metaAPIError(response.StatusCode, response.Body)
		if apiErr.Code == "metadata_guard_failed" {
			return printNotificationUnchanged(cmd, shown, to, ref.ProjectName)
		}
		return apiErr
	}
	if callErr != nil {
		return callErr
	}
	return printNotificationMutation(cmd, response.Body, "cleared", to, ref.ProjectName)
}

// printNotificationUnchanged reports a guarded clear that left the request in
// place. It rewraps the shown issue as a metadata mutation result with
// changed:false so every output mode sees the shape a mutation returns.
func printNotificationUnchanged(cmd *cobra.Command, shown []byte, recipient, requestedProject string) error {
	var snapshot struct {
		Issue jsontext.Value `json:"issue"`
	}
	if err := json.Unmarshal(shown, &snapshot); err != nil {
		return err
	}
	result, err := json.Marshal(struct {
		Issue   jsontext.Value `json:"issue"`
		Changed bool           `json:"changed"`
	}{Issue: snapshot.Issue})
	if err != nil {
		return err
	}
	return printNotificationMutation(cmd, result, "left unchanged", recipient, requestedProject)
}

// notificationAPIError names the held request when --no-replace was refused
// and words the hint for the flag rather than the HTTP option.
func notificationAPIError(status int, body []byte) *cliError {
	err := apiErrFromBody(status, body)
	if err.Code != "notification_held" {
		return err
	}
	err.Hint = "send without --no-replace to replace it, or wait for it to be cleared"
	var held struct {
		From    string `json:"from"`
		Message string `json:"message"`
	}
	if json.Unmarshal(err.Data, &held) == nil && held.From != "" {
		err.Message = fmt.Sprintf("%s: from %s: %s", err.Message, textsafe.Line(held.From), textsafe.Line(held.Message))
	}
	return err
}

func normalizeNotificationRecipient(raw string) (string, error) {
	recipient, err := notification.NormalizeRecipient(raw)
	if err != nil && strings.TrimSpace(raw) == "" {
		return "", notificationValidationError("--to must not be blank")
	}
	if err != nil {
		return "", notificationValidationError(err.Error())
	}
	return recipient, nil
}

func notificationMetadataKey(recipient string) string {
	return notification.MetadataKey(recipient)
}

func notificationValidationError(message string) *cliError {
	return &cliError{Message: message, Kind: kindValidation, ExitCode: ExitValidation}
}

func printNotificationMutation(cmd *cobra.Command, response []byte, verb, recipient, requestedProject string) error {
	var decoded metaPatchResponse
	if err := json.Unmarshal(response, &decoded); err != nil {
		return err
	}
	var scheduledOn *string
	if cmd.Flags().Changed("follow-up") {
		if value, ok := decoded.Issue.Metadata["scheduled_on"]; ok {
			var date string
			if err := json.Unmarshal(value, &date); err != nil {
				return err
			}
			scheduledOn = &date
		}
	}
	if currentOutputMode() == outputJSON {
		var output bytes.Buffer
		var payload jsontext.Value = response
		if scheduledOn != nil {
			var fields map[string]jsontext.Value
			if err := json.Unmarshal(response, &fields); err != nil {
				return err
			}
			fields["scheduled_on"] = decoded.Issue.Metadata["scheduled_on"]
			var err error
			payload, err = json.Marshal(fields, json.Deterministic(true))
			if err != nil {
				return err
			}
		}
		if err := emitJSON(&output, payload); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), output.String())
		return err
	}
	displayRef, err := mutationIssueRefForOutput(cmd, response, requestedProject)
	if err != nil {
		return err
	}
	decoded.Issue.ShortID = displayRef
	if currentOutputMode() == outputAgent {
		if flags.Quiet {
			return nil
		}
		scheduled := ""
		if scheduledOn != nil {
			scheduled = " scheduled_on=" + agentValue(*scheduledOn)
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "OK notify %s to=%s changed=%t%s\n",
			agentValue(decoded.Issue.ShortID), agentValue(recipient), decoded.Changed, scheduled)
		return err
	}
	if flags.Quiet {
		return nil
	}
	scheduled := ""
	if scheduledOn != nil {
		scheduled = " scheduled_on=" + textsafe.Line(*scheduledOn)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s for %s%s\n",
		textsafe.Line(verb), textsafe.Line(decoded.Issue.ShortID), textsafe.Line(recipient), scheduled)
	return err
}
