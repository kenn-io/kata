// Package recurrence wraps github.com/teambition/rrule-go behind a small,
// date-string-oriented API. Rules are RFC-5545 RRULE strings; DTSTART
// and "after" are YYYY-MM-DD calendar dates. The rule's IANA timezone
// determines the instant of each occurrence for UNTIL comparisons.
package recurrence

import (
	"fmt"
	"regexp"
	"time"

	"github.com/teambition/rrule-go"

	"go.kenn.io/kata/internal/metadata"
)

const dateFmt = "2006-01-02"

// dateUntil matches an UNTIL given as a plain date, with no time of day.
var dateUntil = regexp.MustCompile(`(UNTIL=\d{8})(;|\s*$)`)

// Walk returns the next occurrence date strictly after `after`.
// Returns (nil, nil) when the series is exhausted (UNTIL/COUNT reached).
// Returns (nil, err) when the rule cannot be parsed or scheduled.
func Walk(rule, dtstart, tz, after string) (next *string, err error) {
	// rrule-go indexes past its calendar tables for some rules it parses, such as
	// the 53rd Monday of a month.
	defer func() {
		if recover() != nil {
			next, err = nil, fmt.Errorf("rule %q names a date outside the calendar", rule)
		}
	}()
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", tz, err)
	}
	dt, err := time.Parse(dateFmt, dtstart)
	if err != nil {
		return nil, fmt.Errorf("parse dtstart %q: %w", dtstart, err)
	}
	afterDate, err := time.Parse(dateFmt, after)
	if err != nil {
		return nil, fmt.Errorf("parse after %q: %w", after, err)
	}

	opt, cutoff, err := parseRule(rule, loc)
	if err != nil {
		return nil, fmt.Errorf("parse rrule %q: %w", rule, err)
	}
	opt.Dtstart = dt
	r, err := rrule.NewRRule(*opt)
	if err != nil {
		return nil, fmt.Errorf("build rrule: %w", err)
	}

	// Sub-day rules can return more occurrences on the same date.
	afterFormatted := afterDate.Format(dateFmt)
	n := r.After(afterDate, false)
	for !n.IsZero() {
		// Compare instants too because wall times can repeat when clocks fall back.
		if !cutoff.IsZero() {
			instant, err := metadata.ResolveLocalWallTime(n, loc)
			if err != nil {
				return nil, err
			}
			if instant.After(cutoff) {
				return nil, nil
			}
		}
		cand := n.Format(dateFmt)
		if cand > afterFormatted {
			// cand > afterFormatted is a safe lexicographic comparison for
			// YYYY-MM-DD strings — equivalent to a calendar-date comparison.
			return &cand, nil
		}
		// Same day or earlier — advance past this sub-day occurrence.
		n = r.After(n, false)
	}
	return nil, nil
}

// parseRule parses rule on a calendar without clock changes, so a missing local
// midnight cannot shift a date. A plain-date UNTIL runs through the end of that
// day. A UTC UNTIL is returned as cutoff, and the rule is bounded by the end of
// the cutoff's date in loc.
func parseRule(rule string, loc *time.Location) (*rrule.ROption, time.Time, error) {
	floating := time.FixedZone("floating", 0)
	opt, err := rrule.StrToROptionInLocation(dateUntil.ReplaceAllString(rule, "${1}T235959${2}"), floating)
	if err != nil || opt.Until.IsZero() || opt.Until.Location() == floating {
		return opt, time.Time{}, err
	}
	cutoff := opt.Until
	year, month, day := cutoff.In(loc).Date()
	opt.Until = time.Date(year, month, day, 23, 59, 59, 0, floating)
	return opt, cutoff, nil
}

// Next returns the first occurrence on or after dtstart — useful when
// materializing the initial instance of a fresh recurrence.
func Next(rule, dtstart, tz string) (*string, error) {
	dt, err := time.Parse(dateFmt, dtstart)
	if err != nil {
		return nil, err
	}
	prev := dt.AddDate(0, 0, -1).Format(dateFmt)
	return Walk(rule, dtstart, tz, prev)
}
