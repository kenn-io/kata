package db

// AttributionUIResetMetadataPrefix identifies local stream invalidation cursors.
// Owner backups retain them; project exports never transport local UI state.
const AttributionUIResetMetadataPrefix = "attribution_ui_reset."

// UIEventCursorSQL reads the latest visible event or retained reset cursor.
const UIEventCursorSQL = `SELECT MAX(cursor) FROM (
 SELECT COALESCE(MAX(id),0) AS cursor FROM events
 UNION ALL SELECT COALESCE(MAX(purge_reset_after_event_id),0) FROM purge_log
 UNION ALL SELECT COALESCE(MAX(purge_reset_after_event_id),0) FROM project_purge_log
 UNION ALL SELECT COALESCE(MAX(CASE WHEN substr(key,1,length('attribution_ui_reset.'))='attribution_ui_reset.' THEN CAST(value AS BIGINT) END),0) FROM meta WHERE substr(key,1,length('attribution_ui_reset.'))='attribution_ui_reset.'
) AS cursors`
