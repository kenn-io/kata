package schedtext

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/pkg/client/generated"
)

// Cron words a trigger for a table cell, such as "Weekdays 09:00".
func Cron(t generated.TriggerResponse) string {
	return formatCron(t, false)
}

// CronDetail is Cron with the raw expression after a label.
func CronDetail(t generated.TriggerResponse) string {
	return formatCron(t, true)
}

func formatCron(t generated.TriggerResponse, includeRaw bool) string {
	value := t.Kind
	switch t.Kind {
	case "cron":
		value = deref(t.Cron)
		if label, ok := CronLabel(value); ok {
			if includeRaw {
				value = label + " · " + value
			} else {
				value = label
			}
		}
	case "interval":
		value = "every " + (time.Duration(deref(t.IntervalSeconds)) * time.Second).String()
	case "once":
		value = "once " + deref(t.At)
		if at, err := time.Parse(time.RFC3339Nano, deref(t.At)); err == nil {
			zone := time.UTC
			if deref(t.Timezone) != "" {
				if loc, err := time.LoadLocation(deref(t.Timezone)); err == nil {
					zone = loc
				}
			}
			value = "once " + at.In(zone).Format("2006-01-02 15:04")
		}
	case "issue-deadline":
		if lead := deref(t.LeadSeconds); lead > 0 {
			value += ", " + cronLead(lead) + " before"
		}
	}
	if zone := deref(t.Timezone); zone != "" && zone != "UTC" {
		value += " (" + zone + ")"
	}
	return value
}

func cronLead(seconds int64) string {
	for _, unit := range []struct {
		seconds int64
		name    string
	}{{86400, "day"}, {3600, "hour"}, {60, "minute"}, {1, "second"}} {
		if seconds%unit.seconds == 0 {
			count := seconds / unit.seconds
			name := unit.name
			if count != 1 {
				name += "s"
			}
			return fmt.Sprintf("%d %s", count, name)
		}
	}
	return ""
}

// CronLabel names only simple, unambiguous schedules. The shared parser
// remains authoritative; unfamiliar syntax stays visible as the raw expression.
func CronLabel(expr string) (string, bool) {
	if _, err := cron.ParseCron(expr); err != nil {
		return "", false
	}
	switch strings.TrimSpace(expr) {
	case "@hourly":
		return "Hourly", true
	case "@daily", "@midnight":
		return "Daily 00:00", true
	case "@weekly":
		return "Sundays 00:00", true
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 || fields[2] != "*" || fields[3] != "*" {
		return "", false
	}
	minute, ok := cronDecimal(fields[0])
	if !ok {
		return "", false
	}
	if fields[1] == "*" && fields[4] == "*" {
		if minute == 0 {
			return "Hourly", true
		}
		return fmt.Sprintf("Hourly at :%02d", minute), true
	}
	hour, ok := cronDecimal(fields[1])
	if !ok {
		return "", false
	}
	day := fields[4]
	label := "Daily"
	switch {
	case day == "*":
	case day == "1-5":
		label = "Weekdays"
	case len(day) == 1 && day[0] >= '0' && day[0] <= '7':
		label = [...]string{"Sundays", "Mondays", "Tuesdays", "Wednesdays", "Thursdays", "Fridays", "Saturdays", "Sundays"}[day[0]-'0']
	default:
		return "", false
	}
	return fmt.Sprintf("%s %02d:%02d", label, hour, minute), true
}

// cronDecimal recognizes decimal syntax after ParseCron has validated bounds.
func cronDecimal(text string) (int, bool) {
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(text)
	return n, err == nil
}

func deref[T any](value *T) T {
	if value == nil {
		var zero T
		return zero
	}
	return *value
}
