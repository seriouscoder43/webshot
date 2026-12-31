-- name: UnlockCaptureAttempt :exec
-- params: job_id
select pg_advisory_unlock(hashtextextended($1::uuid::text, 735492));
