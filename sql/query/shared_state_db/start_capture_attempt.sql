-- name: StartCaptureAttempt :one
-- params: pod_deadline, job_id, attempt_id, pod_uid
update capture_attempt a set deadline = least($1::timestamptz, j.deadline)
from crawl_job j
where
    a.job_id = $2 and a.attempt_id = $3
    and a.pod_uid = $4::text
    and a.reserved and not a.revoked and a.deadline is null
    and j.id = a.job_id and j.status = 'pending'
    and least($1::timestamptz, j.deadline) > clock_timestamp()
returning a.deadline::timestamptz as deadline;
