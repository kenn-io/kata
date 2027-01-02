package db

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/metadata"
)

// CronEventFeature identifies support for all cron definitions, runs and native delivery state.
const CronEventFeature = "cron_v1"

// CronRunSessionsEventFeature identifies session-bearing run summaries.
const CronRunSessionsEventFeature = "cron_run_sessions_v1"

// CronRunSummaryV2Feature protects structured run evidence from older readers.
const CronRunSummaryV2Feature = "cron_run_summary_v2"

// IssueMoveEventFeature identifies support for moving issues between projects.
const IssueMoveEventFeature = "issue_move_v1"

// IssueDateZoneEventFeature identifies support for dates carrying zone names.
const IssueDateZoneEventFeature = "issue_date_zone_v1"

// RepeatedAdoptionEventFeature identifies a peer that understands a repeated
// adoption. A spoke with it deletes its own adoption snapshot when the hub
// already held the issue, and a hub accepts a repeated adoption snapshot only
// from such a spoke. A reader with it replays the RepeatedImportEventType
// event a hub writes for a winning copy.
const RepeatedAdoptionEventFeature = "repeated_adoption_v1"

// RelayCrossLinksEventFeature identifies support for cross-project relay links.
const RelayCrossLinksEventFeature = "relay_cross_links_v1"

// RelayReceiptRevisionFeature identifies support for revised receipt identities.
const RelayReceiptRevisionFeature = "relay_receipt_revision_v1"

// CommentDisplayEventFeature protects retained comment contributors.
const CommentDisplayEventFeature = "comment_display_v1"

// AdoptionMappingsFeature lets a hub accept sync identities during adoption.
const AdoptionMappingsFeature = "adoption_mappings_v1"

// AdoptionClosesEventFeature identifies hubs that restore historical closes during adoption.
const AdoptionClosesEventFeature = "adoption_closes_v1"

// BaselineClosesEventFeature identifies spokes that unwrap issue.close_history
// events carried in a hub baseline.
const BaselineClosesEventFeature = "baseline_closes_v1"

// SupportedEventFeatures lists event capabilities understood by this daemon.
const SupportedEventFeatures = CronRunSummaryV2Feature + "," + CronEventFeature + "," + CronRunSessionsEventFeature + "," + CronWorkflowArgvEventFeature + "," + DocbankOriginEventFeature + "," + IssueMoveEventFeature + "," + RepeatedAdoptionEventFeature + "," + IssueDateZoneEventFeature + "," + RelayCrossLinksEventFeature + "," + CronRunSkippedEventFeature + "," + RelayReceiptRevisionFeature + "," + CommentDisplayEventFeature + "," + AdoptionMappingsFeature + "," + AdoptionClosesEventFeature + "," + BaselineClosesEventFeature

// Native cron job projections are immutable and retained as tombstones, so a
// positive job result remains valid for that project UID's lifetime.
var nativeProjectFeatureCache sync.Map

