-- name: LockCapturePublication :exec
-- params: capture_id
select pg_advisory_xact_lock(hashtextextended($1::uuid::text, 735493));
