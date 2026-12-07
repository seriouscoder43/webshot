update capture_attempt set deadline = $3
where job_id = $1 and pod_uid = $2 and reserved and not revoked and deadline is null;
