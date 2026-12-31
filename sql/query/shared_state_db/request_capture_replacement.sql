-- name: RequestCaptureReplacement :execrows
-- params: job_id, attempt_id, pod_uid
update capture_attempt a set replacing = true, revoked = true
from crawl_job j
where
    a.job_id = $1 and a.attempt_id = $2
    and a.pod_uid = $3::text
    and a.reserved and not a.revoked and a.deadline is null
    and j.id = a.job_id and j.status = 'pending' and j.deadline > clock_timestamp();
