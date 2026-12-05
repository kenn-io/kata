ALTER TABLE cron_runs DROP CONSTRAINT cron_runs_status_check;
CREATE INDEX idx_cron_runs_project_skipped ON cron_runs(project_id) WHERE status='skipped';
