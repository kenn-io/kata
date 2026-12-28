package crontest

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// Validation is a read of shared document/state preconditions, with no event,
// clock, progress or definition writes, including on failed validation.
func checkCronValidate(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	p, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := s.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	job := cronValidationJob()
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	from := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	in := db.CronValidationInput{ProjectID: p.ID, Name: "  Review  ", Raw: raw, From: from, Count: 5}
	validate := func(in db.CronValidationInput, workflow bool) db.CronValidation {
		t.Helper()
		beforeEvent, err := s.MaxEventID(ctx)
		require.NoError(t, err)
		before, err := dbtest.CollectImportRecords(ctx, s, db.ExportFilter{IncludeDeleted: true})
		require.NoError(t, err)
		var out db.CronValidation
		if workflow {
			out, err = s.ValidateCronWorkflow(ctx, in)
		} else {
			out, err = s.ValidateCronJob(ctx, in)
		}
		require.NoError(t, err)
		after, err := dbtest.CollectImportRecords(ctx, s, db.ExportFilter{IncludeDeleted: true})
		require.NoError(t, err)
		require.Equal(t, before, after, "validation must not write")
		afterEvent, err := s.MaxEventID(ctx)
		require.NoError(t, err)
		require.Equal(t, beforeEvent, afterEvent, "validation emits no events or HLC ticks")
		return out
	}
	for _, count := range []int{0, 101} {
		bad := in
		bad.Count = count
		_, err := s.ValidateCronJob(ctx, bad)
		require.ErrorContains(t, err, "count must be between 1 and 100")
	}
	out := validate(in, false)
	require.True(t, out.Valid)
	require.Equal(t, "Review", out.Name)
	require.Len(t, out.Schedule.Next, 5)
	// The write route requires `enabled`, so a document without it is not valid here either.
	var members map[string]any
	require.NoError(t, json.Unmarshal(raw, &members))
	delete(members, "enabled")
	unset := in
	unset.Raw, err = json.Marshal(members)
	require.NoError(t, err)
	out = validate(unset, false)
	require.False(t, out.Valid)
	require.Equal(t, "document", out.Errors[0].Stage)
	require.Contains(t, out.Errors[0].Message, "enabled is required")
	// A save bounds the definition it stores, not the bytes it was sent in, so
	// padding and escapes that re-encode under the limit validate like they save.
	sizedWorkflow := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "review", Kind: "prompt", Prompt: "Review"}}}
	paddedWorkflow, err := json.Marshal(sizedWorkflow)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		raw      []byte
		workflow bool
	}{
		{"job whitespace", []byte("{" + strings.Repeat(" ", cron.DefinitionLimit+1) + string(raw[1:])), false},
		{"job escapes", []byte(strings.Replace(string(raw), `"`+job.Action.Prompt+`"`, `"`+strings.Repeat(`\u0061`, cron.DefinitionLimit/6+1)+`"`, 1)), false},
		{"workflow whitespace", []byte("{" + strings.Repeat(" ", cron.DefinitionLimit+1) + string(paddedWorkflow[1:])), true},
	} {
		sized := in
		sized.Raw = tc.raw
		require.Greater(t, len(sized.Raw), cron.DefinitionLimit, tc.name)
		out = validate(sized, tc.workflow)
		require.True(t, out.Valid, "%s: %v", tc.name, out.Errors)
	}
	tooLarge := in
	tooLarge.Raw = []byte(strings.Replace(string(raw), `"`+job.Action.Prompt+`"`, `"`+strings.Repeat("a", cron.DefinitionLimit)+`"`, 1))
	out = validate(tooLarge, false)
	require.False(t, out.Valid)
	require.Equal(t, "document", out.Errors[0].Stage)
	require.Contains(t, out.Errors[0].Message, "size limit")
	stored, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, Name: out.Name, Definition: job, Actor: "operator"})
	require.NoError(t, err)
	foreign, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: other.ID, Name: "Foreign", Definition: job, Actor: "operator"})
	require.NoError(t, err)
	for _, tc := range []struct{ id, expected, stage string }{
		{"", "", ""}, {"", stored.DefinitionEventUID, "revision"},
		{stored.UID, "", "revision"}, {stored.UID, foreign.DefinitionEventUID, "revision"}, {stored.UID, stored.DefinitionEventUID, ""},
		{foreign.UID, foreign.DefinitionEventUID, "revision"},
	} {
		candidate := in
		candidate.UID, candidate.ExpectedEventUID = tc.id, tc.expected
		out = validate(candidate, false)
		require.Equal(t, tc.stage == "", out.Valid)
		if tc.stage != "" {
			require.Equal(t, tc.stage, out.Errors[0].Stage)
			require.Equal(t, "cron_conflict", out.Errors[0].Code)
			require.Nil(t, out.Schedule)
		}
		if tc.id == foreign.UID {
			require.Empty(t, out.Errors[0].DefinitionEventUID)
		}
	}
	for _, tc := range []struct{ name, raw, stage string }{
		{"", `{}`, "request"}, {strings.Repeat("x", 257), `{}`, "request"}, {"Review", `[]`, "document"}, {"Review", `{"enabled":false}`, "document"},
	} {
		candidate := in
		candidate.Name, candidate.Raw = tc.name, []byte(tc.raw)
		out = validate(candidate, false)
		require.False(t, out.Valid)
		require.Equal(t, tc.stage, out.Errors[0].Stage)
		if tc.stage == "document" {
			if tc.raw == `[]` {
				require.Empty(t, out.Definition)
			} else {
				require.NotEmpty(t, out.Definition, "decoded invalid documents retain normalization")
			}
		}
	}

	workflow := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "review", Kind: "prompt", Prompt: "Review"}}}
	in.Raw, err = json.Marshal(workflow)
	require.NoError(t, err)
	require.True(t, validate(in, true).Valid)
	w, _, err := s.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: p.ID, Name: in.Name, Definition: workflow, Actor: "operator"})
	require.NoError(t, err)
	in.UID = w.UID
	require.False(t, validate(in, true).Valid)
	in.ExpectedEventUID = w.DefinitionEventUID
	require.True(t, validate(in, true).Valid)
	in.ProjectID = other.ID
	out = validate(in, true)
	require.False(t, out.Valid)
	require.Empty(t, out.Errors[0].DefinitionEventUID)
	in.ProjectID = p.ID
	deleted, _, err := s.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: p.ID, UID: w.UID, ExpectedEventUID: w.DefinitionEventUID, Name: w.Name, Definition: workflow, Actor: "operator", Deleted: true})
	require.NoError(t, err)
	out = validate(in, true)
	require.False(t, out.Valid)
	require.Equal(t, deleted.DefinitionEventUID, out.Errors[0].DefinitionEventUID)
	in.UID, in.ExpectedEventUID = strings.ToLower(w.UID), deleted.DefinitionEventUID
	require.True(t, validate(in, true).Valid, "matching tombstone revision can be restored")
	in.ProjectID = 999999
	_, err = s.ValidateCronWorkflow(ctx, in)
	require.ErrorIs(t, err, db.ErrNotFound)
	return nil
}

