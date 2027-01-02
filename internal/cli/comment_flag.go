package cli

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/uid"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// AddCommentFlag registers --comment on a mutation command. Commands that
// already have a --body / --comment body for their own payload (e.g. the
// dedicated `comment` command) must not call this helper.
func AddCommentFlag(cmd *cobra.Command) {
	var v string
	cmd.Flags().StringVar(&v, "comment", "",
		"append this comment to the issue after the mutation succeeds")
}

// commentFromFlag returns the trimmed --comment value, or empty string when
// the flag was not set. An explicit whitespace-only --comment is rejected so
// "kata close 1 --comment ' '" surfaces as a usage error instead of a silent
// empty comment.
func commentFromFlag(cmd *cobra.Command) (string, error) {
	if !cmd.Flags().Changed("comment") {
		return "", nil
	}
	raw, _ := cmd.Flags().GetString("comment")
	if strings.TrimSpace(raw) == "" {
		return "", &Error{
			Message:  "--comment must not be empty",
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	return raw, nil
}

// mutatedIssue returns the current project ID and the UID of the issue in a
// mutation response, or the given values when the response lacks them. Unlike a
// short ID, a UID names the same issue in every workspace and after a move.
func mutatedIssue(response []byte, projectID int64, issueRef string) (int64, string) {
	var body struct {
		Issue struct {
			ProjectID int64  `json:"project_id"`
			UID       string `json:"uid"`
		} `json:"issue"`
	}
	if json.Unmarshal(response, &body) != nil || body.Issue.ProjectID <= 0 || !uid.Valid(body.Issue.UID) {
		return projectID, issueRef
	}
	return body.Issue.ProjectID, body.Issue.UID
}

// PostFollowupComment posts a comment after a successful mutation, whose
// response identifies the issue in the suggested retry. No-op when body is empty. The mutation already landed on the daemon, so a failure here
// is surfaced as a separate error pointing the user at the manual retry.
func PostFollowupComment(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	projectID int64,
	issueRef, actor, body, teammate string,
	response []byte,
) error {
	return PostFollowupCommentWithKey(ctx, client, baseURL, projectID, issueRef, actor, body, teammate, "", response)
}

// PostFollowupCommentWithKey adds a comment after a write. The idempotency key
// makes a retry safe.
func PostFollowupCommentWithKey(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	projectID int64,
	issueRef, actor, body, teammate, idempotencyKey string,
	mutation []byte,
) error {
	if body == "" {
		return nil
	}

	retryProjectID, retryRef := mutatedIssue(mutation, projectID, issueRef)
	project := ""
	if uid.Valid(retryRef) { // --project takes an ID only with a full UID
		project = fmt.Sprintf(" --project %d", retryProjectID)
	}
	retryInstruction := fmt.Sprintf("retry with: kata comment %s%s --body ...%s", retryRef, project, DaemonScopeFlags())
	if idempotencyKey != "" {
		retryInstruction = "rerun the original kata close command with the same --idempotency-key"
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return err
	}
	options := &generated.CreateCommentRequestOptions{
		PathParams: &generated.CreateCommentPath{ProjectID: fmt.Sprint(projectID), Ref: issueRef},
		Body:       &generated.CreateCommentBody{Actor: &actor, Body: body},
	}
	if teammate != "" {
		options.Body.Teammate = &teammate
	}
	if idempotencyKey != "" {
		options.Header = &generated.CreateCommentHeaders{IdempotencyKey: &idempotencyKey}
	}
	response, callErr := apiClient.CreateCommentWithResponse(ctx, options)
	err = ExternalCLITransportError(response, callErr)
	if response != nil {
		err = ExternalCLIResponseError(response.StatusCode, response.Body, callErr)
	}
	if err != nil {
		return fmt.Errorf("issue mutation succeeded but appending --comment failed: %w "+
			"(%s)", err, retryInstruction)
	}
	return nil
}
