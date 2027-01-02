package cli

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
)

func testHintRootCmd() *cobra.Command {
	noop := func(*cobra.Command, []string) {}
	leaf := func(use string) *cobra.Command { return &cobra.Command{Use: use, Run: noop} }
	group := func(use string, children ...*cobra.Command) *cobra.Command {
		cmd := &cobra.Command{Use: use}
		cmd.AddCommand(children...)
		return cmd
	}
	root := &cobra.Command{Use: "kata"}
	root.AddCommand(
		group("projects", leaf("remove"), leaf("restore"), leaf("create")),
		group("cron", leaf("pause"), leaf("resume"), group("job", leaf("resume"))),
		group("federation",
			leaf("leave"),
			leaf("enable"),
			leaf("join"),
			group("root-key", leaf("repin")),
		),
		group("bridge", leaf("unbind"), leaf("resume")),
		group("daemon", leaf("restart")),
		group("docbank", leaf("setup")),
		leaf("doctor"),
		leaf("init"),
		leaf("restore"),
		leaf("schedule"),
		leaf("show"),
	)
	return root
}

func TestScopeDaemonHintWithRoot(t *testing.T) {
	root := testHintRootCmd()
	const flags = " --daemon team"

	for _, tc := range []struct {
		name  string
		flags string
		in    string
		want  string
	}{
		{
			name:  "projects remove in backticks",
			flags: flags,
			in:    "run `kata projects remove id:3` first",
			want:  "run `kata projects remove --daemon team id:3` first",
		},
		{
			name:  "projects restore in backticks keeps restore substring",
			flags: flags,
			in:    "run `kata projects restore id:4` or pick a different name",
			want:  "run `kata projects restore --daemon team id:4` or pick a different name",
		},
		{
			name:  "projects restore in double quotes",
			flags: flags,
			in:    `run "kata projects restore id:4"`,
			want:  `run "kata projects restore --daemon team id:4"`,
		},
		{
			name:  "projects restore in single quotes",
			flags: flags,
			in:    "project attic is archived; run 'kata projects restore id:4' to bring it back",
			want:  "project attic is archived; run 'kata projects restore --daemon team id:4' to bring it back",
		},
		{
			name:  "projects create before double dash",
			flags: flags,
			in:    "run kata projects create -- '-flag'",
			want:  "run kata projects create --daemon team -- '-flag'",
		},
		{
			name:  "federation leave",
			flags: flags,
			in:    "run `kata federation leave id:3` first",
			want:  "run `kata federation leave --daemon team id:3` first",
		},
		{
			name:  "federation root-key repin",
			flags: flags,
			in:    "restore the pinned federation-root.key and restart the daemon, or run kata federation root-key repin --project id:3",
			want:  "restore the pinned federation-root.key and restart the daemon, or run kata federation root-key repin --daemon team --project id:3",
		},
		{
			name:  "multiple cron commands in one hint",
			flags: flags,
			in:    "on the same daemon, pause the target with kata cron pause --project id:1, or resume the source with kata cron resume --project id:2, then merge",
			want:  "on the same daemon, pause the target with kata cron pause --daemon team --project id:1, or resume the source with kata cron resume --daemon team --project id:2, then merge",
		},
		{
			name:  "three-level cron job resume",
			flags: flags,
			in:    "repair it with kata cron job resume 01J00000000000000000000000 --discard-missed --project id:2, then merge",
			want:  "repair it with kata cron job resume --daemon team 01J00000000000000000000000 --discard-missed --project id:2, then merge",
		},
		{
			name:  "multiple bridge commands",
			flags: flags,
			in:    "resolve the cause of the pause, then run kata bridge resume 'proj#abc4', or run kata bridge unbind 'proj#abc4'",
			want:  "resolve the cause of the pause, then run kata bridge resume --daemon team 'proj#abc4', or run kata bridge unbind --daemon team 'proj#abc4'",
		},
		{
			name:  "idempotency deleted restore",
			flags: flags,
			in:    "run `kata restore abc4` or use a fresh key",
			want:  "run `kata restore --daemon team abc4` or use a fresh key",
		},
		{
			name:  "later sentence daemon flag does not suppress earlier command",
			flags: flags,
			in:    "If this issue already repeats on this computer, stop that first with kata schedule <ref> --repeat - here. Then set up the repeat on the project's owning hub with --daemon <hub-name>.",
			want:  "If this issue already repeats on this computer, stop that first with kata schedule --daemon team <ref> --repeat - here. Then set up the repeat on the project's owning hub with --daemon <hub-name>.",
		},
		{
			name:  "does not duplicate existing daemon flag",
			flags: flags,
			in:    "run `kata projects remove --daemon other id:3` first",
			want:  "run `kata projects remove --daemon other id:3` first",
		},
		{
			name:  "does not rewrite local-host or other-daemon commands",
			flags: flags,
			in:    "Run kata doctor on the daemon host, run `kata docbank setup` on the project's root hub, (`kata daemon restart` keeps the old one), enable on hub: kata federation enable, get a fresh `kata federation join` command",
			want:  "Run kata doctor on the daemon host, run `kata docbank setup` on the project's root hub, (`kata daemon restart` keeps the old one), enable on hub: kata federation enable, get a fresh `kata federation join` command",
		},
		{
			name:  "leaves prose and non-runnable command groups untouched",
			flags: flags,
			in:    "no kata project is attached; see kata projects for details",
			want:  "no kata project is attached; see kata projects for details",
		},
		{
			name:  "empty flags leaves hint unchanged",
			flags: "",
			in:    "run `kata projects remove id:3` first",
			want:  "run `kata projects remove id:3` first",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scopeDaemonHintWithRoot(root, tc.in, tc.flags)
			assert.Equal(t, tc.want, got)
		})
	}
}
