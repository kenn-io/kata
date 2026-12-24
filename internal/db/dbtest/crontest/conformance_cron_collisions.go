package crontest

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// Only live/enabled peers of the same delivery and project count; candidate
// updates exclude their own retained row and validation never writes.
func checkCronValidateCollisions(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	project, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := s.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	job := cronValidationJob()
	put := func(projectID int64, name string, def cron.JobDefinition) db.CronJob {
		t.Helper()
		j, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: projectID, Name: name, Definition: def, Actor: "operator"})
		require.NoError(t, err)
		return j
	}
	candidate := put(project.ID, "Candidate", job)
	peer := put(project.ID, "Daily review", job)
	put(other.ID, "Other project", job)
	disabled := job
	disabled.Enabled = false
	put(project.ID, "Disabled", disabled)
	// Delivery admission belongs to the storage read, before parent lookups.
	parent, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Native peer parent", Author: "operator"})
	require.NoError(t, err)
	native := job
	native.Action = cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}
	native.Issue = &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review"}
	native.Overlap = "allow"
	put(project.ID, "Native peer", native)
	deleted := put(project.ID, "Deleted", job)
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: deleted.UID, ExpectedEventUID: deleted.DefinitionEventUID, Name: deleted.Name, Definition: job, Actor: "operator", Deleted: true})
	require.NoError(t, err)
	noInstant := job
	noInstant.Trigger = cron.Trigger{Kind: "interval", IntervalSeconds: 60}
	put(project.ID, "Adapter interval", noInstant)
	// Current writes refuse a schedule that never fires; a retained row written
	// by an older daemon can still hold one.
	dormant := put(project.ID, "Dormant", noInstant)
	noInstant.Trigger = cron.Trigger{Kind: "cron", Cron: "@none"}
	legacy, err := json.Marshal(noInstant)
	require.NoError(t, err)
	q := s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = q.ExecContext(ctx, `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, string(legacy), dormant.UID)
	require.NoError(t, err)
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	from := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	in := db.CronValidationInput{ProjectID: project.ID, UID: candidate.UID, ExpectedEventUID: candidate.DefinitionEventUID, Name: candidate.Name, Raw: raw, From: from, Count: 1}
	before, err := dbtest.CollectImportRecords(ctx, s, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	out, err := s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.NotNil(t, out.Schedule.Collisions)
	clashes := out.Schedule.Collisions
	require.False(t, clashes.Truncated)
	require.Equal(t, 2, clashes.Skipped)
	require.Len(t, clashes.Items, 1)
	require.Equal(t, 7, clashes.Items[0].Occurrences)
	require.Equal(t, []cron.CollisionPeer{{UID: peer.UID, Name: peer.Name}}, clashes.Items[0].Peers)
	after, err := dbtest.CollectImportRecords(ctx, s, db.ExportFilter{IncludeDeleted: true})
	require.NoError(t, err)
	require.Equal(t, before, after)
	// Undecodable stored definitions are informational omissions, not errors.
	_, err = q.ExecContext(ctx, `UPDATE cron_jobs SET definition_json='{"version":1,"unknown":1}' WHERE uid=$1`, peer.UID)
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.Empty(t, out.Schedule.Collisions.Items)
	require.Equal(t, 3, out.Schedule.Collisions.Skipped)
	for _, trigger := range []cron.Trigger{{Kind: "manual"}, {Kind: "interval", IntervalSeconds: 60}, {Kind: "cron", Cron: "@every 1h"}} {
		job.Trigger = trigger
		in.UID = ""
		in.ExpectedEventUID = ""
		in.Raw, err = json.Marshal(job)
		require.NoError(t, err)
		out, err = s.ValidateCronJob(ctx, in)
		require.NoError(t, err)
		require.True(t, out.Valid)
		require.Nil(t, out.Schedule.Collisions)
	}
	return nil
}

// Native parent/progress omissions follow live dispatch eligibility and share
// the non-locking snapshot reads used by the core validation preflight.
func checkCronValidateNativeCollisions(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	project, _, candidate, progress := dbtest.RecurringFixture(t, s, "latest")
	// An adapter fire coincides with native progress, but must be excluded
	// by delivery admission rather than merged into the native peer set.
	adapter := cronValidationJob()
	adapter.Trigger = cron.Trigger{Kind: "once", At: progress.Anchor.Add(2 * time.Hour).Format(time.RFC3339Nano)}
	_, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Adapter peer", Definition: adapter, Actor: "operator"})
	require.NoError(t, err)
	q := s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	for _, state := range []string{"open", "closed", "deleted", "disabled", "missing-progress", "corrupt-progress", "non-object-progress", "missing-parent", "zz-oversized-metadata"} {
		parent, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Peer parent", Author: "operator"})
		require.NoError(t, err)
		definition := candidate.Definition
		definition.Enabled = state != "disabled"
		copyIssue := *definition.Issue
		definition.Issue = &copyIssue
		definition.Issue.ParentUID = parent.UID
		peer, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: state, Definition: definition, Actor: "operator"})
		require.NoError(t, err)
		metadata, err := json.Marshal(map[string]any{"cron.progress." + peer.UID: progress})
		require.NoError(t, err)
		_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, string(metadata), parent.ID)
		require.NoError(t, err)
		switch state {
		case "closed":
			_, _, _, err = s.CloseIssue(ctx, parent.ID, "done", "operator", "Close this recurring parent for the conformance fixture", nil)
		case "deleted":
			_, _, _, err = s.SoftDeleteIssue(ctx, parent.ID, "operator", "")
		case "disabled", "missing-progress":
			_, err = q.ExecContext(ctx, `UPDATE issues SET metadata='{}' WHERE id=$1`, parent.ID)
		case "corrupt-progress":
			_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, fmt.Sprintf(`{"cron.progress.%s":{}}`, peer.UID), parent.ID)
		case "non-object-progress":
			_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, fmt.Sprintf(`{"cron.progress.%s":[]}`, peer.UID), parent.ID)
		case "missing-parent":
			definition.Issue.ParentUID = "01ARZ3NDEKTSV4RRFFQ69G5FAA"
			raw, marshalErr := json.Marshal(definition)
			require.NoError(t, marshalErr)
			_, err = q.ExecContext(ctx, `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, string(raw), peer.UID)
		case "zz-oversized-metadata":
			// Oversized metadata exhausts the remaining admission byte allowance.
			// The direct SQLite parent-reader test owns the pre-Scan prefix assertion.
			_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, `{"blob":"`+strings.Repeat("😀", 2<<20)+`"}`, parent.ID)
		}
		require.NoError(t, err)
	}
	raw, err := json.Marshal(candidate.Definition)
	require.NoError(t, err)
	in := db.CronValidationInput{ProjectID: project.ID, UID: candidate.UID, ExpectedEventUID: candidate.DefinitionEventUID, Name: candidate.Name, Raw: raw, From: progress.Anchor, Count: 1}
	out, err := s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.NotNil(t, out.Schedule.Collisions)
	require.Equal(t, 6, out.Schedule.Collisions.Skipped)
	require.True(t, out.Schedule.Collisions.Truncated)
	require.Len(t, out.Schedule.Collisions.Items, 1)
	require.Equal(t, "open", out.Schedule.Collisions.Items[0].Peers[0].Name)
	return nil
}

