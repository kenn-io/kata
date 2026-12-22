CREATE INDEX idx_events_link_documents ON events(id)
  WHERE type IN ('issue.created','issue.snapshot')
    AND COALESCE(payload::jsonb->'links','null'::jsonb) NOT IN ('null'::jsonb,'[]'::jsonb);
