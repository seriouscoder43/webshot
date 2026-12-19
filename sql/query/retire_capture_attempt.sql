delete from capture_attempt a using crawl_job j
where
    a.job_id = $1 and a.attempt_id = $2 and a.pod_uid = $3
    and a.reserved and a.replacing and a.revoked and a.deadline is null
    and j.id = a.job_id and j.status = 'pending';
