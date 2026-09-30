update capture_attempt set reserved = false, revoked = true, result = null
where job_id = $1;
