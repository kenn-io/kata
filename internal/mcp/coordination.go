package mcpserver

import (
	"context"
	"errors"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/kata/internal/notification"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// AssignInput names the issue and its new owner.
type AssignInput struct {
	ContributionInput
	Ref   string `json:"ref"`
	Owner string `json:"owner" jsonschema:"Actor that will own the issue"`
}

// UnassignInput names the issue whose owner to clear.
type UnassignInput struct {
	ContributionInput
	Ref           string  `json:"ref"`
	ExpectedOwner *string `json:"expected_owner,omitempty" jsonschema:"Clear only while this actor still owns the issue"`
}

// InboxInput selects whose attention requests to read.
type InboxInput struct {
	For     string `json:"for" jsonschema:"Recipient actor, or actor/teammate"`
	Project string `json:"project,omitempty" jsonschema:"Project name; omit to read every project in scope"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Maximum candidate issues per page; default 20"`
	Cursor  string `json:"cursor,omitempty" jsonschema:"Follow next_cursor even for empty pages; keep recipient and project unchanged"`
}

// InboxRequest is one open issue asking for the recipient's attention.
type InboxRequest struct {
	IssueUID     string  `json:"issue_uid"`
	ProjectUID   string  `json:"project_uid"`
	Ref          string  `json:"ref"`
	QualifiedRef string  `json:"qualified_ref"`
	WebURL       *string `json:"web_url,omitempty"`
	Title        string  `json:"title"`
	From         string  `json:"from"`
	FromAddress  string  `json:"from_address" jsonschema:"Exact sender address for notify --to"`
	Teammate     string  `json:"teammate,omitempty"`
	Message      string  `json:"message"`
	Re           string  `json:"re,omitempty" jsonschema:"Referenced comment UID, when linked"`
	Kind         string  `json:"kind,omitempty" jsonschema:"Typed reply kind, when this signal reports an answer"`
	Broadcast    bool    `json:"broadcast,omitzero"`
}

// InboxOutput lists attention requests without clearing them.
type InboxOutput struct {
	NextCursor *string        `json:"next_cursor,omitempty"`
	Recipient  string         `json:"recipient"`
	Requests   []InboxRequest `json:"requests"`
	Oversized  []string       `json:"oversized,omitempty" jsonschema:"Qualified refs of candidate issues too large to read here, such as imports with huge fields"`
	Truncated  bool           `json:"truncated" jsonschema:"More candidate issues remain; follow next_cursor until absent, including empty filtered pages"`
}

// StatusInput selects one issue.
type StatusInput struct {
	Ref string `json:"ref"`
}

// StatusOutput reports who holds an issue and who this server writes as.
type StatusOutput struct {
	TimedClaimActor     string          `json:"timed_claim_actor,omitempty" jsonschema:"Actor the hub assigns to a timed claim when known; the claim response gives the final owner"`
	Project             ProjectIdentity `json:"project"`
	Ref                 string          `json:"ref"`
	QualifiedRef        string          `json:"qualified_ref"`
	Status              string          `json:"status"`
	Revision            int64           `json:"revision"`
	Owner               *string         `json:"owner,omitempty"`
	AssignmentExpiresOn *string         `json:"assignment_expires_on,omitempty"`
	Hold                string          `json:"hold" jsonschema:"closed, active, expired, pending, assigned, or unassigned"`
	Holder              string          `json:"holder,omitempty"`
	HolderInstance      string          `json:"holder_instance,omitempty"`
	LeaseKind           string          `json:"lease_kind,omitempty"`
	LeaseExpiresAt      *string         `json:"lease_expires_at,omitempty"`
	PendingLeaseCount   int             `json:"pending_lease_count"`
	Actor               string          `json:"actor" jsonschema:"Actor this server writes as"`
	ActorSource         string          `json:"actor_source" jsonschema:"startup or daemon"`
	AuthKind            string          `json:"auth_kind"`
	Instance            string          `json:"instance"`
}

func registerCoordinationTools(server *sdkmcp.Server, handlers toolHandlers) {
	read := toolHints(true, false, false)
	mutating := toolHints(false, true, false)
	addContributionTool(server, handlers, "kata.assign", "Assign issue", "Make another actor the owner of an issue.", mutating, handlers.assign)
	addTool(server, "kata.inbox", "Read inbox", "List open issues that ask an exact recipient for attention. Follow next_cursor until absent, including empty pages. Reading does not clear them. Native Events can signal changes.", read, handlers.inbox)
	addContributionTool(server, handlers, "kata.notify", "Request attention", "Send or clear an exact-recipient inbox signal. Optional re requests a comment answer; broadcasts use the daemon's bounded audience and rate limit. Identical targeted retries are no-ops unless no_replace is true, which returns a conflict. This does not change work.attention.", mutating, handlers.notify)
	addTool(server, "kata.status", "Issue status", "Show who owns or holds an issue and which actor this server writes as.", read, handlers.status)
	addContributionTool(server, handlers, "kata.unassign", "Unassign issue", "Clear an issue's owner, optionally only while an expected owner still holds it.", mutating, handlers.unassign)
}

func (h toolHandlers) assign(ctx context.Context, _ *sdkmcp.CallToolRequest, input AssignInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	owner := strings.TrimSpace(input.Owner)
	if owner == "" {
		return nil, MutationOutput{}, errors.New("owner must not be empty")
	}
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	response, err := h.options.Client.AssignIssue(ctx, &generated.AssignIssueRequestOptions{
		PathParams: &generated.AssignIssuePath{ProjectID: project.ID, Ref: ref},
		Body:       &generated.AssignIssueBody{Actor: &h.options.Actor, Owner: owner},
	})
	if err != nil {
		return nil, MutationOutput{}, err
	}
	return h.mutationResult(ctx, project, response.Issue, response.Changed, response.Reused, &response.Event)
}

func (h toolHandlers) unassign(ctx context.Context, _ *sdkmcp.CallToolRequest, input UnassignInput) (*sdkmcp.CallToolResult, MutationOutput, error) {
	var expected *string
	if input.ExpectedOwner != nil {
		if expected = optionalString(*input.ExpectedOwner); expected == nil {
			return nil, MutationOutput{}, errors.New("expected_owner must not be empty")
		}
	}
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, true)
	if err != nil {
		return nil, MutationOutput{}, err
	}
	response, err := h.options.Client.UnassignIssue(ctx, &generated.UnassignIssueRequestOptions{
		PathParams: &generated.UnassignIssuePath{ProjectID: project.ID, Ref: ref},
		Body:       &generated.UnassignIssueBody{Actor: &h.options.Actor, ExpectedOwner: expected},
	})
	if err != nil {
		return nil, MutationOutput{}, err
	}
	return h.mutationResult(ctx, project, response.Issue, response.Changed, response.Reused, &response.Event)
}

