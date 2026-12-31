-- name: LockCaptureAttempt :one
-- params: job_id
select pg_try_advisory_lock(hashtextextended($1::uuid::text, 735492));
