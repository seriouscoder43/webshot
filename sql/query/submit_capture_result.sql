update capture_attempt set result = $2, revoked = true
where job_id = $1 and result is null and not revoked and deadline > now();
