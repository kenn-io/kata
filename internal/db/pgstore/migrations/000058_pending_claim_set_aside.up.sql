UPDATE pending_claim_requests
SET rejected_at = to_char(CURRENT_TIMESTAMP AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
    last_attempt_at = to_char(CURRENT_TIMESTAMP AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
    last_error = 'set aside at upgrade'
WHERE rejected_at IS NULL AND resolved_at IS NULL;
