update capture_attempt a set creation_requested = $2
where
    attempt_id = $1 and reserved and not revoked and deadline is null
    and pod_uid is null and creation_requested <> $2
    and (not $2 or exists (
        select 1 from crawl_job j
        where j.id = a.job_id and j.status = 'pending' and j.deadline > clock_timestamp()
    ));
