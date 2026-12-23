ALTER TABLE import_mappings ADD COLUMN source_snapshot TEXT;
UPDATE import_mappings AS m
SET source_snapshot = json_build_object('assignee', i.owner)::text
FROM issues AS i
WHERE m.issue_id = i.id AND m.object_type = 'issue' AND m.source LIKE 'github:%'
  AND i.owner IS NOT NULL AND i.assignment_expires_on IS NULL
  AND (SELECT e.type IN ('issue.created', 'issue.updated') AND e.payload::jsonb->>'source' = m.source
       FROM events AS e
       WHERE e.issue_id = i.id AND (
         e.type IN ('issue.created', 'issue.assigned', 'issue.assignment_renewed', 'issue.unassigned')
         OR (e.type = 'issue.updated' AND e.payload::jsonb ? 'owner'))
       ORDER BY e.id DESC LIMIT 1);