func checkCronValidateNative(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	p, parent, stored, progress := dbtest.RecurringFixture(t, s, "latest")
	raw, err := json.Marshal(stored.Definition)
	require.NoError(t, err)
	in := db.CronValidationInput{ProjectID: p.ID, UID: stored.UID, ExpectedEventUID: stored.DefinitionEventUID, Name: stored.Name, Raw: raw, From: progress.Anchor, Count: 3}
	out, err := s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.Equal(t, "stored_progress", out.Schedule.Basis)
	require.Equal(t, progress.Anchor.Add(2*time.Hour), out.Schedule.Next[0].At)
	before, err := s.IssueByID(ctx, parent.ID)
	require.NoError(t, err)
	paused := stored.Definition
	paused.Enabled = false
	pausedRaw, err := json.Marshal(paused)
	require.NoError(t, err)
	pausedIn := in
	pausedIn.Raw = pausedRaw
	pausedOut, err := s.ValidateCronJob(ctx, pausedIn)
	require.NoError(t, err)
	require.True(t, pausedOut.Valid)
	require.Equal(t, out.Schedule, pausedOut.Schedule)
	require.Equal(t, "paused", pausedOut.Warnings[0].Code)
	after, err := s.IssueByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, _, _, err = s.CloseIssue(ctx, parent.ID, "done", "operator", "Pause the recurring commitment while reviewing it", nil)
	require.NoError(t, err)
	closed, err := s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, closed.Valid)
	require.Equal(t, out.Schedule, closed.Schedule)
	require.Equal(t, "parent_closed", closed.Warnings[0].Code)

	deleted, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: stored.UID, ExpectedEventUID: stored.DefinitionEventUID, Name: stored.Name, Definition: stored.Definition, Actor: "operator", Deleted: true})
	require.NoError(t, err)
	in.ExpectedEventUID = deleted.DefinitionEventUID
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.Equal(t, "stored_progress", out.Schedule.Basis, "restore retains its anchor")
	changed := stored.Definition
	changed.Issue = &cron.IssuePolicy{Kind: "per-run", ParentUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Title: "Review"}
	in.Raw, err = json.Marshal(changed)
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.Equal(t, "ownership", out.Errors[0].Stage)
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: stored.UID, ExpectedEventUID: deleted.DefinitionEventUID, Name: stored.Name, Definition: changed, Actor: "operator"})
	require.EqualError(t, err, out.Errors[0].Message)
	in.Raw = raw
	// ImportReplay accepts issue snapshots with ordinary empty metadata. A
	// restored native definition without its checkpoint must keep the save guard.
	snapshot, err := dbtest.CollectImportRecords(ctx, s, db.ExportFilter{ProjectID: &p.ID, IncludeDeleted: true})
	require.NoError(t, err)
	missing := append([]db.ImportRecord(nil), snapshot...)
	for i, record := range missing {
		if issue, ok := record.(*db.IssueExport); ok && issue.UID == parent.UID {
			edited := *issue
			edited.Metadata = []byte(`{}`)
			missing[i] = &edited
		}
	}
	require.NoError(t, s.ImportReplay(ctx, missing, db.ImportOptions{}))
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.Equal(t, "ownership", out.Errors[0].Stage)
	require.Nil(t, out.Schedule)
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: stored.UID, ExpectedEventUID: deleted.DefinitionEventUID, Name: stored.Name, Definition: stored.Definition, Actor: "operator"})
	require.EqualError(t, err, out.Errors[0].Message)
	require.NoError(t, s.ImportReplay(ctx, snapshot, db.ImportOptions{}))
	// A normal live-only backup omits the tombstoned job, while preserving
	// the parent's delivery history. Restoring it produces orphan progress.
	records, err := dbtest.CollectImportRecords(ctx, s, db.ExportFilter{ProjectID: &p.ID})
	require.NoError(t, err)
	require.NoError(t, s.ImportReplay(ctx, records, db.ImportOptions{}))
	_, err = s.CronJob(ctx, p.ID, stored.UID)
	require.ErrorIs(t, err, db.ErrNotFound)
	retained, err := s.IssueByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Contains(t, retained.Metadata, "cron.progress."+stored.UID)
	in.UID, in.ExpectedEventUID = stored.UID, ""
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.Equal(t, "ownership", out.Errors[0].Stage)
	require.Nil(t, out.Schedule)
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: stored.UID, Name: stored.Name, Definition: stored.Definition, Actor: "operator"})
	require.EqualError(t, err, out.Errors[0].Message)
	adapter := stored.Definition
	adapter.Action = cron.Action{Kind: "execute", Prompt: "Review"}
	adapter.Issue = &cron.IssuePolicy{Kind: "per-run", Title: "Review"}
	adapter.Overlap = "forbid"
	converted, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: stored.UID, Name: stored.Name, Definition: adapter, Actor: "operator"})
	require.NoError(t, err)
	in.ExpectedEventUID = converted.DefinitionEventUID
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.Equal(t, "ownership", out.Errors[0].Stage, "adapter-to-native conversion shares the initialization guard")
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: p.ID, UID: stored.UID, ExpectedEventUID: converted.DefinitionEventUID, Name: stored.Name, Definition: stored.Definition, Actor: "operator"})
	require.EqualError(t, err, out.Errors[0].Message)
	in.UID = ""
	in.ExpectedEventUID = ""
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.Equal(t, "fresh_anchor", out.Schedule.Basis)
	_, err = s.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: p.UID, Enabled: true, Actor: "operator"})
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.Contains(t, out.Warnings, db.CronValidationWarning{Code: "hub_owned", Message: "native recurring writes are committed by the owning hub"})
	// A disabled hub binding refuses native writes locally rather than deferring to a hub.
	_, err = s.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleHub, HubProjectUID: p.UID, Enabled: false, Actor: "operator"})
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, in)
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.NotContains(t, out.Warnings, db.CronValidationWarning{Code: "hub_owned", Message: "native recurring writes are committed by the owning hub"})
	var warningCodes []string
	for _, warning := range out.Warnings {
		warningCodes = append(warningCodes, warning.Code)
	}
	require.Contains(t, warningCodes, "read_only")
	return nil
}

