CREATE INDEX idx_events_cron_summary_v2 ON events(project_id) WHERE type IN ('cron.run.observed','cron.run.snapshot') AND ((payload::jsonb)->'summary'->'reason' IS NOT NULL OR (payload::jsonb)->'summary'->'trigger' IS NOT NULL OR (payload::jsonb)->'summary'->'usage' IS NOT NULL OR (payload::jsonb)->'summary'->'steps' IS NOT NULL OR (payload::jsonb)->'summary'->'log_ref' IS NOT NULL);
CREATE INDEX idx_cron_runs_summary_v2 ON cron_runs(project_id) WHERE ((summary_json::jsonb)->'reason' IS NOT NULL OR (summary_json::jsonb)->'trigger' IS NOT NULL OR (summary_json::jsonb)->'usage' IS NOT NULL OR (summary_json::jsonb)->'steps' IS NOT NULL OR (summary_json::jsonb)->'log_ref' IS NOT NULL);
ANALYZE events;
ANALYZE cron_runs;
