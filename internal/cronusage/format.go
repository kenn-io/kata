// Package cronusage formats the daemon's live usage response for terminal clients.
package cronusage

import (
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/pkg/client/generated"
)

type usageAmountMode int

const (
	usageRounded usageAmountMode = iota
	usageLowerBound
	usagePartialDetail
)

func usageAmount(value int64, estimated bool, mode usageAmountMode) string {
	prefix := ""
	if estimated {
		prefix = "~"
	}
	if mode != usageRounded && value > 0 && (value < 10000 || (mode == usagePartialDetail && value%10000 >= 5000)) {
		return fmt.Sprintf("%s$%d.%s", prefix, value/1000000, strings.TrimRight(fmt.Sprintf("%06d", value%1000000), "0"))
	}
	cents := value / 10000
	if mode != usageLowerBound && value%10000 >= 5000 {
		cents++
	}
	if value > 0 && cents == 0 {
		return prefix + "<$0.01"
	}
	return fmt.Sprintf("%s$%d.%02d", prefix, cents/100, cents%100)
}

// Validate rejects states the client cannot describe.
func Validate(usage generated.RunUsage) error {
	if err := usage.Validate(); err == nil {
		return nil
	}
	if err := usage.State.Validate(); err != nil {
		return errors.New("unsupported cron usage state")
	}
	for _, session := range usage.Sessions {
		if err := session.State.Validate(); err != nil {
			return errors.New("unsupported cron session usage state")
		}
	}
	return errors.New("invalid cron usage response")
}

// Total keeps partial totals at or below the amount known so far.
func Total(usage generated.RunUsage) string {
	total := "no sessions"
	switch usage.State {
	case "unknown":
		total = "unknown"
	case "complete", "partial":
		if usage.CostMicrodollars == nil {
			total = "unknown"
			break
		}
		total = usageAmount(*usage.CostMicrodollars, usage.Estimated, usageRounded)
		if usage.State == "partial" {
			total = usageAmount(*usage.CostMicrodollars, usage.Estimated, usageLowerBound)
			missing := 0
			for _, s := range usage.Sessions {
				if s.State != "priced" {
					missing++
				}
			}
			total += "+"
			if missing > 0 {
				total += fmt.Sprintf(" (%d of %d sessions not priced)", missing, len(usage.Sessions))
			}
		}
	}
	return total
}

// Session describes a price or the reason this session could not be priced.
func Session(s generated.RunSession, partial bool) string {
	desc := "AgentsView unavailable"
	switch s.State {
	case "priced":
		if s.CostMicrodollars != nil {
			mode := usageRounded
			if partial {
				mode = usagePartialDetail
			}
			desc = usageAmount(*s.CostMicrodollars, s.CostSource != nil && (*s.CostSource == "computed" || *s.CostSource == "mixed"), mode)
		}
	case "unpriced":
		desc = "unpriced"
		if len(s.UnpricedModels) > 0 {
			desc += " (" + textsafe.Line(strings.Join(s.UnpricedModels, ", ")) + ")"
		}
	case "no_usage":
		desc = "no usage recorded"
	case "not_found":
		desc = "not in AgentsView yet"
	case "ambiguous":
		desc = "ambiguous session"
		if len(s.Candidates) > 0 {
			desc += " (" + textsafe.Line(strings.Join(s.Candidates, ", ")) + ")"
		}
	case "unsupported_version":
		desc = "unsupported AgentsView API version"
	case "budget_exhausted":
		desc = "usage lookup budget exhausted; retry"
	case "agent_mismatch":
		desc = "agent mismatch; check the recorded agent"
	case "unauthorized":
		desc = "AgentsView rejected Kata's token"
	}
	return desc
}

// MatchesSessions reports whether usage prices exactly the sessions a run recorded.
func MatchesSessions(summary generated.SummaryResponse, usage generated.RunUsage) bool {
	if (summary.SessionsIncomplete != nil && *summary.SessionsIncomplete) != usage.SessionsIncomplete || len(summary.Sessions) != len(usage.Sessions) {
		return false
	}
	for i, session := range summary.Sessions {
		if session.Agent != usage.Sessions[i].Agent || session.SessionID != usage.Sessions[i].SessionID {
			return false
		}
	}
	return true
}

// RecordedCost shows the exact cost a run reported for itself, to the micro.
func RecordedCost(micros int64, currency string) string {
	fraction := strings.TrimRight(fmt.Sprintf("%06d", micros%1000000), "0")
	fraction += strings.Repeat("0", max(2-len(fraction), 0))
	return fmt.Sprintf("%d.%s %s", micros/1000000, fraction, currency)
}