// MergeEventFeatures retains every format encountered across a page or transaction.
func MergeEventFeatures(values ...string) string {
	set := map[string]bool{}
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				set[part] = true
			}
		}
	}
	parts := make([]string, 0, len(set))
	for part := range set {
		parts = append(parts, part)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// PayloadRequiredFeatures supplements type classification with payload
// features, including reserved workflow formats. Required formats need not be
// supported.
func PayloadRequiredFeatures(kind, payload string) (string, error) {
	if kind == "issue.close_history" {
		features, err := PayloadRequiredFeatures("issue.closed", payload)
		return MergeEventFeatures(AdoptionClosesEventFeature, features), err
	}
	argv, argvErr := payloadHasArgvWorkflow(kind, payload)
	native, nativeErr := PayloadHasNativeRecurringState(kind, payload)
	zone, zoneErr := payloadZonedDateFeature(kind, payload)
	origin, originErr := payloadDocbankOriginFeature(kind, payload)
	skipped, skippedErr := payloadCronRunSkippedFeature(kind, payload)
	sessions, sessionsErr := RunSessionFeature(kind, payload)
	summary, summaryErr := payloadCronRunSummaryFeature(kind, payload)
	if err := cmp.Or(argvErr, nativeErr, zoneErr, originErr, skippedErr, sessionsErr, summaryErr); err != nil {
		return "", err
	}
	if native {
		zone = MergeEventFeatures(zone, CronEventFeature)
	}
	required := MergeEventFeatures(EventRequiredFeatures(kind), zone, origin, skipped, sessions, summary, commentDisplayFeature(kind, payload))
	if argv {
		required = MergeEventFeatures(required, CronWorkflowArgvEventFeature)
	}
	return required, nil
}

func commentDisplayFeature(kind, payload string) string {
	if kind != "issue.snapshot" && kind != "issue.created" && kind != "issue.moved" && kind != RepeatedImportEventType {
		return ""
	}
	fields := PayloadMap([]byte(payload))
	if kind == "issue.moved" {
		var contributions map[string]jsontext.Value
		if json.Unmarshal(fields["comment_display_contributions"], &contributions) == nil && len(contributions) > 0 {
			return CommentDisplayEventFeature
		}
		fields = PayloadMap(fields["snapshot"])
	}
	var comments []struct {
		Teammate           string         `json:"teammate"`
		AttributedTeammate jsontext.Value `json:"attributed_teammate"`
	}
	if json.Unmarshal(fields["comments"], &comments) != nil {
		return ""
	}
	for _, comment := range comments {
		if len(comment.AttributedTeammate) > 0 && snapshotDisplay(comment.AttributedTeammate, "") != snapshotDisplay(nil, comment.Teammate) {
			return CommentDisplayEventFeature
		}
	}
	return ""
}

// RunSessionFeature returns the feature that a peer needs to read the sessions in
// a run event, or "" when it needs none.
func RunSessionFeature(kind, payload string) (string, error) {
	if !strings.HasPrefix(kind, "cron.run.") {
		return "", nil
	}
	if payload == "" {
		payload = "{}"
	}
	var body struct {
		Summary map[string]jsontext.Value `json:"summary"`
	}
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		// Shape validation reports malformed observations. Feature classification
		// must remain compatible with legacy callers that only need cron_v1.
		return "", nil
	}
	_, sessions := body.Summary["sessions"]
	_, incomplete := body.Summary["sessions_incomplete"]
	if sessions || incomplete {
		return CronRunSessionsEventFeature, nil
	}
	return "", nil
}

