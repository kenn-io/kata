-- Forward migration 77 -> 78: index project-scoped events and link endpoint
-- UIDs on link-bearing events so scoped federation apply never scans unrelated
-- project or binding-group event history.
CREATE INDEX idx_events_project_events
  ON events(project_id, id)
  WHERE type LIKE 'project.%';

CREATE OR REPLACE FUNCTION kata_event_link_uids(
  event_type text,
  event_issue_uid text,
  event_payload text
) RETURNS text[]
LANGUAGE sql IMMUTABLE PARALLEL SAFE COST 10000 AS $$
  SELECT COALESCE(
    CASE
      WHEN event_type IN ('issue.linked', 'issue.unlinked') THEN (
        SELECT ARRAY(
          SELECT DISTINCT uid FROM (
            SELECT event_issue_uid AS uid
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'from_uid') = 'string' THEN p ->> 'from_uid' END
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'to_uid') = 'string' THEN p ->> 'to_uid' END
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'link_from_uid') = 'string' THEN p ->> 'link_from_uid' END
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'link_to_uid') = 'string' THEN p ->> 'link_to_uid' END
          ) u(uid)
          WHERE uid IS NOT NULL AND uid <> ''
        ) FROM (SELECT event_payload::jsonb AS p) s
      )
      WHEN event_type = 'issue.links_changed' THEN (
        SELECT ARRAY(
          SELECT DISTINCT uid FROM (
            SELECT event_issue_uid AS uid
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'parent_set_uid') = 'string' THEN p ->> 'parent_set_uid' END
            UNION ALL SELECT CASE WHEN jsonb_typeof(p -> 'parent_removed_uid') = 'string' THEN p ->> 'parent_removed_uid' END
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'blocks_added_uids') = 'array' THEN p -> 'blocks_added_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'blocks_removed_uids') = 'array' THEN p -> 'blocks_removed_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'blocked_by_added_uids') = 'array' THEN p -> 'blocked_by_added_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'blocked_by_removed_uids') = 'array' THEN p -> 'blocked_by_removed_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'related_added_uids') = 'array' THEN p -> 'related_added_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
            UNION ALL SELECT elem #>> '{}' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(p -> 'related_removed_uids') = 'array' THEN p -> 'related_removed_uids' ELSE '[]'::jsonb END) AS elem WHERE jsonb_typeof(elem) = 'string'
          ) u(uid)
          WHERE uid IS NOT NULL AND uid <> ''
        ) FROM (SELECT event_payload::jsonb AS p) s
      )
      WHEN event_type IN ('issue.created', 'issue.snapshot') THEN (
        SELECT CASE
          WHEN jsonb_typeof(p -> 'links') = 'array' AND jsonb_array_length(p -> 'links') > 0 THEN ARRAY(
            SELECT DISTINCT uid FROM (
              SELECT event_issue_uid AS uid
              UNION ALL
              SELECT CASE WHEN jsonb_typeof(elem -> 'to_issue_uid') = 'string' THEN elem ->> 'to_issue_uid' END
                FROM jsonb_array_elements(p -> 'links') AS elem
               WHERE jsonb_typeof(elem) = 'object'
            ) u(uid)
            WHERE uid IS NOT NULL AND uid <> ''
          )
          ELSE '{}'::text[]
        END FROM (SELECT event_payload::jsonb AS p) s
      )
      WHEN event_type = 'issue.moved' THEN (
        SELECT CASE
          WHEN jsonb_typeof(p -> 'snapshot') = 'object'
           AND jsonb_typeof(p -> 'snapshot' -> 'links') = 'array'
           AND jsonb_array_length(p -> 'snapshot' -> 'links') > 0 THEN ARRAY(
            SELECT DISTINCT uid FROM (
              SELECT event_issue_uid AS uid
              UNION ALL
              SELECT CASE WHEN jsonb_typeof(elem -> 'to_issue_uid') = 'string' THEN elem ->> 'to_issue_uid' END
                FROM jsonb_array_elements(p -> 'snapshot' -> 'links') AS elem
               WHERE jsonb_typeof(elem) = 'object'
            ) u(uid)
            WHERE uid IS NOT NULL AND uid <> ''
          )
          ELSE '{}'::text[]
        END FROM (SELECT event_payload::jsonb AS p) s
      )
      ELSE '{}'::text[]
    END,
    '{}'::text[]
  )
$$;

CREATE INDEX idx_events_link_uids ON events
  USING GIN (kata_event_link_uids(type, issue_uid, payload))
  WITH (fastupdate = off)
  WHERE type IN ('issue.linked','issue.unlinked','issue.links_changed','issue.created','issue.snapshot','issue.moved')
    AND cardinality(kata_event_link_uids(type, issue_uid, payload)) > 0;

ANALYZE events;
