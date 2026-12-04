package main

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/lifecycle"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.uber.org/fx"
)

// oneShot runs a one-shot command body against the CLI graph. fn asks for a
// call type below, or for a struct embedding fx.In that lists a validated
// input before one. fx builds only what fn asks for, in field and parameter
// order, so an input listed first fails before anything dials, and therefore
// before anything auto-starts, a daemon. opts add command-specific providers.
func oneShot[P any](fn func(context.Context, P) error, opts ...fx.Option) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		return lifecycle.OneShot(cmd.Context(), fn, fx.Supply(cmd, cliArgs(args), flags), cliProviders, fx.Options(opts...))
	}
}

// cliArgs are the positional arguments cobra parsed for the command.
type cliArgs []string

// workspaceStart is the absolute path project resolution starts from:
// --workspace, or the working directory.
type workspaceStart string

// cliCall is the parsed invocation.
type cliCall struct {
	cmd   *cobra.Command
	args  cliArgs
	mode  outputMode
	flags globalFlags
}

// daemonCall is an invocation connected to the selected daemon. Dialing may
// auto-start a local daemon.
type daemonCall struct {
	cliCall
	api    daemonAPI
	client *kataclient.Client
	actor  string
}

// projectCall is a daemon call bound to the project that the workspace
// binding or --project selects.
type projectCall struct {
	daemonCall
	projectID   int64
	projectName string
}

// issueCall is a daemon call bound to the issue named by the first argument.
type issueCall struct {
	daemonCall
	projectID int64
	ref       resolvedIssueRef
}

// followupComment is the validated --comment that a mutation posts once it
// lands.
type followupComment struct {
	body     string
	teammate string
}

// commentedIssueCall is an issue call for a mutation that accepts --comment.
type commentedIssueCall struct {
	issueCall
	comment followupComment
}

// post posts the follow-up comment on the call's issue. It is a no-op without
// --comment.
func (c commentedIssueCall) post() error {
	return postFollowupComment(c.api.ctx, c.api.client, c.api.baseURL, c.projectID, c.ref.RefForAPI, c.actor, c.comment.body, c.comment.teammate)
}

// mutationCall binds the issue named by the first argument for a mutation
// that sends the workspace's project selector and repairs a renamed binding.
type mutationCall struct {
	daemonCall
	project *projectMutation
	ref     resolvedIssueRef
	comment followupComment
}

var cliProviders = fx.Provide(
	func(cmd *cobra.Command, args cliArgs, g globalFlags) cliCall {
		return cliCall{cmd: cmd, args: args, mode: currentOutputMode(), flags: g}
	},
	func(g globalFlags) (workspaceStart, error) {
		start, err := resolveStartPath(g.Workspace)
		return workspaceStart(start), err
	},
	func(cmd *cobra.Command) (daemonAPI, error) { return dialDaemon(cmd.Context()) },
	func(c cliCall, a daemonAPI) (daemonCall, error) {
		client, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
		actor, _ := resolveActor(a.ctx, c.flags.As, nil)
		return daemonCall{cliCall: c, api: a, client: client, actor: actor}, err
	},
	func(start workspaceStart, d daemonCall) (projectCall, error) {
		id, name, err := resolveProjectIDAndNameWithClient(d.api, string(start))
		return projectCall{daemonCall: d, projectID: id, projectName: name}, err
	},
	func(start workspaceStart, d daemonCall) (issueCall, error) {
		pid, ref, err := resolveIssueTarget(d.cmd, d.api, string(start), d.args[0], false)
		return issueCall{daemonCall: d, projectID: pid, ref: ref}, err
	},
	newFollowupComment,
	func(f followupComment, c issueCall) (commentedIssueCall, error) {
		return commentedIssueCall{issueCall: c, comment: f}, preflightCommentTeammate(c.api, f.teammate)
	},
	func(f followupComment, start workspaceStart, d daemonCall) (mutationCall, error) {
		project, ref, err := prepareIssueMutation(d.cmd, d.api, string(start), d.args[0], false)
		if err == nil {
			err = preflightCommentTeammate(d.api, f.teammate)
		}
		return mutationCall{daemonCall: d, project: project, ref: ref, comment: f}, err
	},
)