func (h toolHandlers) inbox(ctx context.Context, request *sdkmcp.CallToolRequest, input InboxInput) (*sdkmcp.CallToolResult, InboxOutput, error) {
	recipient, err := notification.NormalizeRecipient(input.For)
	if err != nil {
		return nil, InboxOutput{}, err
	}
	key := notification.MetadataKey(recipient)
	limit, err := boundedLimit(input.Limit)
	if err != nil {
		return nil, InboxOutput{}, err
	}
	h.options.Client = h.options.Client.WithResponseLimit(8 << 20)
	var listed IssueListOutput
	for {
		// Compact rows carry no body, so an imported issue with a huge one
		// cannot make even a one-row page too large to read.
		_, listed, err = h.list(ctx, request, ListInput{Project: input.Project, Status: "open", Metadata: []string{key}, Limit: limit, Cursor: input.Cursor, compact: true})
		if !errors.Is(err, kataclient.ErrResponseTooLarge) || limit == 1 {
			break
		}
		limit = max(1, limit/2)
	}
	if err != nil {
		return nil, InboxOutput{}, err
	}
	output := InboxOutput{Recipient: recipient, Requests: make([]InboxRequest, 0, len(listed.Issues)), Truncated: listed.Truncated, NextCursor: listed.NextCursor}
	for _, issue := range listed.Issues {
		if issue.oversized {
			output.Oversized = append(output.Oversized, issue.QualifiedRef)
			continue
		}
		// Skip malformed requests the same way the CLI inbox does.
		value, valid := parseInboxNotification(issue.metadata[key])
		if !valid {
			continue
		}
		handle := ""
		if value.Kind != "" && value.Re != "" {
			project, ref, targetErr := h.options.Scope.IssueTarget(ctx, h.options.Client, issue.QualifiedRef, false)
			if targetErr == nil {
				shown, showErr := h.options.Client.ShowIssue(ctx, &generated.ShowIssueRequestOptions{
					PathParams: &generated.ShowIssuePath{ProjectID: project.ID, Ref: ref},
					Query:      &generated.ShowIssueQuery{Thread: &value.Re},
				})
				if showErr == nil {
					for _, comment := range shown.Comments {
						if comment.UID == value.Re && comment.Handle != nil {
							handle = *comment.Handle
							break
						}
					}
				}
			}
		}
		fields, _ := notification.ProjectInbox(issue.metadata[key], handle)
		output.Requests = append(output.Requests, InboxRequest{
			IssueUID: issue.UID, ProjectUID: issue.projectUID, Ref: issue.Ref, QualifiedRef: issue.QualifiedRef, WebURL: issue.WebURL, Title: issue.Title,
			From: fields.From, FromAddress: fields.FromAddress, Teammate: fields.Teammate, Message: fields.Message,
			Re: fields.Re, Kind: fields.Kind, Broadcast: fields.Broadcast,
		})
	}
	return successResult(), output, nil
}