// A new native job starts with progress at its creation instant, so nothing
// fires at `from` itself; an existing job keeps its stored watermark.
func checkCronValidateFreshNativeCollision(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	project, err := s.CreateProject(ctx, "fresh-collision")
	require.NoError(t, err)
	q := s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	from := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
	native := func(parent db.Issue) cron.JobDefinition {
		return cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "cron", Cron: "0 9 * * *"}, Action: cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}, Issue: &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Daily review"}, Overlap: "allow", Catchup: "latest"}
	}
	peers := make([]db.CronJob, 0, 2)
	for _, name := range []string{"first peer", "second peer"} {
		parent, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: name, Author: "operator"})
		require.NoError(t, err)
		peer, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: name, Definition: native(parent), Actor: "operator"})
		require.NoError(t, err)
		progress := cron.RecurringProgress{Version: 1, Anchor: from.Add(-48 * time.Hour), Through: from.Add(-time.Hour)}
		metadata, err := json.Marshal(map[string]any{"cron.progress." + peer.UID: progress})
		require.NoError(t, err)
		_, err = q.ExecContext(ctx, `UPDATE issues SET metadata=$1 WHERE id=$2`, string(metadata), parent.ID)
		require.NoError(t, err)
		peers = append(peers, peer)
	}
	freshParent, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "fresh parent", Author: "operator"})
	require.NoError(t, err)
	freshUID, err := uid.New()
	require.NoError(t, err)
	raw, err := json.Marshal(native(freshParent))
	require.NoError(t, err)
	out, err := s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, UID: freshUID, Name: "fresh", Raw: raw, From: from, Count: 2})
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.Equal(t, "fresh_anchor", out.Schedule.Basis)
	require.Equal(t, from.Add(24*time.Hour), out.Schedule.Next[0].At)
	collisions := out.Schedule.Collisions
	require.NotNil(t, collisions)
	require.Len(t, collisions.Items, 1)
	require.Equal(t, out.Schedule.Next[0].At, collisions.Items[0].At, "collisions start at the first instant the new job can fire")
	require.Equal(t, 6, collisions.Items[0].Occurrences)
	require.Equal(t, 2, collisions.Items[0].PeerCount)

	// The same definition saved with progress still includes `from`.
	saved, err := json.Marshal(peers[0].Definition)
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, UID: peers[0].UID, ExpectedEventUID: peers[0].DefinitionEventUID, Name: peers[0].Name, Raw: saved, From: from, Count: 2})
	require.NoError(t, err)
	require.Equal(t, "stored_progress", out.Schedule.Basis)
	require.Len(t, out.Schedule.Collisions.Items, 1)
	require.Equal(t, from, out.Schedule.Collisions.Items[0].At)
	require.Equal(t, 7, out.Schedule.Collisions.Items[0].Occurrences)
	require.Equal(t, 1, out.Schedule.Collisions.Items[0].PeerCount)

	// A parent that no longer exists names itself instead of reporting a bare "not found".
	missing, err := uid.New()
	require.NoError(t, err)
	orphan := peers[1].Definition
	orphan.Issue.ParentUID = missing
	raw, err = json.Marshal(orphan)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, string(raw), peers[1].UID)
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, UID: peers[1].UID, ExpectedEventUID: peers[1].DefinitionEventUID, Name: peers[1].Name, Raw: raw, From: from, Count: 1})
	require.NoError(t, err)
	require.False(t, out.Valid)
	require.Len(t, out.Errors, 1)
	require.Equal(t, "ownership", out.Errors[0].Stage)
	require.Contains(t, out.Errors[0].Message, "parent issue "+missing)
	return nil
}

