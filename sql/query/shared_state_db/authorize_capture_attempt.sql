-- name: AuthorizeCaptureAttempt :one
select
    a.attempt_id,
    a.job_id,
    j.link,
    a.deadline::timestamptz as deadline
from capture_attempt a join crawl_job j on j.id = a.job_id
where a.token = $1 and not a.revoked and a.deadline > clock_timestamp() and a.reserved;
