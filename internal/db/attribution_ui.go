package db

// AttributionUIResetMetadataPrefix identifies local stream invalidation cursors.
// Owner backups retain them; project exports never transport local UI state.
const AttributionUIResetMetadataPrefix = "attribution_ui_reset."

// UIEventCursorSQL reads the latest visible event or retained reset cursor.
// The broad key range uses the meta index across SQLite and PostgreSQL
// collations; the prefix test excludes other keys in that range.
const UIEventCursorSQL = `SELECT MAX(cursor) FROM (
 SELECT COALESCE(MAX(id),0) AS cursor FROM events
 UNION ALL SELECT COALESCE(MAX(purge_reset_after_event_id),0) FROM purge_log
 UNION ALL SELECT COALESCE(MAX(purge_reset_after_event_id),0) FROM project_purge_log
 UNION ALL SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM meta WHERE key >= 'attribution_ui_reset' AND key < 'attribution_ui_resetu' AND substr(key,1,length('attribution_ui_reset.'))='attribution_ui_reset.'
) AS cursors`