func checkCronValidateCollisionReadBounds(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	project, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	job := cronValidationJob()
	seed, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Seed", Definition: job, Actor: "operator"})
	require.NoError(t, err)
	q := s.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	for i := range 1025 {
		_, err = q.ExecContext(ctx, `INSERT INTO cron_jobs(uid,project_id,name,definition_json,definition_event_uid,definition_hlc_json,author,revision,created_at,updated_at) SELECT $1,project_id,$2,definition_json,$4,definition_hlc_json,author,revision,created_at,updated_at FROM cron_jobs WHERE uid=$3`, fmt.Sprintf("%026d", 2025-i), fmt.Sprintf("Peer %04d", i), seed.UID, fmt.Sprintf("%026d", 3025-i))
		require.NoError(t, err)
	}
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	in := db.CronValidationInput{ProjectID: project.ID, Name: "Candidate", Raw: raw, From: time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), Count: 1}
	out, err := s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.True(t, out.Schedule.Collisions.Truncated)
	require.Equal(t, 1024, out.Schedule.Collisions.Items[0].PeerCount)
	require.Equal(t, "Peer 0000", out.Schedule.Collisions.Items[0].Peers[0].Name, "row selection follows names before UIDs")
	// A large unpreviewable prefix exhausts the byte cap before matching
	// peers. Removing that cap must expose items and fail this assertion.
	large := job
	large.Trigger = cron.Trigger{Kind: "manual"}
	large.Options = []byte(`{"padding":"` + strings.Repeat("x", 250000) + `"}`)
	largeRaw, err := json.Marshal(large)
	require.NoError(t, err)
	_, err = q.ExecContext(ctx, `UPDATE cron_jobs SET definition_json=$1 WHERE name<$2`, string(largeRaw), "Peer 0040")
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.Empty(t, out.Schedule.Collisions.Items, "the byte budget excludes matching peers beyond the oversized prefix")
	// Binary names and same-name UID ties must survive storage admission on
	// both backends; the engine consumes this order without sorting again.
	_, err = q.ExecContext(ctx, `UPDATE cron_jobs SET definition_json=$1 WHERE project_id=$2`, string(raw), project.ID)
	require.NoError(t, err)
	ordered := []cron.CollisionPeer{}
	for i, name := range []string{"0A", "0a", "0é", "0é", "0Α", "0😀"} {
		peer := cron.CollisionPeer{UID: fmt.Sprintf("%026d", 2025-i), Name: name}
		_, err = q.ExecContext(ctx, `UPDATE cron_jobs SET name=$1 WHERE uid=$2`, name, peer.UID)
		require.NoError(t, err)
		ordered = append(ordered, peer)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Name != ordered[j].Name {
			return ordered[i].Name < ordered[j].Name
		}
		return ordered[i].UID < ordered[j].UID
	})
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.NotEmpty(t, out.Schedule.Collisions.Items)
	require.GreaterOrEqual(t, len(out.Schedule.Collisions.Items[0].Peers), len(ordered))
	require.Equal(t, ordered, out.Schedule.Collisions.Items[0].Peers[:len(ordered)])
	return nil
}