// payloadCronRunSummaryFeature requires the structured summary capability for
// run payloads whose summary uses any v2 evidence.
func payloadCronRunSummaryFeature(kind, payload string) (string, error) {
	if kind != "cron.run.observed" && kind != "cron.run.snapshot" {
		return "", nil
	}
	if payload == "" {
		payload = "{}"
	}
	var body struct {
		Summary jsontext.Value `json:"summary"`
	}
	// An unparsable payload names no feature; the run validators report it.
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		return "", nil
	}
	if len(body.Summary) == 0 || string(body.Summary) == "null" {
		return "", nil
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(body.Summary, &fields); err != nil {
		return "", nil
	}
	hasV2 := false
	for _, key := range []string{"reason", "trigger", "usage", "steps", "log_ref"} {
		if _, ok := fields[key]; ok {
			hasV2 = true
			break
		}
	}
	if !hasV2 {
		return "", nil
	}
	summary, err := cron.ParseSummaryCanonical(body.Summary)
	if err != nil {
		return "", err
	}
	if summary.UsesV2() {
		return CronRunSummaryV2Feature, nil
	}
	return "", nil
}
func payloadZonedDateFeature(kind, payload string) (string, error) {
	if !strings.HasPrefix(kind, "issue.") && kind != "projection.issue" {
		return "", nil
	}
	if payload == "" {
		payload = "{}"
	}
	var body struct {
		Metadata map[string]jsontext.Value `json:"metadata"`
		Diff     map[string]struct {
			To jsontext.Value `json:"to"`
		} `json:"diff"`
		Snapshot jsontext.Value `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		return "", err
	}
	if kind == "issue.moved" && len(body.Snapshot) > 0 {
		return payloadZonedDateFeature("issue.snapshot", string(body.Snapshot))
	}
	for _, key := range []string{"scheduled_on", "deadline_on"} {
		for _, raw := range []jsontext.Value{body.Metadata[key], body.Diff[key].To} {
			var value string
			if len(raw) > 0 && json.Unmarshal(raw, &value) == nil {
				if _, zone := metadata.SplitScheduleZone(value); zone != "" {
					return IssueDateZoneEventFeature, nil
				}
			}
		}
	}
	return "", nil
}

// PayloadHasNativeRecurringState identifies hub-owned state independently of
// the wire capability shared with portable cron.
func PayloadHasNativeRecurringState(kind, payload string) (bool, error) {
	issueState := kind == "projection.issue" || strings.HasPrefix(kind, "issue.")
	jobDefinition := kind == "projection.job" || strings.HasPrefix(kind, "cron.job.")
	// Delivery state lives only in issue metadata and native job definitions;
	// other payloads, such as project metadata, may reuse those key names freely.
	if !issueState && !jobDefinition {
		return false, nil
	}
	if payload == "" {
		payload = "{}"
	}
	var body map[string]jsontext.Value
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		return false, err
	}
	var native bool
	var err error
	if issueState {
		native, err = nativeIssueMetadata(body)
	} else {
		native, err = nativeJobDefinition(body["definition"])
	}
	return native, err
}

func nativeIssueMetadata(body map[string]jsontext.Value) (bool, error) {
	for _, field := range []string{"metadata", "diff"} {
		var keys map[string]jsontext.Value
		if raw := body[field]; len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &keys); err != nil {
				return false, err
			}
			for key := range keys {
				if RecurringMetadataKey(key) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func nativeJobDefinition(raw jsontext.Value) (bool, error) {
	if len(raw) == 0 {
		return false, nil
	}
	var definition struct {
		Action struct {
			Kind string `json:"kind"`
		} `json:"action"`
		Issue *struct {
			Kind string `json:"kind"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(raw, &definition); err != nil {
		return false, err
	}
	return definition.Action.Kind == "notify" && definition.Issue != nil && definition.Issue.Kind == "per-run", nil
}

// EventFeaturesHeader advertises supported federation event formats.
const EventFeaturesHeader = "X-Kata-Event-Features"

// RequiredEventFeaturesHeader names formats needed to read a project history.
const RequiredEventFeaturesHeader = "X-Kata-Required-Event-Features"

// ErrFederationNotEnabled reports a metadata read for a project that is not an
// enabled federation hub.
var ErrFederationNotEnabled = errors.New("project must be an enabled federation hub")

// ErrFederationCursorAhead reports a spoke cursor beyond the hub's history.
// A hub restore or an interrupted legacy replica reset can both cause it.
var ErrFederationCursorAhead = errors.New("this project last synced with newer data than the server currently has")

// UnsupportedEventFeaturesCode is the API and refusal code for peers missing
// a required federation event feature.
const UnsupportedEventFeaturesCode = "unsupported_event_features"

// ErrUnsupportedEventFeatures prevents peers from consuming unknown event formats.
var ErrUnsupportedEventFeatures = errors.New("unsupported event features; upgrade the federation peer")

// RequireEventFeatures rejects any required format absent from the advertised set.
func RequireEventFeatures(supported, required string) error {
	available := map[string]bool{}
	for feature := range strings.SplitSeq(supported, ",") {
		available[strings.TrimSpace(feature)] = true
	}
	for feature := range strings.SplitSeq(required, ",") {
		feature = strings.TrimSpace(feature)
		if feature != "" && !available[feature] {
			return fmt.Errorf("%w: %s", ErrUnsupportedEventFeatures, feature)
		}
	}
	return nil
}

// EventRequiredFeatures returns the wire feature needed for an event type.
func EventRequiredFeatures(kind string) string {
	if kind == "issue.moved" {
		return IssueMoveEventFeature
	}
	if kind == RepeatedImportEventType {
		return RepeatedAdoptionEventFeature
	}
	if strings.HasPrefix(kind, "cron.") {
		return CronEventFeature
	}
	return ""
}

// ProjectRequiredEventFeatures inspects current cron data and native issue state.
func ProjectRequiredEventFeatures(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string, postgres bool) (string, error) {
	var cronPresent, issueMoved, skippedRun bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects p WHERE p.uid=$1 AND (
 EXISTS(SELECT 1 FROM cron_jobs WHERE project_id=p.id) OR
 EXISTS(SELECT 1 FROM cron_workflows WHERE project_id=p.id) OR
 EXISTS(SELECT 1 FROM cron_runs WHERE project_id=p.id) OR
	 EXISTS(SELECT 1 FROM events WHERE project_id=p.id AND type LIKE 'cron.%'))),
 EXISTS(SELECT 1 FROM projects p WHERE p.uid=$1 AND p.name<>$2 AND EXISTS(
  SELECT 1 FROM events e WHERE e.project_id=p.id AND e.type='issue.moved')),
 EXISTS(SELECT 1 FROM cron_runs r WHERE r.project_id=(SELECT id FROM projects WHERE uid=$1) AND r.status='skipped')`, projectUID, SystemProjectName).Scan(&cronPresent, &issueMoved, &skippedRun)
	if err != nil {
		return "", err
	}
	required := ""
	if issueMoved {
		required = MergeEventFeatures(required, IssueMoveEventFeature)
	}
	if skippedRun {
		required = MergeEventFeatures(required, CronRunSkippedEventFeature)
	}
	if cronPresent {
		required = MergeEventFeatures(required, CronEventFeature)
		structured, err := projectSummaryRequired(ctx, q, projectUID, postgres)
		if err != nil {
			return "", err
		}
		if structured {
			required = MergeEventFeatures(required, CronRunSummaryV2Feature)
		}
		argvWorkflow, err := projectWorkflowArgvRequired(ctx, q, projectUID)
		if err != nil {
			return "", err
		}
		if argvWorkflow {
			required = MergeEventFeatures(required, CronWorkflowArgvEventFeature)
		}
		if _, cached := nativeProjectFeatureCache.Load(projectUID); cached {
			return MergeEventFeatures(required, CronEventFeature), nil
		}
	}
	if !cronPresent && !issueMoved {
		return required, nil
	}
	// Native jobs cannot convert to adapter ownership, and cron projections
	// (including tombstones) cannot be hard-deleted while their project lives.
	// A moved issue event is the only path that can place native child metadata
	// in a project without its job projection. Probe those moved issues directly.
	// An explicit escape keeps backslash literal on both SQLite and PostgreSQL.
	if cronPresent {
		native, err := nativeProjectionRequired(ctx, q, nativeCronJobsQuery, projectUID)
		if err != nil {
			return "", err
		}
		if native {
			nativeProjectFeatureCache.Store(projectUID, struct{}{})
			return MergeEventFeatures(required, CronEventFeature), nil
		}
	}
	if issueMoved {
		native, err := nativeProjectionRequired(ctx, q, `SELECT DISTINCT 'projection.issue',i.metadata FROM events e JOIN projects p ON p.id=e.project_id JOIN issues i ON i.uid=e.issue_uid AND i.project_id=e.project_id WHERE p.uid=$1 AND e.type='issue.moved' AND (i.metadata LIKE '%"cron.occurrence"%' OR i.metadata LIKE '%"cron.progress.%' OR i.metadata LIKE '%\u%' ESCAPE '!')`, projectUID)
		if err != nil {
			return "", err
		}
		if native {
			return MergeEventFeatures(required, CronEventFeature), nil
		}
	}
	return required, nil
}

const nativeCronJobsQuery = `SELECT 'projection.job',j.definition_json FROM cron_jobs j JOIN projects p ON p.id=j.project_id WHERE p.uid=$1 AND ((j.definition_json LIKE '%"notify"%' AND j.definition_json LIKE '%"per-run"%') OR j.definition_json LIKE '%\u%' ESCAPE '!')`

// ProjectHasNativeStateForAdoption also checks current issue metadata, because
// adoption replaces local event history before establishing the spoke.
func ProjectHasNativeStateForAdoption(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string) (bool, error) {
	native, err := nativeProjectionRequired(ctx, q, nativeCronJobsQuery, projectUID)
	if err != nil || native {
		return native, err
	}
	// Adoption is infrequent; inspect candidate issue documents here instead of
	// adding an issue-table scan to every federation poll.
	const query = `SELECT 'projection.issue',i.metadata FROM issues i JOIN projects p ON p.id=i.project_id
WHERE p.uid=$1 AND (i.metadata LIKE '%"cron.occurrence"%' OR i.metadata LIKE '%"cron.progress.%' OR i.metadata LIKE '%\u%' ESCAPE '!')`
	return nativeProjectionRequired(ctx, q, query, projectUID)
}

func nativeProjectionRequired(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query, projectUID string) (bool, error) {
	rows, err := q.QueryContext(ctx, query, projectUID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, payload string
		if err := rows.Scan(&kind, &payload); err != nil {
			return false, err
		}
		if kind == "projection.job" {
			payload = `{"definition":` + payload + `}`
		} else {
			payload = `{"metadata":` + payload + `}`
		}
		native, err := PayloadHasNativeRecurringState(kind, payload)
		if err != nil {
			return false, err
		}
		if native {
			return true, nil
		}
	}
	return false, rows.Err()
}

// FederationReadParams captures metadata, required features, purge boundary and event
// page in one backend transaction. Metadata may refresh a purged baseline;
// unsupported readers fail and roll back that write before returning any reset/cursor.
// Features is protocol support, independent of enrollment permissions.
type FederationReadParams struct {
	ProjectID int64
	Features  string
	Metadata  bool
	AfterID   int64
	IssueUID  string
	Limit     int
}

// FederationReadResult captures one consistent metadata or event-page transaction.
type FederationReadResult struct {
	Project                Project
	Binding                FederationBinding
	RequiredFeatures       string
	BaselineThroughEventID int64
	Events                 []Event
	NextAfterID            int64
	ResetAfterID           int64
}

// QuietFederationPoll uses request-entry authorization and skips transaction fences.
// Its cursor and membership decision share one statement snapshot.
func QuietFederationPoll(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, in FederationReadParams, postgres bool) (FederationReadResult, bool, error) {
	var out FederationReadResult
	if in.Metadata || in.IssueUID != "" {
		return out, false, nil
	}
	includeBaselineCloses := RequireEventFeatures(in.Features, BaselineClosesEventFeature) == nil
	excluded := `e.type<>'sync.reset_required'`
	if !includeBaselineCloses {
		excluded = `e.type NOT IN ('sync.reset_required','issue.close_history')`
	}
	movedFrom, candidates := federationCandidates(postgres, includeBaselineCloses)
	candidates = strings.ReplaceAll(candidates, "$3", `(SELECT uid FROM projects WHERE id=$1)`)
	query := `WITH bounds AS (SELECT COALESCE(MAX(id),0) AS newest FROM events)
 SELECT p.uid, bounds.newest, CASE WHEN bounds.newest<$2 THEN (` + UIEventCursorSQL + `) ELSE bounds.newest END,
 EXISTS(SELECT 1 FROM federation_bindings WHERE project_id=p.id),
 EXISTS(SELECT 1 FROM purge_log WHERE project_id=p.id AND purge_reset_after_event_id>$2) OR
 EXISTS(SELECT 1 FROM project_purge_log WHERE project_id=p.id AND purge_reset_after_event_id>$2) OR
 EXISTS(SELECT 1 FROM meta WHERE key=$3 || p.uid AND CASE WHEN key=$3 || p.uid THEN CAST(value AS BIGINT) END>$2),
 CASE WHEN bounds.newest<=$2 THEN false
 WHEN (SELECT COUNT(*) FROM (SELECT 1 FROM issues WHERE project_id=$1 LIMIT (SELECT newest-$2+1 FROM bounds)) owned) >= bounds.newest-$2
 THEN EXISTS(SELECT 1 FROM events e WHERE e.id>$2 AND e.id<=bounds.newest AND ` + excluded + ` AND
 (e.project_id=$1 OR (SELECT i.project_id FROM issues i WHERE i.uid=e.issue_uid)=$1 OR (e.type='issue.moved' AND ` + movedFrom + `=p.uid)))
 ELSE EXISTS(SELECT 1 FROM (` + candidates + `) candidates WHERE id IS NOT NULL) END
 FROM projects p CROSS JOIN bounds WHERE p.id=$1 AND p.deleted_at IS NULL`
	var uid string
	var newest, highWater int64
	var bound, reset, visible bool
	err := q.QueryRowContext(ctx, query, in.ProjectID, in.AfterID, ProjectStreamResetMetadataPrefix).Scan(&uid, &newest, &highWater, &bound, &reset, &visible)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil || !bound || reset || visible {
		return out, false, err
	}
	if highWater < in.AfterID {
		return out, true, ErrFederationCursorAhead
	}
	out = FederationReadResult{Events: []Event{}, NextAfterID: max(in.AfterID, newest)}
	out.RequiredFeatures, err = ProjectRequiredEventFeatures(ctx, q, uid, postgres)
	if err == nil {
		err = RequireEventFeatures(in.Features, out.RequiredFeatures)
	}
	return out, true, err
}

// ReadFederationTransaction supplies common decisions while each backend owns
// its isolation/retry/fences, baseline event writer and event row decoder.
func ReadFederationTransaction(ctx context.Context, tx *sql.Tx, in FederationReadParams, project Project, binding FederationBinding, refresh func() (FederationBinding, error), readEvents func(int64, int) ([]Event, error), postgres bool) (FederationReadResult, error) {
	out := FederationReadResult{Project: project, Binding: binding, Events: []Event{}, NextAfterID: in.AfterID}
	var err error
	out.RequiredFeatures, err = ProjectRequiredEventFeatures(ctx, tx, project.UID, postgres)
	if err != nil {
		return out, err
	}
	if err = RequireEventFeatures(in.Features, out.RequiredFeatures); err != nil {
		return out, err
	}
	if in.IssueUID != "" {
		var owned bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issues WHERE uid=$1 AND project_id=$2)`, in.IssueUID, project.ID).Scan(&owned); err != nil {
			return out, err
		}
		if !owned {
			return out, ErrNotFound
		}
	}
	after := in.AfterID
	if in.Metadata {
		after = binding.ReplayHorizonEventID
	}
	var reset sql.NullInt64
	var newest int64
	err = tx.QueryRowContext(ctx, `SELECT (SELECT MAX(cursor) FROM (
 SELECT MAX(purge_reset_after_event_id) AS cursor FROM purge_log WHERE project_id=$1 AND purge_reset_after_event_id>$2
 UNION ALL SELECT MAX(purge_reset_after_event_id) AS cursor FROM project_purge_log WHERE project_id=$1 AND purge_reset_after_event_id>$2
 UNION ALL SELECT CASE WHEN key=$3 THEN CAST(value AS BIGINT) END AS cursor FROM meta WHERE key=$3 AND CASE WHEN key=$3 THEN CAST(value AS BIGINT) END>$2) resets),
 COALESCE((SELECT MAX(id) FROM events),0)`, project.ID, after, ProjectStreamResetMetadataPrefix+project.UID).Scan(&reset, &newest)
	if err != nil {
		return out, err
	}
	if in.Metadata {
		if binding.Role != FederationRoleHub || !binding.Enabled {
			return out, ErrFederationNotEnabled
		}
		if reset.Int64 > 0 {
			binding, err = refresh()
			if err != nil {
				return out, err
			}
			out.Binding = binding
		}
		// Skipped runs need no replay scan: they are final and never deleted or moved while the project lives, so the project probe sees every one.
		if RequireEventFeatures(in.Features, IssueDateZoneEventFeature) != nil || RequireEventFeatures(in.Features, CronRunSessionsEventFeature) != nil || RequireEventFeatures(in.Features, CronWorkflowArgvEventFeature) != nil {
			if err := checkFederationReplayFeatures(in.Features, binding.ReplayHorizonEventID, readEvents); err != nil {
				return out, err
			}
		}
		baselineTypes := FederationSnapshotEventTypesSQL()
		if RequireEventFeatures(in.Features, BaselineClosesEventFeature) != nil {
			baselineTypes = federationSnapshotEventTypesWithoutClosesSQL()
		}
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),$2) FROM events WHERE project_id=$1 AND id >= $2 AND type IN (`+baselineTypes+`)`, project.ID, binding.ReplayHorizonEventID).Scan(&out.BaselineThroughEventID)
		return out, err
	}
	// A retained issue's explicit history is independent of purge gaps for
	// other issues in the destination stream. Ownership was checked above in
	// this same read transaction; a purged subject cannot pass that check.
	if reset.Int64 > 0 && in.IssueUID == "" {
		out.ResetAfterID = reset.Int64
		out.NextAfterID = reset.Int64
		return out, nil
	}
	out.Events, err = readEvents(in.AfterID, in.Limit)
	if err != nil {
		return out, err
	}
	if len(out.Events) == 0 && in.IssueUID == "" {
		// An empty page read every event through the snapshot's newest, and
		// event IDs follow commit order, so no feed event at or below it can
		// appear later. Moving the cursor there keeps the next poll's read to
		// what the hub writes after this one. A move into the project later
		// exposes older history filed elsewhere; spokes read that through the
		// moved issue's own history, whatever their cursor.
		out.NextAfterID = max(in.AfterID, newest)
	}
	// Inspect the returned page itself, including when a store was imported from
	// an earlier snapshot with a missing protocol latch. Never trust a pre-read.
	for _, event := range out.Events {
		required, err := requireFederationEventFeatures(in.Features, event)
		if err != nil {
			return out, err
		}
		if required != "" {
			out.RequiredFeatures = MergeEventFeatures(out.RequiredFeatures, required)
		}
		out.NextAfterID = event.ID
	}
	return out, nil
}

// WithRelayPeerEventFeatures carries the requesting peer's advertised formats.
func WithRelayPeerEventFeatures(ctx context.Context, features string) context.Context {
	return context.WithValue(ctx, RelayPeerEventFeaturesKey{}, features)
}

// RelayPeerEventFeaturesKey is the context key of WithRelayPeerEventFeatures.
type RelayPeerEventFeaturesKey struct{}

// RelayPeerEventFeatures returns the requesting peer's advertised formats.
func RelayPeerEventFeatures(ctx context.Context) string {
	features, _ := ctx.Value(RelayPeerEventFeaturesKey{}).(string)
	return features
}

// RelayEventFeaturePrefix returns the deliverable prefix supported by the peer.
func RelayEventFeaturePrefix(ctx context.Context, backend interface {
	AuthorizeRelayReleasePrefix(context.Context, string, []RemoteEvent) (int, error)
}, projectUID string, envelopes []RelayEnvelope) ([]RemoteEvent, error) {
	events := make([]RemoteEvent, 0, len(envelopes))
	for _, envelope := range envelopes {
		event, err := DecodeRelaySourceEvent(envelope.Body)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	count, err := backend.AuthorizeRelayReleasePrefix(ctx, projectUID, events)
	if errors.Is(err, ErrUnsupportedEventFeatures) && count > 0 {
		return events[:count], nil
	}
	if err != nil {
		return nil, err
	}
	return events[:count], nil
}

// A move in the replay can trigger a backfill from before the replay horizon.
func checkFederationReplayFeatures(features string, horizon int64, readEvents func(int64, int) ([]Event, error)) error {
	const limit = 1000
	moved := map[string]bool{}
	for cursor := horizon - 1; ; {
		page, err := readEvents(cursor, limit)
		if err != nil {
			return err
		}
		for _, event := range page {
			if _, err := requireFederationEventFeatures(features, event); err != nil {
				return err
			}
			if event.Type == "issue.moved" {
				moved[EventIssueUID(event.IssueUID)] = true
			}
			cursor = event.ID
		}
		if len(page) < limit {
			break
		}
	}
	for cursor := int64(0); len(moved) > 0; {
		page, err := readEvents(cursor, limit)
		if err != nil {
			return err
		}
		for _, event := range page {
			if event.ID >= horizon {
				return nil
			}
			if moved[EventIssueUID(event.IssueUID)] {
				if _, err := requireFederationEventFeatures(features, event); err != nil {
					return err
				}
			}
			cursor = event.ID
		}
		if len(page) < limit {
			break
		}
	}
	return nil
}

func requireFederationEventFeatures(features string, event Event) (string, error) {
	required, err := PayloadRequiredFeatures(event.Type, event.Payload)
	if err != nil {
		return "", err
	}
	return required, RequireEventFeatures(features, required)
}

// RefusedCurrentRunSessionEvents protects session-bearing runs from an older
// direct pusher whose metadata negotiation raced a newer hub observation. It
// gates only fresh run observations that would win LWW over the hub's current
// session-bearing run, refusing each offending event individually when partial
// refusal is enabled so unrelated events in the same batch are not quarantined.
func RefusedCurrentRunSessionEvents(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	features string,
	events []RemoteEvent,
	allowPartial bool,
	postgres bool,
) (map[string]FederationIngestRefusedEvent, error) {
	missingErr := RequireEventFeatures(features, CronRunSessionsEventFeature)
	if missingErr == nil {
		return nil, nil
	}
	type candidate struct {
		event    RemoteEvent
		observed FoldCronRun
	}
	var candidates []candidate
	uidSet := map[string]struct{}{}
	for _, event := range events {
		if event.Type != "cron.run.observed" && event.Type != "cron.run.snapshot" {
			continue
		}
		parsed, err := ParseCronRunObservation(FoldEvent{
			UID:               event.EventUID,
			ProjectUID:        event.ProjectUID,
			OriginInstanceUID: event.OriginInstanceUID,
			HLCPhysicalMS:     event.HLCPhysicalMS,
			HLCCounter:        event.HLCCounter,
			Payload:           event.Payload,
			Type:              event.Type,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrFederationIngestValidation, err)
		}
		candidates = append(candidates, candidate{event: event, observed: parsed})
		uidSet[parsed.UID] = struct{}{}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	protectedUpdatedAt := map[string]time.Time{}
	protectedUIDs := make([]string, 0, len(uidSet))
	for runUID := range uidSet {
		var summary string
		var updatedAt time.Time
		err := tx.QueryRowContext(ctx, `SELECT summary_json, updated_at FROM cron_runs WHERE project_id=$1 AND uid=$2`, projectID, runUID).Scan(&summary, CronTime{&updatedAt})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		required, err := RunSessionFeature("cron.run.observed", `{"summary":`+summary+`}`)
		if err != nil {
			return nil, err
		}
		if required == "" {
			continue
		}
		protectedUpdatedAt[runUID] = updatedAt
		protectedUIDs = append(protectedUIDs, runUID)
	}
	if len(protectedUIDs) == 0 {
		return nil, nil
	}
	uidsJSON, err := json.Marshal(protectedUIDs)
	if err != nil {
		return nil, err
	}
	//nolint:gosec // Only fixed backend SQL is concatenated; project and run UIDs are bound.
	rows, err := tx.QueryContext(ctx, `SELECT uid,origin_instance_uid,type,hlc_physical_ms,hlc_counter,payload FROM events WHERE project_id=$1 AND `+CronRunHistoryPredicateSQL(postgres), projectID, string(uidsJSON))
	if err != nil {
		return nil, err
	}
	winning := map[string]FoldClock{}
	err = func() error {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var stored FoldEvent
			var payload string
			if err := rows.Scan(&stored.UID, &stored.OriginInstanceUID, &stored.Type, &stored.HLCPhysicalMS, &stored.HLCCounter, &payload); err != nil {
				return err
			}
			stored.Payload = []byte(payload)
			var body struct {
				ProjectUID string `json:"project_uid"`
			}
			if err := json.Unmarshal(stored.Payload, &body); err != nil {
				return fmt.Errorf("%w: %v", ErrFederationIngestValidation, err)
			}
			stored.ProjectUID = body.ProjectUID
			parsed, err := ParseCronRunObservation(stored)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrFederationIngestValidation, err)
			}
			clock := runObservationClock(parsed)
			if current, exists := winning[parsed.UID]; !exists || CompareClock(clock, current) > 0 {
				winning[parsed.UID] = clock
			}
		}
		return rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	var instanceUID string
	for _, runUID := range protectedUIDs {
		if _, exists := winning[runUID]; exists {
			continue
		}
		if instanceUID == "" {
			if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&instanceUID); err != nil {
				return nil, err
			}
		}
		winning[runUID] = FoldClock{
			HLCPhysicalMS:     protectedUpdatedAt[runUID].UnixMilli(),
			OriginInstanceUID: instanceUID,
			EventUID:          runUID,
		}
	}
	var refused map[string]FederationIngestRefusedEvent
	for _, c := range candidates {
		currentClock, protected := winning[c.observed.UID]
		if !protected {
			continue
		}
		if CompareClock(runObservationClock(c.observed), currentClock) <= 0 {
			continue
		}
		if !allowPartial {
			return nil, missingErr
		}
		if refused == nil {
			refused = make(map[string]FederationIngestRefusedEvent)
		}
		// Older spokes sending partial_not_enrolled=true only accept
		// FederationProjectNotEnrolledCode in refused_events. During the
		// metadata-vs-ingest race (after metadata negotiation succeeded and
		// before the spoke sees the hub's session history), refusing only this
		// winning run observation with that code lets the spoke acknowledge
		// unrelated events in the same batch without quarantining them. Later
		// cron syncs still gate at metadata negotiation until the spoke
		// upgrades, matching issue_date_zone_v1.
		refused[c.event.EventUID] = FederationIngestRefusedEvent{
			Code:    FederationProjectNotEnrolledCode,
			Message: missingErr.Error(),
		}
	}
	return refused, nil
}