func (h toolHandlers) status(ctx context.Context, _ *sdkmcp.CallToolRequest, input StatusInput) (*sdkmcp.CallToolResult, StatusOutput, error) {
	project, ref, err := h.options.Scope.IssueTarget(ctx, h.options.Client, input.Ref, false)
	if err != nil {
		return nil, StatusOutput{}, err
	}
	shown, err := h.options.Client.ShowIssue(ctx, &generated.ShowIssueRequestOptions{
		PathParams: &generated.ShowIssuePath{ProjectID: project.ID, Ref: ref},
	})
	if err != nil {
		return nil, StatusOutput{}, err
	}
	project, err = h.currentIssueProject(ctx, project, issueFromShow(shown.Issue))
	if err != nil {
		return nil, StatusOutput{}, err
	}
	instance, err := h.options.Client.Instance(ctx)
	if err != nil {
		return nil, StatusOutput{}, err
	}
	issue := shown.Issue
	output := StatusOutput{
		Project: project, Ref: outputRef(h.options.Scope.Mode(), issue.ShortID, project.Name+"#"+issue.ShortID), QualifiedRef: project.Name + "#" + issue.ShortID,
		Status: issue.Status, Revision: issue.Revision, Owner: issue.Owner,
		AssignmentExpiresOn: formatOptionalTime(issue.AssignmentExpiresOn),
		PendingLeaseCount:   len(shown.PendingLeases),
		Actor:               h.options.Actor, ActorSource: "startup",
		AuthKind: instance.Auth.Kind, Instance: instance.InstanceUID,
	}
	if shown.TimedClaimActor != nil {
		output.TimedClaimActor = *shown.TimedClaimActor
	}
	if instance.Auth.Actor != nil && *instance.Auth.Actor != "" {
		output.Actor, output.ActorSource = *instance.Auth.Actor, "daemon"
	}
	if output.AuthKind == "" {
		output.AuthKind = "unknown"
	}
	now := time.Now().UTC()
	if shown.LeaseHubNow != nil && !shown.LeaseHubNow.IsZero() {
		now = shown.LeaseHubNow.UTC()
	}
	output.Hold = issueHold(issue.Status, issue.Owner, issue.AssignmentExpiresOn, shown.Lease, len(shown.PendingLeases), now)
	if lease := shown.Lease; lease != nil {
		output.Holder, output.HolderInstance, output.LeaseKind = lease.Holder, lease.HolderInstanceUID, lease.ClaimKind
		output.LeaseExpiresAt = formatOptionalTime(lease.ExpiresAt)
	}
	return successResult(), output, nil
}

// issueHold matches the CLI status hold projection.
func issueHold(status string, owner *string, assignmentExpiresOn *time.Time, lease *generated.IssueClaimOut, pending int, now time.Time) string {
	switch {
	case status == "closed":
		return "closed"
	case lease != nil && lease.ClaimKind == "timed" && lease.ExpiresAt != nil && !lease.ExpiresAt.After(now):
		return "expired"
	case lease != nil:
		return "active"
	case pending > 0:
		return "pending"
	case owner == nil || *owner == "":
		return "unassigned"
	case assignmentExpiresOn != nil && !assignmentExpiresOn.After(now):
		return "expired"
	default:
		return "assigned"
	}
}
