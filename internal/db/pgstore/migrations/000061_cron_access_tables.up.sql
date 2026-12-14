CREATE TABLE cron_access_policies (
 project_uid TEXT PRIMARY KEY REFERENCES projects(uid) ON DELETE CASCADE,
 define_mode TEXT NOT NULL,
 observe_mode TEXT NOT NULL,
 revision BIGINT NOT NULL DEFAULT 1
);

CREATE TABLE cron_access_teams (
 project_uid TEXT NOT NULL REFERENCES cron_access_policies(project_uid) ON DELETE CASCADE,
 grant_kind TEXT NOT NULL,
 team_uid TEXT NOT NULL REFERENCES teams(uid) ON DELETE CASCADE,
 PRIMARY KEY(project_uid,grant_kind,team_uid)
);

CREATE INDEX idx_cron_access_teams_team ON cron_access_teams(team_uid,project_uid,grant_kind);
