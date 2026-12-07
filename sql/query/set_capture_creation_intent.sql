update capture_attempt set creation_requested = $2
where
    job_id = $1 and reserved and not revoked and deadline is null
    and pod_uid is null and creation_requested <> $2;