// The explicit shared dependency contract rejects missing, foreign and archived
// endpoints before previewing. It accepts a live dependency without saving it.
// A pull-only spoke answers from its replica. Validation stays valid and
// previews, and warns that a save is refused, as the real write is.
func checkCronValidateReadOnlySpoke(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	hub, err := s.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	spoke, err := s.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	_, err = s.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: hub.ID, Role: db.FederationRoleHub, HubProjectUID: hub.UID, Enabled: true})
	require.NoError(t, err)
	_, err = s.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spoke.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: hub.ID, HubProjectUID: hub.UID,
		ReplayHorizonEventID: 10, PullCursorEventID: 11, PushCursorEventID: 12, Actor: "sync-agent", AllowInsecure: true, Enabled: true,
	})
	require.NoError(t, err)
	job := cronValidationJob()
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: spoke.ID, Name: "Spoke job", Definition: job, Actor: "operator"})
	require.ErrorIs(t, err, db.ErrFederatedReadOnly)
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	out, err := s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: spoke.ID, Name: "Spoke job", Raw: raw, From: time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), Count: 1})
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.NotNil(t, out.Schedule)
	require.Equal(t, []db.CronValidationWarning{{Code: "read_only", Message: "project is a read-only spoke replica; saving is refused until push is enabled"}}, out.Warnings)

	workflow := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "review", Kind: "prompt", Prompt: "Review"}}}
	_, _, err = s.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: spoke.ID, Name: "Spoke workflow", Definition: workflow, Actor: "operator"})
	require.ErrorIs(t, err, db.ErrFederatedReadOnly)
	raw, err = json.Marshal(workflow)
	require.NoError(t, err)
	out, err = s.ValidateCronWorkflow(ctx, db.CronValidationInput{ProjectID: spoke.ID, Name: "Spoke workflow", Raw: raw})
	require.NoError(t, err)
	require.True(t, out.Valid)
	require.Len(t, out.Warnings, 1)
	require.Equal(t, "read_only", out.Warnings[0].Code)
	return nil
}

