package pgstore

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// isNULRefusal reports whether PostgreSQL refused a value that can hold a NUL
// character: 22021 for text and 22P05 for jsonb.
func isNULRefusal(err error) bool {
	var state interface{ SQLState() string }
	return errors.As(err, &state) && (state.SQLState() == "22021" || state.SQLState() == "22P05")
}

// nulEventError turns PostgreSQL's refusal to store a received event into a
// validation error, so the sender holds back that task and sends the rest. A
// SQLite daemon may have saved a NUL character before Kata refused it in new
// text. stored is what the insert used, which a hub can derive from event.
//
// The message leaves out where the character is: a metadata key is free text,
// and the sender reads the message to decide how much to hold back.
func nulEventError(err error, event db.RemoteEvent, stored eventInsert) error {
	if !isNULRefusal(err) {
		return err
	}
	if _, found := db.NULTextLocation([]byte(stored.Payload)); !found && !strings.ContainsRune(stored.Actor, 0) {
		return err
	}
	subject := "event " + event.EventUID
	if event.IssueUID != nil {
		subject += " of issue " + *event.IssueUID
	}
	return fmt.Errorf("%w: %s (%s) contains a NUL character (U+0000), which PostgreSQL can't store",
		db.ErrFederationIngestValidation, subject, event.Type)
}

// nameNULRecord replaces PostgreSQL's bare refusal of a NUL character with the
// record that holds it. Other errors stay as they are.
func nameNULRecord(err error, record db.ImportRecord, records []db.ImportRecord) error {
	if !isNULRefusal(err) {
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
	case *db.ProjectExport:
		subject = "project " + rec.Name
	case *db.RecurrenceExport:
		subject = "recurrence " + rec.UID
	default:
		subject = record.ImportKind() + " record"
	}
	return fmt.Errorf("import %s: %.200q contains a NUL character (U+0000), which PostgreSQL can't store", subject, location)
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
