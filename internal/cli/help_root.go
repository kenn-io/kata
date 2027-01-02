package cli

import (
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/kit/cliargs"
)

// applyRootHelp keeps the discoverable CLI guide and grouping in one place.
func applyRootHelp(root *cobra.Command) {
	cobra.AddTemplateFunc("kataGlobalFlags", KataGlobalFlags)
	root.Short = "issue tracker for coding agents"
	root.Long = kataRootHelp
	for _, group := range []cobra.Group{
		{ID: "find", Title: "Find and read work:"},
		{ID: "change", Title: "Change issues:"},
		{ID: "coord", Title: "Coordinate agents:"},
		{ID: "setup", Title: "Set up and diagnose:"},
		{ID: "admin", Title: "Administer (rarely needed by agents):"},
	} {
		root.AddGroup(&group)
	}
	for _, child := range root.Commands() {
		child.GroupID = kataCommandGroups[child.Name()]
	}
	root.SetHelpCommandGroupID("setup")
	root.SetCompletionCommandGroupID("setup")
	root.SetUsageTemplate(kataUsageTemplate)
}

var kataCommandGroups = map[string]string{
	"cli":                 "find",
	"search":              "find",
	"list":                "find",
	"ready":               "find",
	"next":                "find",
	"show":                "find",
	"brief":               "find",
	"evidence":            "find",
	"status":              "find",
	"inbox":               "find",
	"labels":              "find",
	"whoami":              "find",
	"create":              "change",
	"edit":                "change",
	"comment":             "change",
	"claim":               "change",
	"assign":              "change",
	"unassign":            "change",
	"label":               "change",
	"meta":                "change",
	"checklist":           "change",
	"docbank":             "change",
	"schedule":            "change",
	"deadline":            "change",
	"notify":              "change",
	"move":                "change",
	"close":               "change",
	"reopen":              "change",
	"wait":                "coord",
	"events":              "coord",
	"digest":              "coord",
	"audit":               "coord",
	"quickstart":          "coord",
	"agent-hook":          "coord",
	"agent-contract-hook": "coord",
	"cron":                "admin",
	"agent":               "setup",
	"init":                "setup",
	"doctor":              "setup",
	"health":              "setup",
	"daemon":              "setup",
	"mcp":                 "setup",
	"ui":                  "setup",
	"tui":                 "setup",
	"update":              "setup",
	"version":             "setup",
	"projects":            "admin",
	"tokens":              "admin",
	"teams":               "admin",
	"storage":             "admin",
	"federation":          "admin",
	"sync":                "admin",
	"bridge":              "admin",
	"connector":           "admin",
	"export":              "admin",
	"import":              "admin",
	"openapi":             "admin",
	"delete":              "admin",
	"restore":             "admin",
	"purge":               "admin",
}

// KataGlobalFlags lists the global flags of cmd for its help text.
func KataGlobalFlags(cmd *cobra.Command) string {
	var names []string
	cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
		if flag.Hidden {
			return
		}
		name := "--" + flag.Name
		if flag.Shorthand != "" && flag.ShorthandDeprecated == "" {
			name = "-" + flag.Shorthand + "/" + name
		}
		if flag.Value.Type() != "bool" {
			name += " <" + flag.Value.Type() + ">"
		}
		names = append(names, name)
	})
	return strings.Join(names, ", ")
}

const kataRootHelp = `Agents: find the right command with: kata cli search "<what you want to do>"

Kata is an issue tracker for coding agents and the people who direct them.
Commands talk to a kata daemon (local and auto-started by default;
KATA_SERVER selects a remote one) and act on the project bound to the
current directory.

Agent workflow (add --agent to each command):
  kata agent setup                                      # connect Claude Code, Codex, oh-my-pi or OpenCode
  kata search "<one or two distinctive words>" --agent  # 1. reuse an existing issue first
  kata create "<title>" --body "<context>" --idempotency-key <stable-key> --agent
  kata claim <ref> --ttl 2h --agent                     # 2. take ownership; renew the same way, without --if-unowned
  kata close <ref> --done -m "<what changed and how it was verified>" --test "<command>" --agent   # or --commit <sha>
  kata label add <ref> needs-review --agent   # not done; leave it open
Full agent contract: kata quickstart --format contract

Refs: abc4 (short id in the bound project), project#abc4 (any project), or the
26-character ULID. Legacy issue numbers such as 12 are rejected.
Project: found from .kata.toml at or above --workspace (default: cwd). Create the
binding with kata init, or pass --project <name>.
Output: human text by default. --agent prints an OK or ERR status line, then
command-specific details; --json prints the full JSON envelope for scripts.
Errors go to stderr.
Exit codes: 0 ok, 1 internal, 2 usage, 3 validation, 4 not found, 5 conflict,
6 confirmation required, 7 daemon unavailable, 8 wait timeout, 9 auth.
CLI panics exit 1 as internal errors; daemon and background task panics keep diagnostic traces.
Environment: KATA_AUTHOR actor; KATA_TEAMMATE teammate attribution.
History shows actor / claude or actor / codex for CLI writes in detected sessions.
Set KATA_TEAMMATE= to opt out. Inference never changes reply routing.
KATA_INBOX_USER inbox address (actor or actor/teammate); KATA_SERVER remote
daemon URL; KATA_HOME local daemon state; KATA_AUTH_TOKEN daemon bearer token.`

// Cobra v1.10.2 default usage template, with compact inherited flags.
const kataUsageTemplate = `Usage:{{if and .Runnable (not .Annotations.` + cliargs.HelpOnlyAnnotation + `)}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [command]{{end}}{{if gt (len .Aliases) 0}}

Aliases:
  {{.NameAndAliases}}{{end}}{{if .HasExample}}

Examples:
{{.Example}}{{end}}{{if .HasAvailableSubCommands}}{{$cmds := .Commands}}{{if eq (len .Groups) 0}}

Available Commands:{{range $cmds}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{else}}{{range $group := .Groups}}

{{.Title}}{{range $cmds}}{{if (and (eq .GroupID $group.ID) (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if not .AllChildCommandsHaveGroup}}

Additional Commands:{{range $cmds}}{{if (and (eq .GroupID "") (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

Flags:
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

Global: {{kataGlobalFlags .}}. Details: kata --help{{end}}{{if .HasHelpSubCommands}}

Additional help topics:{{range .Commands}}{{if .IsAdditionalHelpTopicCommand}}
  {{rpad .CommandPath .CommandPathPadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableSubCommands}}

Use "{{.CommandPath}} [command] --help" for more information about a command.{{end}}
`
