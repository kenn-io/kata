package db

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/cron"
)

type federationEventFeaturesKey struct{}

// WithFederationEventFeatures carries peer support into a relay read transaction.
// Internal callers without a peer use the local implementation's full support.
func WithFederationEventFeatures(ctx context.Context, supported string) context.Context {
	return context.WithValue(ctx, federationEventFeaturesKey{}, supported)
}

// RequireProjectEventFeatures fences peer reads before any relay progress write.
func RequireProjectEventFeatures(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string, postgres bool) error {
	if relayLacksFeature(ctx, CronRunSummaryV2Feature) {
		required, err := projectSummaryRequired(ctx, q, projectUID, postgres)
		if err != nil {
			return err
		}
		if required {
			return RequireEventFeatures("", CronRunSummaryV2Feature)
		}
	}
	// Held workflow history is refused for every peer, so the scan runs even
	// for one that advertises argv.
	if _, peer := relayPeerSupport(ctx); peer {
		argv, err := projectWorkflowArgvRequired(ctx, q, projectUID)
		if err != nil {
			return err
		}
		if argv && relayLacksFeature(ctx, CronWorkflowArgvEventFeature) {
			return RequireEventFeatures("", CronWorkflowArgvEventFeature)
		}
	}
	return nil
}

// Existing relay clients predate feature negotiation for v1 cron and issue moves.
// These gates protect only structured run evidence and argv workflows.
func relayLacksFeature(ctx context.Context, feature string) bool {
	supported, peer := relayPeerSupport(ctx)
	return peer && RequireEventFeatures(supported, feature) != nil
}

// relayPeerSupport returns the requesting relay peer's advertised formats.
// Internal callers without a peer have no negotiation boundary.
func relayPeerSupport(ctx context.Context) (string, bool) {
	if supported, peer := ctx.Value(federationEventFeaturesKey{}).(string); peer {
		return supported, true
	}
	supported, peer := ctx.Value(relayPeerEventFeaturesKey{}).(string)
	return supported, peer
}

// The summary marker predicates repeat the partial index definitions
// idx_events_cron_summary_v2 and idx_cron_runs_summary_v2 verbatim, so each
// planner can prove the index applies. A row is marked when its summary has
// any structured member; ParseSummary and PayloadRequiredFeatures remain the
// only classifiers. JSON path lookups decode escaped member names.
const (
	sqliteSummaryEventMarker = `type IN ('cron.run.observed','cron.run.snapshot') AND (json_type(payload,'$.summary.reason') IS NOT NULL OR json_type(payload,'$.summary.trigger') IS NOT NULL OR json_type(payload,'$.summary.usage') IS NOT NULL OR json_type(payload,'$.summary.steps') IS NOT NULL OR json_type(payload,'$.summary.log_ref') IS NOT NULL)`
	sqliteSummaryRunMarker   = `(json_type(summary_json,'$.reason') IS NOT NULL OR json_type(summary_json,'$.trigger') IS NOT NULL OR json_type(summary_json,'$.usage') IS NOT NULL OR json_type(summary_json,'$.steps') IS NOT NULL OR json_type(summary_json,'$.log_ref') IS NOT NULL)`
	pgSummaryEventMarker     = `type IN ('cron.run.observed','cron.run.snapshot') AND ((payload::jsonb)->'summary'->'reason' IS NOT NULL OR (payload::jsonb)->'summary'->'trigger' IS NOT NULL OR (payload::jsonb)->'summary'->'usage' IS NOT NULL OR (payload::jsonb)->'summary'->'steps' IS NOT NULL OR (payload::jsonb)->'summary'->'log_ref' IS NOT NULL)`
	pgSummaryRunMarker       = `((summary_json::jsonb)->'reason' IS NOT NULL OR (summary_json::jsonb)->'trigger' IS NOT NULL OR (summary_json::jsonb)->'usage' IS NOT NULL OR (summary_json::jsonb)->'steps' IS NOT NULL OR (summary_json::jsonb)->'log_ref' IS NOT NULL)`
)

// projectSummaryRequired reads retained events and current projections in one
// statement, so both sources share a snapshot. Partial indexes hold only
// marked rows, so v1 history is never read. Retained v2 events still require
// the feature after a v1 rewrite of the current row, and removing the last
// marked row removes the requirement in the same transaction. Stored summaries
// passed ParseSummary, which rejects null or empty structured members, so any
// marked row carries v2 evidence and one row settles the answer. LIMIT 1 keeps
// PostgreSQL from computing and sending the rest of a long v2 history. A bare
// LIMIT there would pick a sequential scan, because the planner cannot estimate
// the JSON markers; a MATERIALIZED CTE is planned for all rows, so it keeps the
// partial indexes, and it runs only as far as the outer LIMIT reads.
func projectSummaryRequired(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectUID string, postgres bool) (bool, error) {
	eventMarker, runMarker := sqliteSummaryEventMarker, sqliteSummaryRunMarker
	if postgres {
		eventMarker, runMarker = pgSummaryEventMarker, pgSummaryRunMarker
	}
	query := `SELECT type,payload FROM events WHERE project_id=(SELECT id FROM projects WHERE uid=$1) AND ` + eventMarker + `
UNION ALL SELECT 'summary',summary_json FROM cron_runs WHERE project_id=(SELECT id FROM projects WHERE uid=$1) AND ` + runMarker
	if postgres {
		query = "WITH marked AS MATERIALIZED (" + query + ")\nSELECT * FROM marked"
	}
	query += "\nLIMIT 1"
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
		if kind == "summary" {
			summary, err := cron.ParseSummary([]byte(payload))
			if err != nil {
				return false, err
			}
			if summary.UsesV2() {
				return true, nil
			}
		} else {
			required, err := PayloadRequiredFeatures(kind, payload)
			if err != nil {
				return false, err
			}
			if RequireEventFeatures(required, CronRunSummaryV2Feature) == nil {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}
