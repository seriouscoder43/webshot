update capture_attempt a set deadline = least($4, j.deadline)
from crawl_job j
where
    a.job_id = $1 and a.attempt_id = $2 and a.pod_uid = $3
    and a.reserved and not a.revoked and a.deadline is null
    and j.id = a.job_id and j.status = 'pending'
    and least($4, j.deadline) > clock_timestamp()
returning a.deadline;
