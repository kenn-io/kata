package crondb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// DefinitionVersions reads the row's winner and its events in one statement,
// so a concurrent edit cannot mark an inconsistent current version. History
// stays readable without a row, as when the winning workflow document is null
// or unsupported and cannot be stored; no version is then current. job selects
// a fixed table and event prefix, never a caller-supplied SQL identifier.
func (a CronSQL) DefinitionVersions(ctx context.Context, in db.CronVersionList, job bool) (db.CronVersionPage, error) {
	if in.Limit < 0 || in.Limit > 100 {
		return db.CronVersionPage{}, fmt.Errorf("%w: limit must be between 0 and 100", cron.ErrInvalid)
	}
	if in.Limit == 0 {
		in.Limit = 20
	}
	in.UID = strings.ToUpper(in.UID)
	in.BeforeEventUID = strings.ToUpper(in.BeforeEventUID)
	if in.BeforeEventUID != "" && !db.CronUID(in.BeforeEventUID) {
		return db.CronVersionPage{}, fmt.Errorf("%w: invalid version cursor", cron.ErrInvalid)
	}
	prefix := "cron.workflow."
	if job {
		prefix = "cron.job."
	}
	payloadUID := `json_extract(e.payload,'$.uid')`
	if a.Postgres {
		payloadUID = `(e.payload::jsonb ->> 'uid')`
	}
	// The explicit LIKE matches the existing partial cron index. No schema or
	// event-log scan outside the selected project's cron events is needed.
	// The one-row derived table yields the optional winner even without
	// events, and the events even without a row.
	query := `SELECT w.winner,e.uid,COALESCE(e.type,''),COALESCE(e.actor,''),COALESCE(e.origin_instance_uid,''),COALESCE(e.hlc_physical_ms,0),COALESCE(e.hlc_counter,0),COALESCE(e.payload,'{}') FROM (SELECT (SELECT d.definition_event_uid FROM ` + cronTable(job) + ` d WHERE d.project_id=$1 AND d.uid=$2) AS winner) w LEFT JOIN events e ON e.project_id=$1 AND e.type LIKE 'cron.%' AND e.type IN ($3,$4,$5,$6,$7) AND ` + payloadUID + `=$2`
	rows, err := a.Query.QueryContext(ctx, query, in.ProjectID, in.UID, prefix+"created", prefix+"updated", prefix+"deleted", prefix+"restored", prefix+"snapshot")
	if err != nil {
		return db.CronVersionPage{}, err
	}
	defer func() { _ = rows.Close() }()
	events := []db.FoldEvent{}
	var winner sql.NullString
	for rows.Next() {
		var event db.FoldEvent
		var eventUID sql.NullString
		var payload string
		if err := rows.Scan(&winner, &eventUID, &event.Type, &event.Actor, &event.OriginInstanceUID, &event.HLCPhysicalMS, &event.HLCCounter, &payload); err != nil {
			return db.CronVersionPage{}, err
		}
		if eventUID.Valid {
			event.UID = eventUID.String
			event.Payload = jsontext.Value(payload)
			// Project merge can retain an earlier project_uid inside the event.
			// SQL scopes the local project; parse validates the retained payload UID.
			events = append(events, event)
		}
	}
	if err := rows.Err(); err != nil {
		return db.CronVersionPage{}, err
	}
	if !winner.Valid && len(events) == 0 {
		return db.CronVersionPage{}, db.ErrNotFound
	}
	versions, skipped := cronVersionCandidates(events, winner.String)
	start := 0
	if in.BeforeEventUID != "" {
		index := slices.IndexFunc(versions, func(v db.CronDefinitionVersion) bool { return v.EventUID == in.BeforeEventUID })
		if index < 0 {
			return db.CronVersionPage{}, fmt.Errorf("%w: version not found", cron.ErrInvalid)
		}
		start = index + 1
	}
	end := min(start+in.Limit, len(versions))
	out := db.CronVersionPage{Versions: versions[start:end], SkippedEventUIDs: skipped}
	if end < len(versions) {
		out.NextBeforeEventUID = versions[end-1].EventUID
	}
	return out, nil
}

func cronVersionCandidates(events []db.FoldEvent, winner string) ([]db.CronDefinitionVersion, []string) {
	type candidate struct {
		version  db.CronDefinitionVersion
		clock    db.FoldClock
		envelope db.FoldClock
	}
	chosen := map[string]candidate{}
	skipped := []string{}
	for _, event := range events {
		in, value, err := parseCronDefinitionEventForHistory(event)
		if err != nil {
			skipped = append(skipped, event.UID)
			continue
		}
		snapshot := strings.HasSuffix(event.Type, ".snapshot")
		next := candidate{version: db.CronDefinitionVersion{EventUID: value.DefinitionEventUID, Operation: event.Type[strings.LastIndex(event.Type, ".")+1:], Actor: &event.Actor, DefinitionHLC: value.DefinitionHLC, Name: value.Name, Definition: in.Definition.Clone(), UpdatedAt: value.UpdatedAt, DeletedAt: value.DeletedAt, Current: value.DefinitionEventUID == winner}, clock: db.CronDefinitionClock(value), envelope: db.ClockOf(event)}
		if snapshot {
			next.version.Operation = "baseline"
			next.version.Actor = nil
		}
		previous, exists := chosen[value.DefinitionEventUID]
		if !exists || db.CompareClock(next.clock, previous.clock) > 0 || (db.CompareClock(next.clock, previous.clock) == 0 && db.CompareClock(next.envelope, previous.envelope) < 0) {
			chosen[value.DefinitionEventUID] = next
		}
	}
	ordered := make([]candidate, 0, len(chosen))
	for _, value := range chosen {
		ordered = append(ordered, value)
	}
	slices.SortFunc(ordered, func(a, b candidate) int { return db.CompareClock(b.clock, a.clock) })
	versions := make([]db.CronDefinitionVersion, 0, len(ordered))
	for _, value := range ordered {
		versions = append(versions, value.version)
	}
	slices.Sort(skipped)
	return versions, skipped[:min(20, len(skipped))]
}
