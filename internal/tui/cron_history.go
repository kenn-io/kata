package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/pkg/client/generated"
)

// cronProjectObservations preserves the project's loaded link order and uses
// recorded identities only. Current definitions cannot supply a missing ID.
func cronProjectObservations(runs []generated.CronRun, ref cronRef) []generated.CronRun {
	var matching []generated.CronRun
	if ref.uid == "" || (ref.kind != cronJobs && ref.kind != cronWorkflows) {
		return matching
	}
	for _, r := range runs {
		uid := r.JobUID
		if ref.kind == cronWorkflows {
			uid = r.WorkflowUID
		}
		if uid != nil && *uid == ref.uid {
			matching = append(matching, r)
		}
	}
	return matching
}

// cronObservationSummary describes observations, not occurrences or a complete
// time window. Sort a copy for the strip so navigation keeps its existing order.
func cronObservationSummary(runs []generated.CronRun, skippedRunsCommand string) string {
	if len(runs) == 0 {
		if skippedRunsCommand != "" {
			return "no matching runs in the latest project runs\n" + cronSkippedHint(skippedRunsCommand)
		}
		return "no matching runs in the latest project runs"
	}
	sample := "Sample: " + cronCount(len(runs), "observation")
	ordered := slices.Clone(runs)
	slices.SortFunc(ordered, func(a, b generated.CronRun) int {
		if n := a.CreatedAt.Compare(b.CreatedAt); n != 0 {
			return n
		}
		return cmp.Compare(a.UID, b.UID)
	})
	var counts [6]int
	var strip strings.Builder
	for _, r := range ordered {
		i := 5
		switch r.Status {
		case "succeeded":
			i = 0
		case "failed":
			i = 1
		case "cancelled":
			i = 2
		case "running":
			i = 3
		case "skipped":
			i = 4
		}
		counts[i]++
		strip.WriteByte("SFCRK?"[i])
	}
	if skippedRunsCommand != "" {
		return fmt.Sprintf("%s\nsucceeded %d · failed %d · cancelled %d · running %d · unknown %d\nOrder: %s\nOldest left, newest right; S succeeded, F failed, C cancelled, R running, ? unknown\n%s",
			sample, counts[0], counts[1], counts[2], counts[3], counts[5], strip.String(), cronSkippedHint(skippedRunsCommand))
	}
	return fmt.Sprintf("%s\nsucceeded %d · failed %d · cancelled %d · running %d · skipped %d · unknown %d\nOrder: %s\nOldest left, newest right; S succeeded, F failed, C cancelled, R running, K skipped, ? unknown",
		sample, counts[0], counts[1], counts[2], counts[3], counts[4], counts[5], strip.String())
}

// cronSkippedHint tells the reader of a run list loaded without skipped runs
// the command that lists them for the selection the list was loaded for.
func cronSkippedHint(command string) string {
	return "Skipped runs are not loaded here; list them with " + command
}

// skippedRunsCommand is the CLI command listing skipped runs for the selected
// project and, when a named catalog daemon is active, that daemon.
func skippedRunsCommand(project string, daemon daemonTarget) string {
	command := "kata cron run list --status skipped --project " + shellArg(project)
	if !daemon.Implicit && daemon.Name != "" {
		command += " --daemon " + shellArg(daemon.Name)
	}
	return command
}

// shellArg quotes s for a POSIX shell unless it is only [A-Za-z0-9._-].
func shellArg(s string) string {
	plain := s != "" && strings.IndexFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '-'
	}) < 0
	if plain {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
