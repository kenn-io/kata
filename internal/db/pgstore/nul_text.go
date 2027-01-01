package pgstore

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// rejectNULEventText refuses an event from another daemon that holds a NUL
// character. SQLite daemons may have saved one before Kata refused it in new
// text and still exchange it, but PostgreSQL can't store it. Call it only where
// the event is stored: a hub acknowledges some events without storing them, and
// refusing those would stop a spoke that syncs today.
func rejectNULEventText(event db.RemoteEvent) error {
	location, found := db.NULTextLocation(event.Payload)
	if !found && strings.ContainsRune(event.Actor, 0) {
		location, found = "/actor", true
	}
	if !found {
		return nil
	}
	subject := "event " + event.EventUID
	if event.IssueUID != nil {
		subject += " of issue " + *event.IssueUID
	}
	return fmt.Errorf("%w: %s (%s) contains a NUL character (U+0000) in %q, which PostgreSQL can't store",
		db.ErrFederationIngestValidation, subject, event.Type, location)
}

// nameNULRecord replaces PostgreSQL's bare refusal of a NUL character with the
// record that holds it. Other errors stay as they are.
func nameNULRecord(err error, record db.ImportRecord, records []db.ImportRecord) error {
	var state interface{ SQLState() string }
	if !errors.As(err, &state) || (state.SQLState() != "22021" && state.SQLState() != "22P05") {
		return err
	}
	raw, marshalErr := json.Marshal(record)
	if marshalErr != nil {
		return err
	}
	location, found := db.NULTextLocation(raw)
	if !found {
		return err
	}
	var subject string
	switch rec := record.(type) {
	case *db.IssueExport:
		subject = "issue " + replayIssueName(records, rec.ID)
	case *db.CommentExport:
		subject = "comment " + rec.UID + " on issue " + replayIssueName(records, rec.IssueID)
	case *db.EventExport:
		subject = "event " + rec.UID + " (" + rec.Type + ")"
		if rec.IssueID != nil {
			subject += " of issue " + replayIssueName(records, *rec.IssueID)
		} else if rec.IssueUID != nil {
			subject += " of issue " + *rec.IssueUID
		}
	case *db.RecurrenceExport:
		subject = "recurrence " + rec.UID
	default:
		subject = record.ImportKind() + " record"
	}
	return fmt.Errorf("import %s: %q contains a NUL character (U+0000), which PostgreSQL can't store", subject, location)
}

// replayIssueName names an issue the way people refer to it, as project#abc4.
func replayIssueName(records []db.ImportRecord, issueID int64) string {
	projects := map[int64]string{}
	for _, record := range records {
		switch rec := record.(type) {
		case *db.ProjectExport:
			projects[rec.ID] = rec.Name
		case *db.IssueExport:
			if rec.ID == issueID {
				return projects[rec.ProjectID] + "#" + rec.ShortID
			}
		}
	}
	return fmt.Sprintf("%d", issueID)
}