func checkCronValidateDependencies(t *testing.T, s db.Storage) error {
	ctx := t.Context()
	project, err := s.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := s.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	workflow := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "review", Kind: "prompt", Prompt: "Review"}}}
	liveWorkflow, _, err := s.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Review", Actor: "operator", Definition: workflow})
	require.NoError(t, err)
	foreignWorkflow, _, err := s.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: other.ID, Name: "Review", Actor: "operator", Definition: workflow})
	require.NoError(t, err)
	deletedWorkflow, _, err := s.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, Name: "Archived review", Actor: "operator", Definition: workflow})
	require.NoError(t, err)
	deletedWorkflow, _, err = s.PutCronWorkflow(ctx, db.PutCronWorkflow{ProjectID: project.ID, UID: deletedWorkflow.UID, ExpectedEventUID: deletedWorkflow.DefinitionEventUID, Name: deletedWorkflow.Name, Actor: "operator", Definition: workflow, Deleted: true})
	require.NoError(t, err)
	liveIssue, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Review", Author: "operator"})
	require.NoError(t, err)
	foreignIssue, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "Review", Author: "operator"})
	require.NoError(t, err)
	deletedIssue, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Archived review", Author: "operator"})
	require.NoError(t, err)
	_, _, _, err = s.SoftDeleteIssue(ctx, deletedIssue.ID, "operator", "")
	require.NoError(t, err)
	wrongKind, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Adapter", Actor: "operator", Definition: cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "latest"}})
	require.NoError(t, err)
	missing, err := uid.New()
	require.NoError(t, err)
	for _, kind := range []string{"workflow", "issue", "parent"} {
		type endpoint struct {
			uid   string
			valid bool
		}
		endpoints := []endpoint{{missing, false}}
		if kind == "workflow" {
			endpoints = append(endpoints, endpoint{liveWorkflow.UID, true}, endpoint{foreignWorkflow.UID, false}, endpoint{deletedWorkflow.UID, false}, endpoint{wrongKind.UID, false})
		} else {
			endpoints = append(endpoints, endpoint{liveIssue.UID, true}, endpoint{foreignIssue.UID, false}, endpoint{deletedIssue.UID, false})
		}
		for _, endpoint := range endpoints {
			job := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "latest"}
			switch kind {
			case "workflow":
				job.Action = cron.Action{Kind: "execute", WorkflowUID: endpoint.uid}
			case "issue":
				job.Issue = &cron.IssuePolicy{Kind: "existing", UID: endpoint.uid}
			case "parent":
				job.Action = cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}
				job.Trigger = cron.Trigger{Kind: "interval", IntervalSeconds: 60}
				job.Issue.ParentUID, job.Overlap = endpoint.uid, "allow"
			}
			raw, err := json.Marshal(job)
			require.NoError(t, err)
			before, err := s.MaxEventID(ctx)
			require.NoError(t, err)
			out, err := s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, Name: "Review", Raw: raw, From: time.Now().UTC(), Count: 1})
			require.NoError(t, err)
			require.Equal(t, endpoint.valid, out.Valid, "%s %s: %+v", kind, endpoint.uid, out.Errors)
			after, err := s.MaxEventID(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
			if !endpoint.valid {
				require.Equal(t, "dependencies", out.Errors[0].Stage)
				require.Nil(t, out.Schedule)
				_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review", Actor: "operator", Definition: job})
				require.EqualError(t, err, out.Errors[0].Message)
			}
		}
	}

	// Soft-deleted dependencies match save semantics: native jobs permit
	// enable/disable-only changes, adapter jobs permit pause-only changes,
	// and ordinary edits (or adapter resume) still require live dependencies.
	nativeParent, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Recurring parent", Author: "operator"})
	require.NoError(t, err)
	nativeDef := cron.JobDefinition{
		Version: 1, Kind: "job", Enabled: true,
		Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 60},
		Action:  cron.Action{Kind: "notify", Recipient: "current-owner-or-author"},
		Issue:   &cron.IssuePolicy{Kind: "per-run", ParentUID: nativeParent.UID, Title: "Review"},
		Overlap: "allow", Catchup: "latest",
	}
	nativeJob, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Native", Actor: "operator", Definition: nativeDef})
	require.NoError(t, err)
	_, _, _, err = s.SoftDeleteIssue(ctx, nativeParent.ID, "operator", "")
	require.NoError(t, err)

	// Native ordinary edit fails both validate and save.
	nativeEdited := nativeDef
	nativeEdited.Issue = &cron.IssuePolicy{Kind: "per-run", ParentUID: nativeParent.UID, Title: "Edited"}
	rawEdited, err := json.Marshal(nativeEdited)
	require.NoError(t, err)
	out, err := s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, UID: nativeJob.UID, ExpectedEventUID: nativeJob.DefinitionEventUID, Name: nativeJob.Name, Raw: rawEdited, From: time.Now().UTC(), Count: 1})
	require.NoError(t, err)
	require.False(t, out.Valid)
	require.Equal(t, "dependencies", out.Errors[0].Stage)
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: nativeJob.UID, ExpectedEventUID: nativeJob.DefinitionEventUID, Name: nativeJob.Name, Actor: "operator", Definition: nativeEdited})
	require.EqualError(t, err, out.Errors[0].Message)

	// Native disable-only succeeds on both validate and save.
	nativePaused := nativeDef
	nativePaused.Enabled = false
	rawPaused, err := json.Marshal(nativePaused)
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, UID: nativeJob.UID, ExpectedEventUID: nativeJob.DefinitionEventUID, Name: nativeJob.Name, Raw: rawPaused, From: time.Now().UTC(), Count: 1})
	require.NoError(t, err)
	require.True(t, out.Valid, "%+v", out.Errors)
	nativeJob, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: nativeJob.UID, ExpectedEventUID: nativeJob.DefinitionEventUID, Name: nativeJob.Name, Actor: "operator", Definition: nativePaused})
	require.NoError(t, err)

	// Native enable-only succeeds on both validate and save.
	rawResumed, err := json.Marshal(nativeDef)
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, UID: nativeJob.UID, ExpectedEventUID: nativeJob.DefinitionEventUID, Name: nativeJob.Name, Raw: rawResumed, From: time.Now().UTC(), Count: 1})
	require.NoError(t, err)
	require.True(t, out.Valid, "%+v", out.Errors)
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: nativeJob.UID, ExpectedEventUID: nativeJob.DefinitionEventUID, Name: nativeJob.Name, Actor: "operator", Definition: nativeDef})
	require.NoError(t, err)

	// Adapter job targeting an existing issue that is later soft-deleted.
	adapterTarget, _, err := s.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Adapter target", Author: "operator"})
	require.NoError(t, err)
	adapterDef := cron.JobDefinition{
		Version: 1, Kind: "job", Enabled: true,
		Trigger: cron.Trigger{Kind: "manual"},
		Action:  cron.Action{Kind: "execute", Prompt: "Review"},
		Issue:   &cron.IssuePolicy{Kind: "existing", UID: adapterTarget.UID},
		Overlap: "forbid", Catchup: "latest",
	}
	adapterJob, _, err := s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "AdapterExisting", Actor: "operator", Definition: adapterDef})
	require.NoError(t, err)
	_, _, _, err = s.SoftDeleteIssue(ctx, adapterTarget.ID, "operator", "")
	require.NoError(t, err)

	// Adapter edit while disabling fails both validate and save.
	adapterEdited := adapterDef
	adapterEdited.Enabled = false
	adapterEdited.Action.Prompt = "Changed"
	rawAdapterEdited, err := json.Marshal(adapterEdited)
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, UID: adapterJob.UID, ExpectedEventUID: adapterJob.DefinitionEventUID, Name: adapterJob.Name, Raw: rawAdapterEdited, From: time.Now().UTC(), Count: 1})
	require.NoError(t, err)
	require.False(t, out.Valid)
	require.Equal(t, "dependencies", out.Errors[0].Stage)
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: adapterJob.UID, ExpectedEventUID: adapterJob.DefinitionEventUID, Name: adapterJob.Name, Actor: "operator", Definition: adapterEdited})
	require.EqualError(t, err, out.Errors[0].Message)

	// Adapter pause-only succeeds on both validate and save.
	adapterPaused := adapterDef
	adapterPaused.Enabled = false
	rawAdapterPaused, err := json.Marshal(adapterPaused)
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, UID: adapterJob.UID, ExpectedEventUID: adapterJob.DefinitionEventUID, Name: adapterJob.Name, Raw: rawAdapterPaused, From: time.Now().UTC(), Count: 1})
	require.NoError(t, err)
	require.True(t, out.Valid, "%+v", out.Errors)
	adapterJob, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: adapterJob.UID, ExpectedEventUID: adapterJob.DefinitionEventUID, Name: adapterJob.Name, Actor: "operator", Definition: adapterPaused})
	require.NoError(t, err)

	// Adapter resume fails both validate and save while target is soft-deleted.
	rawAdapterResumed, err := json.Marshal(adapterDef)
	require.NoError(t, err)
	out, err = s.ValidateCronJob(ctx, db.CronValidationInput{ProjectID: project.ID, UID: adapterJob.UID, ExpectedEventUID: adapterJob.DefinitionEventUID, Name: adapterJob.Name, Raw: rawAdapterResumed, From: time.Now().UTC(), Count: 1})
	require.NoError(t, err)
	require.False(t, out.Valid)
	require.Equal(t, "dependencies", out.Errors[0].Stage)
	_, _, err = s.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, UID: adapterJob.UID, ExpectedEventUID: adapterJob.DefinitionEventUID, Name: adapterJob.Name, Actor: "operator", Definition: adapterDef})
	require.EqualError(t, err, out.Errors[0].Message)
	return nil
}

func cronValidationJob() cron.JobDefinition {
	return cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "cron", Cron: "0 9 * * *", Timezone: "UTC"},
		Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "latest"}
}
